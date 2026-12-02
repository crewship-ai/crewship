package orchestrator

import "fmt"

func directRunPIDFile(runID string) string { return "/tmp/crewship-direct-" + runID + ".pid" }

// A direct exec needs a container-local process identity too. setsid isolates
// its process group; argv and stdin are preserved, including large prompts.
// The kernel start time protects against signalling a reused PID.
func directRunCommand(runID string, argv []string) []string {
	return directRunCommandWithPIDFile(directRunPIDFile(runID), argv)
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
	return append([]string{"stdbuf", "-oL", "setsid", "--wait", "sh", "-c", script, "crewship-direct", pidFile}, argv...)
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
// first sends that signal to the run's process group. An unknown signal name
// falls back to TERM so a caller can never splice text into the script.
func managedDirectRunProbeAtSignal(pidFile, sig string) string {
	signal := ""
	if sig != "" {
		if !stopSignals[sig] {
			sig = "TERM"
		}
		// Explicit signal avoids interpreting a negative PID as a signal option.
		// Select the separator by probing our own live process group first.
		signal = `signal_error=$(LC_ALL=C /bin/kill -` + sig + ` $group_separator "-$pid" 2>&1) || { case "$signal_error" in *"No such process"*) ;; *) echo UNKNOWN; exit;; esac; }; `
	}
	return fmt.Sprintf(`if [ -f '%s' ]; then
if ! [ -x /bin/kill ] || ! /bin/kill -0 "$$" 2>/dev/null; then echo UNKNOWN; exit; fi
own_group=$(awk '{print $5}' /proc/$$/stat) || { echo UNKNOWN; exit; }
case "$own_group" in ''|*[!0-9]*) echo UNKNOWN; exit;; esac
if ! [ "$own_group" -gt 1 ]; then echo UNKNOWN; exit; fi
group_separator=''
if /bin/kill -0 -- "-$own_group" 2>/dev/null; then group_separator='--'
elif /bin/kill -0 "-$own_group" 2>/dev/null; then group_separator=''
else echo UNKNOWN; exit; fi
crewship_probe_group() {
 group_error=$(LC_ALL=C /bin/kill -0 $group_separator "-$1" 2>&1) && { echo PRESENT; return; }
 case "$group_error" in *"No such process"*) echo ABSENT;; *) echo UNKNOWN;; esac
}
read -r pid stamp < '%s' || { echo UNKNOWN; exit; }
case "$pid:$stamp" in *[!0-9:]*|:*) echo UNKNOWN; exit;; esac
[ "$pid" -gt 1 ] 2>/dev/null && [ -n "$stamp" ] || { echo UNKNOWN; exit; }
current=$(awk '{print $22}' "/proc/$pid/stat" 2>/dev/null)
if [ "$current" = "$stamp" ]; then
%screwship_probe_group "$pid"
else
 group_state=$(crewship_probe_group "$pid")
 case "$group_state" in ABSENT) echo ABSENT;; *) echo UNKNOWN;; esac
fi
exit
fi; `, pidFile, pidFile, signal)
}
