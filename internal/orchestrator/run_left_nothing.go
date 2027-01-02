package orchestrator

import (
	"context"
	"strings"
	"time"
)

// leftoverLookTimeout keeps the look from delaying a stop noticeably.
const leftoverLookTimeout = 1500 * time.Millisecond

// admitLeftovers notes, once per stop, that something of a stopped run may still
// work although its CLI is gone: a command that had left the CLI's tree before
// the stop is not among the processes the stop ends. It signals nobody.
func (o *Orchestrator) admitLeftovers(ctx context.Context, location RunLocation) {
	o.stopRequests.mu.Lock()
	r := o.stopRequests.runs[location.RunID]
	o.admitLeftoversLocked(ctx, location, r)
}

// admitLeftoversLocked unlocks stopRequests.mu.
func (o *Orchestrator) admitLeftoversLocked(ctx context.Context, location RunLocation, r *runStopRequest) {
	if r == nil || !r.done {
		o.stopRequests.mu.Unlock()
		return
	}
	if looked := r.looked; looked != nil {
		o.stopRequests.mu.Unlock()
		<-looked // another confirmation of the same stop looks, for a bounded time
		return
	}
	looked := make(chan struct{})
	r.looked = looked
	o.stopRequests.mu.Unlock()
	defer close(looked)
	if !o.runLeftNothing(ctx, RunState{ID: location.RunID, AgentSlug: location.AgentSlug, ContainerID: location.ContainerID}) {
		o.noteCommandsLeft(location.RunID)
	}
}

// leftoversLookedFor reports that the look of admitLeftovers is over.
func (o *Orchestrator) leftoversLookedFor(runID string) bool {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	r := o.stopRequests.runs[runID]
	if r == nil || r.looked == nil {
		return false
	}
	select {
	case <-r.looked:
		return true
	default:
		return false
	}
}

// lookForLateStop looks for what a held run left behind when its stop came only
// after the hold had looked for the agent.
func (o *Orchestrator) lookForLateStop(h *detachedHold) {
	ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
	defer cancel()
	if stopped, err := o.StopRecorded(ctx, h.runID); err == nil && stopped {
		o.stopAndLook(ctx, h.location())
	}
}

// stopAndLook is admitLeftovers for a stop that is stored but not announced yet.
// Nobody sees the announced stop without its look. A look done already is kept.
func (o *Orchestrator) stopAndLook(ctx context.Context, location RunLocation) {
	o.stopRequests.mu.Lock()
	r := o.stopRequests.entry(location.RunID)
	if !r.done {
		r.done = true
		close(r.asked)
	}
	o.admitLeftoversLocked(ctx, location, r)
}

// awaitLeftoversLook waits for a look that is under way, for a bounded time.
func (o *Orchestrator) awaitLeftoversLook(runID string) {
	o.stopRequests.mu.Lock()
	var looked chan struct{}
	if r := o.stopRequests.runs[runID]; r != nil {
		looked = r.looked
	}
	o.stopRequests.mu.Unlock()
	if looked != nil {
		<-looked
	}
}

// runLeftNothing reports whether a run whose CLI is known to be gone has no
// process left in its container either. It only looks. A server that takes over
// a stop asks for it too: what the earlier one found is lost with it. Anything
// uncertain is not nothing.
func (o *Orchestrator) runLeftNothing(ctx context.Context, run RunState) bool {
	if o.container == nil || run.ContainerID == "" || !ValidRunID(run.ID) || !validSlugRe.MatchString(run.AgentSlug) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, leftoverLookTimeout)
	defer cancel()
	if absent, err := o.containerRuntimeAbsent(ctx, run.ContainerID); err == nil && absent {
		return true
	}
	// Either file names the CLI's process and when the kernel started it.
	// A variable of the container must not take the place of ours.
	since := "crewship_since=''; crewship_execs=''\nfor crewship_file in '" + directRunPIDFile(run.ID) + "' '" + tmuxPaneIdentityFile(run.AgentSlug, run.ID) + `'; do
 [ -n "$crewship_since" ] || ! [ -r "$crewship_file" ] || read -r crewship_p crewship_since < "$crewship_file" || :
done
`
	return o.lookFindsNothing(ctx, run.ContainerID, since+LeftProcessProbe(run.ID, "/proc"))
}

// RunLeftNothing is runLeftNothing for a run that an earlier server had started.
func (o *Orchestrator) RunLeftNothing(ctx context.Context, run RunState) bool {
	return o.runLeftNothing(ctx, run)
}

// lookFindsNothing repeats the look until it finds nothing or ctx ends.
func (o *Orchestrator) lookFindsNothing(ctx context.Context, containerID, look string) bool {
	for {
		out, err := o.probeExec(ctx, containerID, look)
		if err == nil && strings.TrimSpace(out) == "NOTHING" {
			return true
		}
		select { // a process that was just ended may not be gone yet
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// lookAtExecs before LeftProcessProbe is for a run whose own exec may still be
// there. The look then takes no exec for that of somebody else, however early it
// started, unless it carries the mark of a run or script at work: the agent can
// have closed its environment to us.
const lookAtExecs = "crewship_since=''; crewship_execs=1\n"

// ScriptControlEnv is in the environment of everything a routine's script starts.
const ScriptControlEnv = "CREWSHIP_SCRIPT_CONTROL"

// leftTableAwk prints the living processes started at or after since as
// "pid:start:kind". A process that detached from a run hangs on process 1. One that
// descends from another exec of the server or a person hangs on that exec, whose
// parent is outside the container: kind "exec". The terminal server keeps the
// environment of the run that happened to start it and serves the others too:
// "server"; a session's first process is a "pane". Without since, what started
// with the container itself is left out.
// Podman shows every exec in session 0, so only what descends from the look is its own.
const leftTableAwk = `$0 == "CUT" { print; next }
{ s = $0; pid = s; sub(/ .*/, "", pid); r = s
 if (s !~ /^[0-9]+ \(/ || !sub(/^.*\) /, "", r) || split(r, f, " ") < 20) { broken = 1; next }
 name[pid] = substr(s, length(pid) + 3, length(s) - length(pid) - length(r) - 4)
 state[pid] = f[1]; parent[pid] = f[2]; sess[pid] = f[4]; start[pid] = f[20] }
END { if (broken || (real && (!(self in start) || !(1 in start)))) { print "UNREADABLE"; exit }
 if (since == "") since = (1 in start) ? start[1] + 200 : 0
 for (p in start) { if (p == 1 || p == self || state[p] ~ /^[ZX]/ || ((self in start) && sess[self] > 0 && sess[p] == sess[self])) continue
  ours = 0
  for (q = p; q != 1 && (parent[q] in start) && ++deep[p] < 1000; ) { q = parent[q]; if (q == self) ours = 1 }
  if (ours) continue
  kind = (q != 1 && parent[q] == 0) ? "exec" : "free"
  if (start[p] + 0 < since + 0 && !(execs && kind == "exec")) continue
  if (name[parent[p]] == "tmux: server") kind = "pane"
  if (name[p] == "tmux: server") kind = "server"
  print p ":" start[p] ":" kind } }`

// environmentAwk goes through what readEnvironments prints. done runs after each
// process p, and nothing in an environment can pass for the start of another.
const environmentAwk = `
substr($0, 1, 1) == "=" && index(want, " " substr($0, 2) " ") { done(); p = substr($0, 2); a = b = 0; m = ""; next }
END { done() }`

// readEnvironments prints the environments of the processes in the shell word
// list, each named "pid:…", a variable a line: one pass, as a crew can have many
// processes. A line feed inside a variable becomes a carriage return, so
// that a copy of another environment in it does not read as variables.
func readEnvironments(list, procRoot string) string {
	return `for crewship_e in ` + list + `; do printf '\000=%s\000' "$crewship_e"; cat "` + procRoot + `/${crewship_e%%:*}/environ" 2>/dev/null || printf '!\000'; done | tr '\n\000' '\r\n'`
}

// readProcessTable defines crewship_table, which prints the stat of every process.
// A list of numbers is old when it is read: a process can start a child after the
// list was made and end before its own turn, and neither is seen. So what got a
// number meanwhile is read as well, until nobody did: the kernel hands numbers
// out in order and tells the last one. A process is then seen alive, or it was
// gone, and any child it had started has a number that is read after it. Only
// the shell itself reads those, as each program would take a number of its own.
// When the numbers start again, or cannot be followed, the list has to be the
// same before and after it was read. Without either the last line is CUT: a
// process may be missing. With strict it is the last line too when a process is
// there whose stat cannot be read; one that just ended is not.
func readProcessTable(procRoot string, strict bool) string {
	one, all := `while IFS= read -r crewship_q || [ -n "$crewship_q" ]; do printf '%s\n' "$crewship_q"; done < "`+procRoot+`/$crewship_last/stat"`, ""
	stat := ""
	if strict {
		stat = `crewship_stat() { crewship_got=''
 while IFS= read -r crewship_line || [ -n "$crewship_line" ]; do crewship_got=1; printf '%s\n' "$crewship_line"; done < "` + procRoot + `/$1/stat"
 [ -n "$crewship_got" ] || [ ! -d "` + procRoot + `/$1" ] || echo CUT
}
`
		one = `crewship_stat "$crewship_last"`
		all = ` || for crewship_each in ` + procRoot + `/[0-9]*; do crewship_stat "${crewship_each##*/}"; done`
	}
	return stat + `crewship_table() {
 crewship_last=''; read -r crewship_q crewship_q crewship_q crewship_q crewship_last < "` + procRoot + `/loadavg" || :
 case "$crewship_last" in ''|*[!0-9]*) ;; *)
  cat ` + procRoot + `/[0-9]*/stat` + all + `
  crewship_n=0
  while crewship_next=''; read -r crewship_q crewship_q crewship_q crewship_q crewship_next < "` + procRoot + `/loadavg"; do
   case "$crewship_next" in "$crewship_last") return 0;; ''|*[!0-9]*) break;; esac
   [ "$crewship_next" -gt "$crewship_last" ] && [ $((crewship_n+crewship_next-crewship_last)) -lt 4000 ] || break
   crewship_n=$((crewship_n+crewship_next-crewship_last))
   while [ "$crewship_last" -lt "$crewship_next" ]; do
    crewship_last=$((crewship_last+1))
    ` + one + `
   done
  done;;
 esac
 for crewship_n in 1 2 3; do
  set -- ` + procRoot + `/[0-9]*/stat
  crewship_q="$*"; cat "$@"` + all + `; set -- ` + procRoot + `/[0-9]*/stat
  [ "$crewship_q" != "$*" ] || return 0
 done
 echo CUT
}
`
}

// judgeEnvironments prints each process of the word list with "=own" when it has
// exactly this variable and no session of the shared terminal server, "=closed"
// when its environment cannot be read, "=empty", or "=other".
func judgeEnvironments(list, variable string) string {
	return readEnvironments(list, "/proc") + ` | awk -v want="` + list + ` " -v own="` + variable + `" 'function done() { if (p != "") print p "=" (a && !b ? "own" : n == 0 ? "empty" : n == 1 && c ? "closed" : "other"); n = c = 0 }
$0 != "" && substr($0, 1, 1) != "=" { n++ } $0 == "!" { c = 1 } $0 == own { a = 1 } index($0, "TMUX=") == 1 { b = 1 }` + environmentAwk + `'`
}

// ProcessesWithEnv is a shell command that prints those processes of the word
// list, each "pid:start", that have exactly this variable and no session of the
// shared terminal server.
func ProcessesWithEnv(list, variable string) string {
	return readEnvironments(list, "/proc") + ` | awk -v want="` + list + ` " -v own="` + variable + `" 'function done() { if (p != "" && a && !b) print p }
$0 == own { a = 1 } index($0, "TMUX=") == 1 { b = 1 }` + environmentAwk + `'`
}

// leftMarkAwk prints each process with what its environment says: LEFT for the
// mark in question, the run or script it belongs to, "-" for an empty one, "none"
// for one that says nothing or cannot be read.
const leftMarkAwk = `function done() { if (p != "") print p "," (a ? "LEFT" : m != "" ? m : b ? "none" : "-") }` + environmentAwk + `
$0 != "" { b = 1 }
index($0, left) { a = 1 }
index($0, "HOME=" runs) == 1 && m == "" { split(substr($0, length(runs) + 6), f, "/"); if (f[1] f[2] ~ /^[A-Za-z0-9_-]+$/ && f[1] != "" && f[2] != "") m = f[1] "/" f[2] }
index($0, script) == 1 { v = substr($0, length(script) + 1); if (v ~ /^\/[^ \t\r*?[]*$/) m = "=" v }`

// LeftProcessProbe prints LEFT, UNKNOWN or NOTHING about processes whose
// environment carries mark, wherever they moved in the process tree. A run's
// have its id in HOME and other paths, a routine's script has ScriptControlEnv.
// The caller may set crewship_since to the kernel start time of the first one.
//
// A command can drop or overwrite its environment, or close it to us, and one in
// a session of the shared terminal server has the mark of the run that started
// that server. So a later process of the agent's user could be one of them too
// unless it carries the mark of a run or script that is at work itself, or
// belongs to another exec. The
// table is read more than once, as a process can hand over to a child between
// two reads. An image without the tools proves nothing.
func LeftProcessProbe(mark, procRoot string) string {
	real := "0"
	if procRoot == "/proc" {
		real = "1"
	}
	return `crewship_left=NOTHING
for crewship_tool in id tr grep cat awk; do command -v "$crewship_tool" >/dev/null 2>&1 || crewship_left=UNKNOWN; done
case "$crewship_since" in *[!0-9]*) crewship_since='';; esac
crewship_works() {
 case "$crewship_mark" in
 -) [ "${crewship_p##*:}" = pane ] && grep -qsx "${crewship_id%%:*} ${crewship_id#*:}" ` + containerRunHomeRoot + `/*/*/` + tmuxPaneIdentityName + `
  return;;
 =/*) crewship_q=''; [ -r "${crewship_mark#=}/pid" ] || return 1
  read -r crewship_q < "${crewship_mark#=}/pid" || : # written without a line end
  case "$crewship_q" in ''|*[!0-9]*) return 1;; esac
  [ -d "` + procRoot + `/$crewship_q" ]; return;;
 ?*/?*) for crewship_file in "/tmp/crewship-direct-${crewship_mark#*/}.pid" "` + containerRunHomeRoot + `/$crewship_mark/` + tmuxPaneIdentityName + `"; do
   crewship_q=''; [ -r "$crewship_file" ] && read -r crewship_q crewship_stamp < "$crewship_file" || continue
   case "$crewship_q" in ''|*[!0-9]*) continue;; esac
   [ "$(awk '{ sub(/^.*\) /, ""); print ($1 == "Z" ? "" : $20) }' "` + procRoot + `/$crewship_q/stat" 2>/dev/null)" != "$crewship_stamp" ] || return 0
  done;;
 esac
 return 1
}
crewship_seen=''; crewship_busy=''; crewship_gone=''
` + readProcessTable(procRoot, true) + `if [ "$crewship_left" = NOTHING ]; then crewship_uid=$(id -u) || crewship_left=UNKNOWN
for crewship_round in 1 2 3 4 5 6; do
 [ "$crewship_round" -le 3 ] || [ -n "$crewship_gone" ] || break
 crewship_gone=''
 crewship_young=$(crewship_table 2>/dev/null | awk -v self="$$" -v real=` + real + ` -v since="$crewship_since" -v execs="$crewship_execs" '` + leftTableAwk + `') || crewship_left=UNKNOWN
 crewship_new=''
 for crewship_p in $crewship_young; do case "$crewship_p" in
  UNREADABLE) crewship_left=UNKNOWN;;
  CUT) crewship_gone=1;;
  *:server) ;;
  *) case " $crewship_seen " in *" $crewship_p "*) ;; *) crewship_new="$crewship_new $crewship_p";; esac;;
 esac; done
 [ -n "$crewship_new" ] || continue
 crewship_seen="$crewship_seen$crewship_new"
 crewship_told=$(` + readEnvironments("$crewship_new", procRoot) + ` | awk -v want="$crewship_new " -v left='` + mark + `' -v runs='` + containerRunHomeRoot + `/' -v script='` + ScriptControlEnv + `=' '` + leftMarkAwk + `')
 case "$crewship_told" in *"${crewship_new##* },"*) ;; *) crewship_left=UNKNOWN;; esac # cut short
 for crewship_p in $crewship_told; do
  crewship_mark=${crewship_p#*,}; crewship_p=${crewship_p%%,*}; crewship_id=${crewship_p%:*}
  case "$crewship_mark" in
  LEFT) crewship_left=LEFT; break 2;;
  -) crewship_works && continue;;
  */*) case " $crewship_busy " in *" $crewship_mark "*) continue;; esac
   if crewship_works; then crewship_busy="$crewship_busy $crewship_mark"; continue; fi;;
  esac
  [ "$crewship_left" = NOTHING ] && { [ -n "$crewship_execs" ] || [ "${crewship_p##*:}" != exec ]; } || continue
  crewship_dir="` + procRoot + `/${crewship_p%%:*}"
  # Gone before anybody could judge it: a child it left is in the next table.
  # One that is there but cannot be read may be the one in question.
  crewship_who=$(grep '^Uid:' "$crewship_dir/status" 2>/dev/null)
  case "$crewship_who" in Uid:*) ;; *)
   if [ -d "$crewship_dir" ]; then crewship_left=UNKNOWN; else crewship_gone=1; fi
   continue;;
  esac
  for crewship_who in ${crewship_who#Uid:}; do break; done
  [ "$crewship_who" = "$crewship_uid" ] || continue
  if grep -q '^State:[[:space:]]*[ZX]' "$crewship_dir/status" 2>/dev/null; then crewship_gone=1; else crewship_left=UNKNOWN; fi
 done
done; fi
[ "$crewship_left" != NOTHING ] || [ -z "$crewship_gone" ] || crewship_left=UNKNOWN
echo "$crewship_left"`
}
