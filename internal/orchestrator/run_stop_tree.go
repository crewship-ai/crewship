package orchestrator

import (
	"regexp"
	"slices"
	"strings"
)

// An agent's CLI starts its commands in process groups of their own, so a
// signal to the CLI's group leaves them running, and they work on after a stop
// that seemed to succeed. A stop therefore follows the CLI's descendants too.
//
// A command can start a child and end between the moment the stop reads the
// process table and the moment it signals; the child then belongs to nobody it
// could be recognised by. So the stop first freezes what it finds (SIGSTOP) and
// reads again until nothing new turns up. Only then does it signal, and lets
// everything go on, so that a CLI can close its turn.
//
// A frozen process never stays so. Each number goes to a second process
// (crewship_guard) before the freeze. When the one that froze it ends, for any
// reason, the pipe between them closes and the guard lets the process go on. The
// script runs in the container to its end also when the server that sent it
// gives up or goes away. A guard that was killed ends the script as well. A reader that was cut off answers nothing, and the
// evidence after it is asked only when it says so.
// Only the loss of both at once, reader and guard, could leave a process frozen;
// the next stop finds it, and lets it go on or ends it.
//
// What was found is remembered between the attempts. Each process is named by
// its number and kernel start time, so that a number used again never stands
// for it. When a person asked for the stop, a process that had left the tree and
// its sessions since the CLI started is among them too, also a server meant to
// outlive the turn: HOME in its environment is this run's own. A session of the
// shared terminal server has HOME of the run that started that server, whoever
// opened it, so what carries TMUX is left alone. The sidecar, the
// shared terminal server, another run, its servers or a crew service are not,
// and neither is a process without that HOME: see LeftProcessProbe.

// runTreeAwk prints the run's living processes as "pid:start:where": the
// recorded group, everything below it, its sessions, and what was found before
// (want). where is "group" or "below". The sessions follow as "s<id>:start",
// with start 0 once the leader is gone. The kernel does not reuse the number of
// a group or session that still has members, so either is the run's own unless
// its leader's number already belongs to somebody else. The last lines, "+pid:start",
// are strangers started since the CLI, or without a person's stop since the stop
// began: possible escapes, see crewship_look. The stop's own helpers are not.
// With kin each says after a slash whose child it is: "0" of somebody who was
// there before, "pid:start" of another stranger, "-" of nobody that is left.
//
// The program chooses its name, so the fields are counted after it, and a line
// feed in the name continues on the next line; a name has 15 characters at most.
// CUT comes first when the table may lack a process, see readProcessTable.
// A line that still makes no sense could hide a living process. A table
// without this very shell, or without process 1, hides processes and proves
// nothing.
const runTreeAwk = `function same(p, t) { return (p in live) ? start[p] == t : 0 }
function kinOf(q) { if (q == 1 || !(q in live)) return "-"; return (name[q] == "tmux: server" || start[q] + 0 < since + 0) ? "0" : q ":" start[q] }
function helper(p, n) { while (p != self && (p in parent) && ++n < 1000) p = parent[p]; return p == self }
carry == "" && $0 == "CUT" { cut_off = 1; next }
{ s = carry $0; pid = s; sub(/ .*/, "", pid); r = s; cut = sub(/^.*\) /, "", r); n = split(r, f, " ")
 if (s !~ /^[0-9]+ \(/) { broken = 1; next }
 if (!cut || n < 20 || f[1] !~ /^[A-Za-z]$/) { carry = s "\n"; next }
 if (carry != "" && length(s) - length(r) - length(pid) > 19) broken = 1
 carry = ""
 if (f[1] != "Z" && f[1] != "X") { live[pid] = 1; name[pid] = substr(s, length(pid) + 3, length(s) - length(pid) - length(r) - 4); parent[pid] = f[2]; pgrp[pid] = f[3]; sess[pid] = f[4]; start[pid] = f[20] } }
END { if (broken || carry != "" || !(self in live) || !(1 in live)) { print "UNREADABLE"; exit }
 if (managed && (root in live) && !same(root, stamp)) { print "UNREADABLE"; exit }
 if (cut_off) print "CUT"
 if (!(root in live) || start[root] == stamp) for (p in live) if (pgrp[p] == root) mine[p] = 1
 n = split(root ":" stamp " s" root ":" stamp " " want, w, " ")
 for (i = 1; i <= n; i++) {
  if (substr(w[i], 1, 1) == "s") { split(substr(w[i], 2), k, ":"); if (!(k[1] in live) || same(k[1], k[2])) ours[k[1]] = 1 }
  else { split(w[i], k, ":"); if (same(k[1], k[2])) mine[k[1]] = 1 } }
 do { more = 0
  for (p in live) if (!(p in mine) && p != self && ((parent[p] in mine) || (sess[p] in ours))) { mine[p] = 1; more = 1 }
  for (p in mine) { q = sess[p]
   if (q > 1 && q != sess[self] && !(q in ours) && ((q in mine) || !(q in live))) { ours[q] = 1; more = 1 } }
 } while (more)
 for (p in mine) print p ":" start[p] ":" (pgrp[p] == root ? "group" : "below")
 for (q in ours) print "s" q ":" ((q in live) ? start[q] : 0)
 if (since != "") for (p in live) if (!(p in mine) && name[p] != "tmux: server" && start[p] + 0 >= since + 0 && !helper(p, 0)) print "+" p ":" start[p] (kin ? "/" kinOf(parent[p]) : "") }`

var (
	runTreeLine = regexp.MustCompile(`(?m)^TREE ([s@]?[1-9][0-9]*(?::[0-9]+)?)$`)
	runTreeID   = regexp.MustCompile(`^s?[1-9][0-9]*:[0-9]+$`)
	blankLines  = regexp.MustCompile(`\n+`)
	runStopTime = regexp.MustCompile(`^@[1-9][0-9]*$`)
)

// sinceRunStart among the known processes makes the stop look for escaped ones
// from the start of the CLI on.
const sinceRunStart = "@start"

// noStopSignal makes runTreeStopProbe look without sending anything.
const noStopSignal = ""

// runTreeStopProbe signals every process of the run recorded in pidFile and
// prints whether any is left. It needs no kill utility and no terminal server
// in the image. DIRECT says that such a record exists; ROOT means the CLI itself
// is still there, SENT that it took a signal; DENIED means the system refused
// one although its process is there. It falls through when the record does not
// exist. known are the TREE lines of earlier attempts, home is the run's own
// HOME, which tells its escaped commands from other processes.
//
// A process can start between two reads of the table. So the kernel is asked
// for the group as well, in one step, and ABSENT needs both.
//
// A command that keeps handing over to a child must not slip through either.
// readProcessTable misses no process that was there when it ended. A stranger
// whose environment is empty at the moment, as during exec, is asked again. One
// that is gone before it could be judged may have left a child: unless its
// parent is known to be somebody else, the table is read again, and without a
// certain answer in the end the stop is not confirmed.
func runTreeStopProbe(pidFile, home, sig string, known []string, managed bool) string {
	return runTreeProbe(pidFile, home, sig, known, managed, "echo DIRECT; echo \"$crewship_state\"")
}

// runPaneStopProbe is runTreeStopProbe for a terminal pane. The pane's end does
// not prove the end of its session: the terminal server's own evidence, which
// the caller asks for next, is needed too. It knows nothing of what left the
// session, so it does not stand in for a table that was read without a certain
// answer, or for a living group. It is all there is without a valid record, or
// in an image without awk: there a command that left the session goes unseen.
func runPaneStopProbe(pidFile, home, sig string, known []string) string {
	return runTreeProbe(pidFile, home, sig, known, false, `if [ "$crewship_state" = PRESENT ]; then echo PRESENT; elif [ "$crewship_state" = UNKNOWN ] && [ -n "$crewship_looks" ]; then echo UNKNOWN; else echo next >&3; fi`)
}

func runTreeProbe(pidFile, home, sig string, known []string, managed bool, answer string) string {
	// A mismatched managed record may be stale or damaged. Reject it before
	// considering remembered processes or HOME, and again on the group recheck.
	strict := "0"
	if managed {
		strict = "1"
	}
	if !stopSignals[sig] && sig != noStopSignal {
		sig = "TERM"
	}
	skip := ""
	if sig == "INT" {
		// The interrupt asks the CLI to close its turn, its commands included.
		skip = `[ "${crewship_p##*:}" = group ] || continue; `
	}
	send := `crewship_round=0
while [ $crewship_round -lt 20 ]; do
 crewship_round=$((crewship_round+1)); crewship_hit=''
 for crewship_p in $crewship_living; do
  case " $crewship_frozen " in *" $crewship_p "*) continue;; esac
  echo "${crewship_p%%:*}" >&3
  if crewship_error=$(LC_ALL=C; export LC_ALL; kill -STOP "${crewship_p%%:*}" 2>&1); then crewship_frozen="$crewship_frozen $crewship_p"; crewship_hit=1
  else case "$crewship_error" in *ermission\ denied*|*ot\ permitted*) break 2;; esac; fi
 done
 [ -n "$crewship_hit$crewship_more$crewship_unsure" ] || break
 crewship_look || return
done
for crewship_p in $crewship_living; do ` + skip + `if crewship_error=$(LC_ALL=C; export LC_ALL; kill -` + sig + ` "${crewship_p%%:*}" 2>&1); then
 [ "${crewship_p%:*}" != "$crewship_root:$crewship_stamp" ] || echo SENT
else case "$crewship_error" in *ermission\ denied*|*ot\ permitted*) echo DENIED;; esac; fi; done
crewship_thaw
crewship_look || return
`
	if sig == noStopSignal {
		send = ""
	}
	since, sinceStart := "", ""
	var ids []string
	for _, id := range known {
		if runTreeID.MatchString(id) {
			ids = append(ids, id)
		} else if runStopTime.MatchString(id) {
			since = id[1:]
		} else if id == sinceRunStart {
			sinceStart = "crewship_since=$crewship_stamp\n"
		}
	}
	return "if [ -f '" + pidFile + "' ]; then\n" +
		`crewship_known='` + strings.Join(ids, " ") + `'; crewship_since='` + since + `'; crewship_living=''; crewship_frozen=''; crewship_more=''; crewship_unsure=''; crewship_judged=''
` + readProcessTable("/proc", false) + `crewship_learn() { case " $crewship_known " in *" $1 "*) ;; *) crewship_known="$crewship_known $1";; esac; }
crewship_thaw() { for crewship_p in $crewship_frozen; do kill -CONT "${crewship_p%%:*}" 2>/dev/null; done; crewship_frozen=''; }
crewship_guard() {
 trap '' HUP INT TERM PIPE
 crewship_frozen=''; crewship_end=0
 while read -r crewship_p; do case "$crewship_p" in next) crewship_end=1;; *) crewship_frozen="$crewship_frozen $crewship_p";; esac; done
 crewship_thaw
 return $crewship_end
}
crewship_there() {
 IFS= read -r crewship_q 2>/dev/null < "/proc/${1%%:*}/stat" || return 1
 crewship_id=$1; set -- ${crewship_q##*) }
 case "$1" in Z|X) return 1;; esac
 [ "${20}" = "${crewship_id#*:}" ]
}
crewship_judge() {
 for crewship_p in $(` + judgeEnvironments("$crewship_ask", "HOME="+home) + `); do case "$crewship_p" in
  *=own) crewship_p=${crewship_p%=*}; crewship_learn "$crewship_p"; crewship_living="$crewship_living $crewship_p:below"; crewship_more=1;;
  *=empty) crewship_empty="$crewship_empty ${crewship_p%=*}";;
  *=closed) if crewship_there "${crewship_p%=*}"; then crewship_judged="$crewship_judged ${crewship_p%=*}"; else crewship_gone="$crewship_gone ${crewship_p%=*}"; fi;;
  *) crewship_judged="$crewship_judged ${crewship_p%=*}";;
 esac; done
}
crewship_look() {
 crewship_all=$(crewship_table 2>/dev/null | awk -v managed=` + strict + ` -v kin=1 -v self="$$" -v root="$crewship_root" -v stamp="$crewship_stamp" -v want="$crewship_known" -v since="$crewship_since" '` + runTreeAwk + `') || return 1
 crewship_living=''; crewship_more=''; crewship_unsure=''; crewship_ask=''; crewship_kin=''; crewship_empty=''; crewship_gone=''
 case "$crewship_all" in UNREADABLE*) return 1;; esac
 for crewship_p in $crewship_all; do case "$crewship_p" in
  CUT) crewship_unsure=1;;
  s*) crewship_learn "$crewship_p";;
  +*) crewship_p=${crewship_p#+}
   case " $crewship_judged " in *" ${crewship_p%/*} "*) ;; *) crewship_ask="$crewship_ask ${crewship_p%/*}"; crewship_kin="$crewship_kin $crewship_p";; esac;;
  *) crewship_learn "${crewship_p%:*}"; crewship_living="$crewship_living $crewship_p";;
 esac; done
 [ -n "$crewship_ask" ] || return 0
 crewship_judge
 crewship_n=0
 while [ -n "$crewship_empty" ] && [ $crewship_n -lt 10 ]; do
  crewship_n=$((crewship_n+1)); sleep 0.02
  crewship_ask=''; crewship_again=$crewship_empty; crewship_empty=''
  for crewship_p in $crewship_again; do
   crewship_q=''; IFS= read -r crewship_q 2>/dev/null < "/proc/${crewship_p%%:*}/environ" || :
   if [ -n "$crewship_q" ]; then crewship_ask="$crewship_ask $crewship_p"
   elif crewship_there "$crewship_p"; then crewship_empty="$crewship_empty $crewship_p"
   else crewship_gone="$crewship_gone $crewship_p"; fi
  done
  [ -z "$crewship_ask" ] || crewship_judge
 done
 crewship_judged="$crewship_judged$crewship_empty" # it was started without any
 for crewship_p in $crewship_kin; do
  case " $crewship_gone " in *" ${crewship_p%/*} "*) ;; *)
   # Every one asked about has a verdict, unless the reading was cut short.
   case " $crewship_judged $crewship_known " in *" ${crewship_p%/*} "*) ;; *) crewship_unsure=1;; esac
   continue;;
  esac
  case "${crewship_p#*/}" in
  0) ;;
  -) crewship_unsure=1;;
  *) case " $crewship_judged " in *" ${crewship_p#*/} "*) ;; *) crewship_unsure=1;; esac;;
  esac
 done
}
crewship_tree() {
read -r crewship_root crewship_stamp < '` + pidFile + `' || return
case "$crewship_root:$crewship_stamp" in *[!0-9:]*|:*|*:) return;; esac
[ "$crewship_root" -gt 1 ] 2>/dev/null || return
! command -v awk >/dev/null 2>&1 || crewship_looks=1
` + sinceStart + `[ -n "$crewship_since" ] || crewship_since=$(sed 's/^.*) //' "/proc/$$/stat" 2>/dev/null | awk '{print $20}')
crewship_look || return
` + send + `crewship_round=0
while [ -z "$crewship_living" ] && [ $crewship_round -lt 20 ]; do
 [ $crewship_round -lt 2 ] || [ -n "$crewship_unsure" ] || break
 crewship_look || return
 crewship_round=$((crewship_round+1))
done
for crewship_p in $crewship_living; do [ "${crewship_p%:*}" != "$crewship_root:$crewship_stamp" ] || echo ROOT; done
if [ -n "$crewship_living" ]; then crewship_state=PRESENT; return; fi
[ -z "$crewship_unsure" ] || return
if crewship_error=$(LC_ALL=C; export LC_ALL; kill -0 "-$crewship_root" 2>&1); then
 [ ` + strict + ` = 0 ] || return
 # A leader started at another time has the number for a group of its own.
 crewship_q=''; IFS= read -r crewship_q 2>/dev/null < "/proc/$crewship_root/stat" || return
 set -- ${crewship_q##*) }
 [ $# -ge 20 ] && [ "${20}" != "$crewship_stamp" ] && crewship_state=ABSENT
 return
fi
case "$crewship_error" in *o\ such\ process*) crewship_state=ABSENT;; esac
}
{ {
exec 3>&1 1>&4 4>&-
trap crewship_thaw EXIT
trap 'crewship_thaw; exit 1' HUP INT TERM PIPE
crewship_state=UNKNOWN; crewship_looks=''
crewship_tree
crewship_thaw
for crewship_p in $crewship_known; do echo "TREE $crewship_p"; done
[ -z "$crewship_since" ] || echo "TREE @$crewship_since"
` + answer + `
} | crewship_guard; } 4>&1; [ $? -eq 1 ] || exit 0
fi; `
}

// knownRunTree is what earlier stop attempts of the run found below it.
func (o *Orchestrator) knownRunTree(runID string) []string {
	asked := o.stopAsked(runID)
	e := o.stopEscalationFor(runID)
	e.mu.Lock()
	defer e.mu.Unlock()
	known := append([]string(nil), e.tree...)
	if asked || e.asked {
		known = append(known, sinceRunStart)
	}
	return known
}

// rememberRunTree keeps the processes an attempt printed and returns the rest
// of its answer.
func (o *Orchestrator) rememberRunTree(runID, out string) string {
	e := o.stopEscalationFor(runID)
	e.mu.Lock()
	defer e.mu.Unlock()
	answer := strings.TrimSpace(blankLines.ReplaceAllString(runTreeLine.ReplaceAllString(out, ""), "\n"))
	if strings.Contains(answer, "DIRECT\n") {
		e.recorded = true
		answer = strings.ReplaceAll(answer, "DIRECT\n", "")
	}
	if strings.Contains(answer, "SENT\n") {
		o.noteStopDelivered(runID)
		answer = strings.ReplaceAll(answer, "SENT\n", "")
	}
	cliAlive := strings.Contains(answer, "ROOT\n")
	answer = strings.ReplaceAll(answer, "ROOT\n", "")
	refused := strings.Contains(answer, "DENIED\n")
	answer = strings.ReplaceAll(answer, "DENIED\n", "")
	found := runTreeLine.FindAllStringSubmatch(out, -1)
	if answer != "PRESENT" && answer != "ABSENT" {
		// An uncertain answer takes nothing back, but what it did see, and when
		// the stop began, is needed to recognise an escaped child later.
		for _, m := range found {
			if !slices.Contains(e.tree, m[1]) {
				e.tree = append(e.tree, m[1])
			}
		}
		return answer
	}
	e.cliAlive = cliAlive
	if refused && answer == "PRESENT" {
		answer = "REFUSED"
	}
	e.tree = e.tree[:0]
	for _, m := range found {
		e.tree = append(e.tree, m[1])
	}
	return answer
}

// stopDelivered reports that the run's CLI took a stop signal. Only then may
// its end be called stopped when the exit code does not say so: a run that was
// alive after a stop nobody delivered simply finished its work.
func (o *Orchestrator) stopDelivered(runID string) bool {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	r := o.stopRequests.runs[runID]
	return r != nil && r.delivered
}

func (o *Orchestrator) noteStopDelivered(runID string) {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	o.stopRequests.entry(runID).delivered = true
}
