package orchestrator

import "fmt"

func directRunPIDFile(runID string) string { return "/tmp/crewship-direct-" + runID + ".pid" }

// A direct exec needs a container-local process identity too. setsid isolates
// its process group; argv and stdin are preserved, including large prompts.
// The kernel start time protects against signalling a reused PID.
//
// The runtime usually starts an exec as the leader of a session of its own.
// setsid would then have to fork and wait, and the runtime would know only that
// waiting wrapper: ending the exec through the runtime would leave the CLI
// running. So the CLI takes the exec's own process whenever it already leads.
func directRunCommand(runID string, argv []string) []string {
	return directRunCommandWithPIDFile(directRunPIDFile(runID), argv)
}

// DirectRunCommand is the command line an agent without a terminal session is
// started with. The runtime conformance tests start the same one.
func DirectRunCommand(runID string, argv []string) []string {
	return directRunCommand(runID, argv)
}

// Internal callers may keep a distinct identity inside an already owned HOME.
// The ordinary run entrypoint above retains its existing PID path and protocol.
func directRunCommandWithPIDFile(pidFile string, argv []string) []string {
	script := `umask 077; set -C
stamp=$(awk '{print $22}' /proc/$$/stat) || exit 125
[ -n "$stamp" ] || exit 125
printf '%s %s\n' "$$" "$stamp" > "$1" || exit 125
shift
exec "$@"`
	leads := `own=$(awk -v self="$$" '{ s = $0; sub(/^.*\) /, "", s); split(s, f, " "); print (f[3] == self && f[4] == self) }' /proc/$$/stat 2>/dev/null)
script=$1; shift
if [ "$own" = 1 ]; then exec sh -c "$script" crewship-direct "$@"; fi
exec setsid --wait sh -c "$script" crewship-direct "$@"`
	return append([]string{"stdbuf", "-oL", "sh", "-c", leads, "crewship-direct", script, pidFile}, argv...)
}

// isDirectRunCommand reports that the exec's own process becomes the CLI. In a
// terminal session it is only a client of the session.
func isDirectRunCommand(argv []string) bool {
	return len(argv) > 8 && argv[0] == "stdbuf" && argv[5] == "crewship-direct"
}

// Returns before the tmux probe when a direct-exec identity exists. Missing
// identity falls through; it must not be interpreted as absent creation.
func directRunProbe(runID string, stop bool) string {
	return managedDirectRunProbe(runID, stop)
}

// Managed launches calibrate the image utility and fail closed on uncertain group evidence.
func managedDirectRunProbe(runID string, stop bool) string {
	return managedDirectRunProbeAt(directRunPIDFile(runID), stop)
}

func managedDirectRunProbeAt(pidFile string, stop bool) string {
	if stop {
		return managedDirectRunProbeAtSignal(pidFile, "TERM")
	}
	return managedDirectRunProbeAtSignal(pidFile, "")
}

// stopSignals are the kill(1) names a stop probe may send.
var stopSignals = map[string]bool{"TERM": true, "INT": true, "KILL": true}

// managedDirectRunProbeAtSignal is the probe that, with a non-empty signal,
// first sends that signal to the run's process group. The start time is field 22
// of the stat line, read as the 20th after the name: the running program chooses
// its name, and a space in it would shift the fields and hide the process from
// every stop. An unknown signal name
// falls back to TERM so a caller can never splice text into the script.
//
// AppArmor on rootful Podman may refuse even signal 0. Such a refusal names a
// process that exists, and "No such process" still proves the end of a group,
// so a probe that sends nothing goes on. Without the group's end it says UNKNOWN.
//
// Podman leaves an exec in a group outside the container, which reads as 0. The
// form of the group argument is then tried on a group made for that.
func managedDirectRunProbeAtSignal(pidFile, sig string) string {
	signal, refused := "", `*ermission\ denied*|*ot\ permitted*) ;; `
	if sig != "" {
		if !stopSignals[sig] {
			sig = "TERM"
		}
		refused = ""
		// Explicit signal avoids interpreting a negative PID as a signal option.
		// Select the separator by probing our own live process group first.
		signal = `signal_error=$(LC_ALL=C /bin/kill -` + sig + ` $group_separator "-$pid" 2>&1) || { case "$signal_error" in *"No such process"*) ;; *) echo UNKNOWN; exit;; esac; }; `
	}
	return fmt.Sprintf(`if [ -f '%s' ]; then
crewship_reach='crewship_reaches() {
 reach_error=$(LC_ALL=C /bin/kill -0 "$@" 2>&1) && return
 case "$reach_error" in %s*) return 1;; esac
}'
eval "$crewship_reach"
if ! [ -x /bin/kill ] || ! crewship_reaches "$$"; then echo UNKNOWN; exit; fi
own_group=$(awk '{print $5}' /proc/$$/stat) || { echo UNKNOWN; exit; }
case "$own_group" in ''|*[!0-9]*) echo UNKNOWN; exit;; esac
group_separator=''
if [ "$own_group" = 0 ]; then
 group_separator=$(setsid sh -c "$crewship_reach"'
if crewship_reaches -- "-$$"; then echo --; elif crewship_reaches "-$$"; then echo none; fi' 2>/dev/null)
 case "$group_separator" in --) ;; none) group_separator='';; *) echo UNKNOWN; exit;; esac
elif ! [ "$own_group" -gt 1 ]; then echo UNKNOWN; exit
elif crewship_reaches -- "-$own_group"; then group_separator='--'
elif crewship_reaches "-$own_group"; then group_separator=''
else echo UNKNOWN; exit; fi
crewship_probe_group() {
 group_error=$(LC_ALL=C /bin/kill -0 $group_separator "-$1" 2>&1) && { echo PRESENT; return; }
 case "$group_error" in *"No such process"*) echo ABSENT;; *) echo UNKNOWN;; esac
}
read -r pid stamp < '%s' || { echo UNKNOWN; exit; }
case "$pid:$stamp" in *[!0-9:]*|:*) echo UNKNOWN; exit;; esac
[ "$pid" -gt 1 ] 2>/dev/null && [ -n "$stamp" ] || { echo UNKNOWN; exit; }
current=$(sed 's/^.*) //' "/proc/$pid/stat" 2>/dev/null | awk '{print $20}')
if [ "$current" = "$stamp" ]; then
%screwship_probe_group "$pid"
else
 group_state=$(crewship_probe_group "$pid")
 case "$group_state" in ABSENT) echo ABSENT;; *) echo UNKNOWN;; esac
fi
exit
fi; `, pidFile, refused, pidFile, signal)
}
