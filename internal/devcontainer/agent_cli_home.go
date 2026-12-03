package devcontainer

import (
	"context"
	"fmt"
	"strings"
)

// Adapter CLIs installed into the agent's home do not belong there.
//
// /home/agent is a persistent named volume. A runtime initialises a new volume
// from the image's /home/agent once, and afterwards the volume hides whatever
// the image carries at that path. Two things followed for a native CLI that an
// installer put into the home (the claude-code feature runs the vendor's
// installer as the agent, which writes ~/.local/share/claude/versions/<v> and
// links ~/.local/bin/claude to it):
//
//   - Every rebuild still ran the CLI the crew's volume was first created
//     with. Measured on dev3 on 3. 12.: the image carried 2.1.335, the volume
//     2.1.332 from 26. 11., and the agent reported cli_version=2.1.332 after
//     an explicit rebuild.
//   - Every new crew copied the CLI into its volume, about 400 MB of the
//     805 MB home volume, which cost 2 s at the first container start on dev3.
//
// relocateHomeAgentCLIs moves each such binary into AgentBinDir, which is
// image-resident and precedes the home bin on the agent's PATH, and removes
// the home copy from the image. Existing volumes keep their old copy, but it
// is no longer the one that resolves.
//
// Only a native executable (ELF) is moved: a script-based CLI such as an npm
// package resolves its own modules relative to its location and would break.

// agentCLIRelocationSalt changes the image cache key of every crew with an
// adapter CLI, so images built before the relocation existed are rebuilt once
// and stop running the home volume's copy.
const agentCLIRelocationSalt = "|agent-cli-image-resident:1"

// relocateHomeAgentCLIs runs as root in the build container after the adapter
// CLIs were verified. runtimeEnv supplies the agent's PATH, so the binary
// found is the one the agent would run.
func relocateHomeAgentCLIs(ctx context.Context, containerID string, bins []string, runtimeEnv map[string]string, exec ExecFunc) error {
	if len(bins) == 0 {
		return nil
	}
	output, exitCode, err := exec(ctx, containerID, []string{"sh", "-c", relocateHomeAgentCLIsScript(bins, runtimeEnv["PATH"])}, "0:0", []string{"HOME=" + agentHome})
	if err != nil {
		return fmt.Errorf("move adapter CLIs out of the agent home: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("move adapter CLIs out of the agent home exited %d: %s", exitCode, strings.TrimSpace(output))
	}
	return nil
}

func relocateHomeAgentCLIsScript(bins []string, pathValue string) string {
	return relocationScript(bins, pathValue, agentHome, AgentBinDir, "/usr/local/bin", "-o 1001 -g 1001 ")
}

// relocationScript is relocateHomeAgentCLIsScript with its locations as
// parameters, so a test can run it against a temporary tree.
func relocationScript(bins []string, pathValue, home, binDir, systemBin, owner string) string {
	quoted := make([]string, 0, len(bins))
	for _, b := range bins {
		quoted = append(quoted, shellQuote(b))
	}
	search := strings.TrimSpace(pathValue)
	if search == "" {
		search = NativeToolPath("${containerEnv:PATH}")
	}
	search = strings.ReplaceAll(search, "${containerEnv:PATH}", "$PATH")
	search = strings.ReplaceAll(search, "${PATH}", "$PATH")
	home = strings.TrimSuffix(home, "/") + "/"
	return `set -e; export PATH="` + search + `"; ` +
		`mkdir -p ` + shellQuote(binDir) + `; ` +
		`for b in ` + strings.Join(quoted, " ") + `; do ` +
		`p=$(command -v "$b" 2>/dev/null) || continue; ` +
		`case "$p" in ` + shellQuote(home) + `*) ;; *) continue ;; esac; ` +
		`r=$(readlink -f "$p") || continue; ` +
		`case "$r" in ` + shellQuote(home) + `*) ;; *) continue ;; esac; ` +
		`[ -f "$r" ] || continue; ` +
		`[ "$(head -c 4 "$r" | od -An -tx1 | tr -d ' \n')" = 7f454c46 ] || continue; ` +
		`d=` + shellQuote(binDir) + `; s=` + shellQuote(systemBin) + `; ` +
		// The claude-code feature also copies the binary to /usr/local/bin;
		// link to an identical copy there instead of storing it twice.
		`if [ -f "$s/$b" ] && cmp -s "$r" "$s/$b"; then ln -sfn "$s/$b" "$d/$b.new"; ` +
		`else install ` + owner + `-m 0755 "$r" "$d/$b.new"; fi; ` +
		`mv -f "$d/$b.new" "$d/$b"; ` +
		`rm -f "$r"; if [ -L "$p" ]; then rm -f "$p"; fi; ` +
		`echo "crewship: moved $b from $r to $d/$b"; ` +
		`done`
}
