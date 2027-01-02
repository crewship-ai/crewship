package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

var runCmd = &cobra.Command{
	Use:               "run <agent-slug> [prompt]",
	Short:             "Run an agent with a prompt",
	ValidArgsFunction: completeAgentSlug,
	Long: `Run an agent with a prompt and stream output to the terminal.

Examples:
  crewship run viktor "Create a REST API"
  crewship run viktor --prompt @task.txt
  crewship run viktor --prompt @-           # read from stdin
  cat issue.md | crewship run viktor --stdin "fix"  # stdin appended as context
  git diff | crewship run viktor --stdin "review" --with-git-status
  crewship run viktor --interactive
  crewship run viktor --chat <chatId> "follow-up question"`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		estimate, _ := cmd.Flags().GetBool("estimate")
		offline := dryRun || estimate

		// Auth/workspace + agent resolution are skipped for offline modes
		// (--dry-run / --estimate) so users can preview prompts and token
		// counts without a login or server.
		if !offline {
			if err := requireAuth(); err != nil {
				return err
			}
			if err := requireWorkspace(); err != nil {
				return err
			}
		}

		agentSlug := args[0]
		var client *cli.Client
		var agentID string
		if !offline {
			client = newAPIClient()
			id, err := resolveAgentID(client, agentSlug)
			if err != nil {
				return err
			}
			agentID = id
		}

		projectVersions, _ := cmd.Flags().GetStringArray("project-file-version")
		if len(projectVersions) > 16 {
			return fmt.Errorf("select at most 16 project file versions")
		}
		flagPrompt, _ := cmd.Flags().GetString("prompt")
		withGitDiff, _ := cmd.Flags().GetBool("with-git-diff")
		withGitDiffStaged, _ := cmd.Flags().GetBool("with-git-staged")
		withGitLog, _ := cmd.Flags().GetBool("with-git-log")
		withGitStatus, _ := cmd.Flags().GetBool("with-git-status")
		withFiles, _ := cmd.Flags().GetStringSlice("with-file")
		withCmds, _ := cmd.Flags().GetStringSlice("with-cmd")
		paste, _ := cmd.Flags().GetBool("paste")
		stdinCtx, _ := cmd.Flags().GetBool("stdin")

		var positional []string
		if len(args) > 1 {
			positional = args[1:]
		}

		prompt, err := cli.BuildPrompt(cmd.Context(), cli.PromptOptions{
			Positional:        positional,
			PromptFlag:        flagPrompt,
			AutoStdin:         true,
			StdinContext:      stdinCtx,
			Notice:            os.Stderr,
			WithGitDiff:       withGitDiff,
			WithGitDiffStaged: withGitDiffStaged,
			WithGitLog:        withGitLog,
			WithGitStatus:     withGitStatus,
			WithFiles:         withFiles,
			WithCmds:          withCmds,
			Paste:             paste,
		})
		if err != nil {
			return err
		}

		// Plan mode is a prompt-prefix injection rather than a server
		// flag — see cmd_plan.go for the full rationale. Reset latches
		// on the way out so a second invocation in the same process
		// (REPL turn, test) sees a clean slate.
		defer ResetAIFirstLatches()
		planFlag, _ := cmd.Flags().GetBool("plan")
		if planFlag {
			planModeRequested = true
		}
		prompt = ApplyPlanFlag(prompt)

		if eff, _ := cmd.Flags().GetString("effort"); eff != "" {
			if err := SetEffort(eff); err != nil {
				return err
			}
		}
		if st, _ := cmd.Flags().GetBool("show-thinking"); st {
			SetShowThinking(true)
		}

		interactive, _ := cmd.Flags().GetBool("interactive")
		noStream, _ := cmd.Flags().GetBool("no-stream")
		waitFlag, _ := cmd.Flags().GetBool("wait")
		noStream = noStream || waitFlag
		quiet, _ := cmd.Flags().GetBool("quiet")
		existingChat, _ := cmd.Flags().GetString("chat")
		timeoutSecs, _ := cmd.Flags().GetInt("timeout")
		plan, _ := cmd.Flags().GetBool("plan")
		queueIfBusy, _ := cmd.Flags().GetBool("queue-if-busy")
		if queueIfBusy && interactive {
			return fmt.Errorf("--queue-if-busy cannot be used with --interactive")
		}
		clientMessageID, _ := cmd.Flags().GetString("client-message-id")
		if clientMessageID != "" {
			if interactive {
				return fmt.Errorf("--client-message-id cannot be used with --interactive")
			}
			if existingChat == "" {
				return fmt.Errorf("--client-message-id needs --chat: a retry must go to the same chat")
			}
			if !validCLIClientMessageID(clientMessageID) {
				return fmt.Errorf("--client-message-id must be 1-128 letters, digits, . _ : or -")
			}
		}
		documentTarget, err := runTargetMetadata(cmd, existingChat, !interactive && !offline && !plan)
		if err != nil {
			return err
		}

		extras := readRunExtrasFlags(cmd)
		if err := extras.validate(prompt, existingChat, interactive, documentTarget != nil); err != nil {
			return err
		}
		// An attachment-only send is a real message (a file with no caption),
		// and an ask form brings its own text.
		if !interactive && prompt == "" && len(extras.attach) == 0 && extras.askForm == "" {
			return fmt.Errorf("prompt is required (provide as argument, --prompt flag, or use --interactive)")
		}

		if dryRun {
			fmt.Print(prompt)
			if !strings.HasSuffix(prompt, "\n") {
				fmt.Println()
			}
			return nil
		}

		if estimate {
			fmt.Print(cli.FormatEstimate(prompt))
			return nil
		}

		if timeoutSecs > 0 {
			client.HTTPClient.Timeout = time.Duration(timeoutSecs) * time.Second
		}

		// Create or reuse chat
		chatID := existingChat
		if chatID == "" {
			// Tag the session as CLI-origin so the SessionsSidebar in
			// the chat UI shows a violet "CLI" chip — lets the user
			// tell at a glance which sessions were spun up from a
			// terminal vs the web UI. ChatCreationBody folds in plan /
			// effort metadata when active.
			restricted, err := restrictedAgentRunProfile(client, agentID)
			if err != nil {
				return err
			}
			if !restricted && len(projectVersions) > 0 {
				return fmt.Errorf("project file versions require a restricted native run")
			}
			path := "/api/v1/agents/" + agentID + "/chats"
			body := ChatCreationBody()
			if restricted {
				path = "/api/v1/agents/" + agentID + "/restricted-cli-chats"
				body = map[string]any{}
			}
			resp, err := client.Post(path, body)
			if err != nil {
				return fmt.Errorf("create chat: %w", err)
			}
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			var chatResult struct {
				ID string `json:"id" yaml:"id"`
			}
			if err := cli.ReadJSON(resp, &chatResult); err != nil {
				return err
			}
			chatID = chatResult.ID
		}

		restricted, err := restrictedChatProfile(client, chatID)
		if err != nil {
			return err
		}
		if restricted {
			if queueIfBusy {
				return fmt.Errorf("--queue-if-busy needs a trusted human chat; a restricted chat has no message queue")
			}
			if clientMessageID != "" {
				return fmt.Errorf("--client-message-id needs a trusted human chat")
			}
			if documentTarget != nil {
				return fmt.Errorf("targeted Document and artifact edits require a trusted human chat")
			}
			if extras.any() {
				return fmt.Errorf("--attach, --page, --artifact, --ask-form and --create-document require a trusted human chat")
			}
			if interactive {
				return fmt.Errorf("restricted text interactive mode is not yet supported")
			}
			saveFile, err := openSaveFile(cmd)
			if err != nil {
				return err
			}
			if saveFile != nil {
				defer saveFile.Close()
			}
			commandCtx := cmd.Context()
			if commandCtx == nil {
				commandCtx = context.Background()
			}
			signalCtx, stop := signal.NotifyContext(commandCtx, os.Interrupt, syscall.SIGTERM)
			defer stop()
			if timeoutSecs <= 0 {
				client = client.WithTimeout(5 * time.Minute)
			}
			return runRestrictedText(client.WithContext(signalCtx), chatID, prompt, resolveMarkdownFromCmd(cmd), saveFile, noStream, projectVersions)
		}

		if len(projectVersions) > 0 {
			return fmt.Errorf("project file versions require a restricted native run")
		}
		// After the restricted-chat refusal above, so a restricted chat makes
		// no page reads.
		if len(extras.artifacts) > 0 {
			if err := extras.resolveArtifactRefs(client); err != nil {
				return err
			}
		}

		defer func() { runMessageExtras = nil }()
		prompt, err = prepareRunExtras(cmd.Context(), client, agentID, chatID, prompt, extras)
		if err != nil {
			return err
		}
		// Get WS token
		wsToken, err := cli.WSTokenFromServer(client)
		if err != nil {
			return fmt.Errorf("get WS token: %w", err)
		}

		server := streamServerURL()

		md := resolveMarkdownFromCmd(cmd)
		saveFile, err := openSaveFile(cmd)
		if err != nil {
			return err
		}
		if saveFile != nil {
			defer saveFile.Close()
		}

		maxTurns, _ := cmd.Flags().GetInt("max-turns")
		setRunQueueIfBusy(queueIfBusy, timeoutSecs)
		defer setRunQueueIfBusy(false, 0)
		runClientMessageID, runExistingChat = clientMessageID, existingChat != ""
		defer func() { runClientMessageID, runExistingChat = "", false }()

		if interactive {
			return runInteractive(server, wsToken, agentID, agentSlug, chatID, prompt, quiet, md, saveFile, maxTurns)
		}

		if noStream {
			return runNoStream(server, wsToken, agentID, chatID, prompt, quiet, md, saveFile, maxTurns, documentTarget)
		}

		return runStream(server, wsToken, agentID, agentSlug, chatID, prompt, quiet, md, saveFile, maxTurns, documentTarget)
	},
}

// resolveMarkdownFromCmd reads --markdown / --no-markdown and returns a renderer
// (or nil if rendering is disabled). Callers pass the result through to
// streaming/no-stream printers.
func resolveMarkdownFromCmd(cmd *cobra.Command) *cli.MarkdownRenderer {
	on, _ := cmd.Flags().GetBool("markdown")
	off, _ := cmd.Flags().GetBool("no-markdown")
	setting := ""
	if cliCfg != nil {
		setting = cliCfg.Markdown
	}
	if cli.ResolveMarkdown(setting, on, off, flagNoColor) {
		return cli.NewMarkdownRenderer()
	}
	return nil
}

// openSaveFile reads the --save flag and opens an atomic file for tee'ing
// agent text. Returns (nil, nil) when the flag is unset.
//
// Atomic = a tempfile in the target's directory; the caller must call
// Commit() on the success path. A crash mid-stream leaves the previous
// file (or no file) intact rather than a half-written replacement.
//
// Files are truncated on commit — `--save` is "save this run's output",
// not "append to a log". Append behaviour is trivially available via
// shell `tee -a` if the user really wants it.
func openSaveFile(cmd *cobra.Command) (*cli.AtomicFile, error) {
	path, _ := cmd.Flags().GetString("save")
	if path == "" {
		return nil, nil
	}
	f, err := cli.NewAtomicFile(path)
	if err != nil {
		return nil, fmt.Errorf("open save file: %w", err)
	}
	return f, nil
}

func runStream(serverURL, wsToken, agentID, agentSlug, chatID, prompt string, quiet bool, md *cli.MarkdownRenderer, save *cli.AtomicFile, maxTurns int, targets ...map[string]any) error {
	ws, err := cli.NewWSClient(serverURL, wsToken)
	if err != nil {
		return err
	}
	defer ws.Close()

	channel := "session:" + chatID
	if err := ws.Subscribe(channel); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

	if !quiet {
		fmt.Fprintf(os.Stderr, "%s[agent: %s]%s Starting run...\n", cli.Dim, agentSlug, cli.Reset)
	}

	defer func() { activeRunStop = nil }()
	if runQueueIfBusy || runClientMessageID != "" || runExistingChat {
		defer nameThisSend()()
		// A queued message is not this command's run until its turn
		// starts, so the stop handler is installed only then (run_queue.go).
		// A send with a client message id may be answered as already
		// accepted instead, which the same wait reads.
		qw := newQueueWait(ws, chatID, runQueueTimeout, quiet)
		defer qw.close()
		if err := sendRunMessageWithExtras(ws, "agent:"+agentID, chatID, prompt, maxTurns, targets...); err != nil {
			return fmt.Errorf("send message: %w", err)
		}
		src, err := qw.awaitTurn()
		if done, derr := alreadyAcceptedOutcome(err, chatID, quiet); done {
			return derr
		}
		if err != nil {
			return err
		}
		for {
			stop, detach := installRunStop(ws, chatID)
			activeRunStop = stop
			err := streamEvents(src, quiet, md, save)
			detach()
			var kept *keptWaiting
			if !errors.As(err, &kept) {
				return err
			}
			activeRunStop = nil
			if stop.wasRequested() {
				return &queuedWaitError{ChatID: chatID, MessageID: kept.MessageID, Reason: "interrupted"}
			}
			if src, err = qw.awaitKept(kept); err != nil {
				return err
			}
		}
	}

	// SIGINT/SIGTERM: the first asks the server to stop the run and keeps
	// reading until the run confirms it; the second terminates the process.
	// See cmd_chat_stop.go.
	stop, detach := installRunStop(ws, chatID)
	defer detach()
	activeRunStop = stop

	agentChannel := "agent:" + agentID
	if err := sendRunMessageWithExtras(ws, agentChannel, chatID, prompt, maxTurns, targets...); err != nil {
		return fmt.Errorf("send message: %w", err)
	}

	return streamEvents(ws, quiet, md, save)
}

func printBuildProgress(content string) {
	fmt.Fprintf(os.Stderr, "%s[building]%s %s\n", cli.Dim, cli.Reset, sanitizeTerminal(content))
}

func runNoStream(serverURL, wsToken, agentID, chatID, prompt string, quiet bool, md *cli.MarkdownRenderer, save *cli.AtomicFile, maxTurns int, targets ...map[string]any) error {
	ws, err := cli.NewWSClient(serverURL, wsToken)
	if err != nil {
		return err
	}
	defer ws.Close()

	channel := "session:" + chatID
	if err := ws.Subscribe(channel); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

	var src chatEventSource = ws
	var stop *runStop
	var qw *queueWait
	if runQueueIfBusy || runClientMessageID != "" || runExistingChat {
		defer nameThisSend()()
		// The stop handler waits for the queued message's own turn
		// (run_queue.go).
		qw = newQueueWait(ws, chatID, runQueueTimeout, quiet)
		defer qw.close()
		if err := sendRunMessageWithExtras(ws, "agent:"+agentID, chatID, prompt, maxTurns, targets...); err != nil {
			return fmt.Errorf("send message: %w", err)
		}
		turn, err := qw.awaitTurn()
		if done, derr := alreadyAcceptedOutcome(err, chatID, quiet); done {
			return derr
		}
		if err != nil {
			return err
		}
		src = turn
	} else {
		s, detach := installRunStop(ws, chatID)
		defer detach()
		stop = s
		agentChannel := "agent:" + agentID
		if err := sendRunMessageWithExtras(ws, agentChannel, chatID, prompt, maxTurns, targets...); err != nil {
			return fmt.Errorf("send message: %w", err)
		}
	}

	// Collect all text, display only at the end. Terminal state is tracked
	// so that callers (e.g. `crewship seed --smoke-test` which execs this
	// subprocess) see a non-zero exit + diagnostic on error, instead of a
	// silent success. The collect loop is shared with routine iterate
	// (collectAgentStream, #998); timeout 0 = block until the server closes
	// the stream, the historical interactive behaviour.
	var onBuild func(string)
	if !quiet {
		onBuild = printBuildProgress
	}
	var res collectResult
	for {
		detach := func() {}
		if qw != nil {
			stop, detach = installRunStop(ws, chatID)
		}
		res = collectAgentStreamWithProgress(src, 0, onBuild, stop)
		detach()
		if res.Kept == nil || qw == nil {
			break
		}
		if stop.wasRequested() {
			return &queuedWaitError{ChatID: chatID, MessageID: res.Kept.MessageID, Reason: "interrupted"}
		}
		var err error
		if src, err = qw.awaitKept(res.Kept); err != nil {
			return err
		}
	}
	if res.Kept != nil {
		return res.Kept
	}
	if !res.Cancelled && (res.StopEndedUnconfirmed || stop.endedUnconfirmed()) {
		// The run is over, but the server never confirmed that the stop
		// ended it (an older server). Its output is printed; the outcome is
		// neither "cancelled" nor a hang.
		if res.Text != "" {
			fmt.Print(sanitizeTerminal(res.Text))
			if !strings.HasSuffix(res.Text, "\n") {
				fmt.Println()
			}
		}
		if !quiet {
			fmt.Fprintf(os.Stderr, "%s[ended — stop not confirmed]%s\n", cli.Yellow, cli.Reset)
		}
		return stopEndedUnconfirmedError()
	}
	if res.Cancelled {
		// A confirmed stop: whatever text arrived is the answer, and an empty
		// reply is not the "agent returned no text" failure below.
		if res.Text != "" {
			fmt.Print(sanitizeTerminal(res.Text))
			if !strings.HasSuffix(res.Text, "\n") {
				fmt.Println()
			}
		}
		if !quiet {
			fmt.Fprintf(os.Stderr, "%s[cancelled]%s\n", cli.Yellow, cli.Reset)
		}
		return nil
	}
	streamErr := res.StreamErr
	gotDone := res.GotDone
	readErr := res.ReadErr

	text := res.Text
	if text != "" {
		// Save un-styled, control-char-stripped text to file so the saved
		// artefact is plain markdown — useful for piping into tools or
		// committing. Sanitising before write means a malicious tool
		// result that emitted ANSI/OSC sequences can't survive into the
		// persisted artifact (and surprise the next `cat saved.md`).
		// Failures here (disk full, permission denied) propagate as a
		// non-zero exit so scripts can rely on the artefact being
		// either complete or known-broken.
		safeText := sanitizeTerminal(text)
		if save != nil {
			if _, err := save.WriteString(safeText); err != nil {
				return fmt.Errorf("save write: %w", err)
			}
			if !strings.HasSuffix(safeText, "\n") {
				if _, err := save.WriteString("\n"); err != nil {
					return fmt.Errorf("save write: %w", err)
				}
			}
			// Commit only on a clean stream — error/missing-done branches below
			// fall through without committing so the tempfile is discarded.
			if streamErr == "" && gotDone {
				if err := save.Commit(); err != nil {
					return fmt.Errorf("save commit: %w", err)
				}
			}
		}
		toPrint := text
		if md != nil {
			toPrint = md.Render(text)
		} else {
			// Strip control characters (ANSI escapes, OSC sequences,
			// cursor manipulation) from raw model output before
			// printing — agents have no legitimate need to drive the
			// terminal, and a malicious tool result could otherwise
			// rewrite the user's scrollback. The markdown renderer
			// already does its own sanitisation, so the strip only
			// runs on the raw path.
			toPrint = sanitizeTerminal(toPrint)
		}
		fmt.Print(toPrint)
		if !strings.HasSuffix(toPrint, "\n") {
			fmt.Println()
		}
	}

	// Failure cases — emit a clear stderr message so exec callers can diagnose,
	// and return an error so the process exits non-zero.
	//
	// The bounce is checked first: it is the one outcome where the agent
	// never ran at all, so the generic "no text"/"no done" diagnostics below
	// would name the wrong cause. Non-zero exit like the rest, so
	// `crewship run x "y" || alert` notices, and worded as a wait rather
	// than a failure because the remedy is to retry once the agent frees up.
	if res.Busy {
		label, notice, err := busyRefusal(res.BusyNotice, res.ServerFull, res.CrewFull)
		fmt.Fprintf(os.Stderr, "%s%s%s %s\n", cli.Yellow, label, cli.Reset, notice)
		return err
	}
	if res.Refused != nil {
		return res.Refused
	}
	if streamErr != "" {
		fmt.Fprintf(os.Stderr, "%s[error]%s %s\n", cli.Red, cli.Reset, streamErr)
		return fmt.Errorf("agent error: %s", streamErr)
	}
	// Whatever arrived is printed above; it is not the whole reply.
	if stop.didTimeOut() {
		return fmt.Errorf("stop was requested but the run did not confirm it within %s", runStopGrace)
	}
	if !gotDone && stop.wasRequested() {
		return stopLostError()
	}
	if text == "" {
		if readErr != nil {
			fmt.Fprintf(os.Stderr, "%s[error]%s connection closed before any output: %v\n",
				cli.Red, cli.Reset, readErr)
			return fmt.Errorf("connection closed before any output: %w", readErr)
		}
		if !gotDone {
			fmt.Fprintln(os.Stderr, cli.Red+"[error]"+cli.Reset+" stream ended without done event and no text received")
			return fmt.Errorf("stream ended without done event and no text received")
		}
		fmt.Fprintln(os.Stderr, cli.Red+"[error]"+cli.Reset+" agent returned no text")
		return fmt.Errorf("agent returned no text")
	}
	if !gotDone {
		if readErr != nil {
			return fmt.Errorf("connection closed before the reply was complete: %w", readErr)
		}
		return fmt.Errorf("stream ended before the reply was complete")
	}
	return nil
}

func runInteractive(serverURL, wsToken, agentID, agentSlug, chatID, initialPrompt string, quiet bool, md *cli.MarkdownRenderer, save *cli.AtomicFile, maxTurns int) error {
	ws, err := cli.NewWSClient(serverURL, wsToken)
	if err != nil {
		return err
	}
	defer ws.Close()

	channel := "session:" + chatID
	if err := ws.Subscribe(channel); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

	agentChannel := "agent:" + agentID

	if !quiet {
		fmt.Fprintf(os.Stderr, "%s[agent: %s]%s Ready. Type your message (Ctrl+D to exit):\n\n",
			cli.Dim, agentSlug, cli.Reset)
	}

	// Handle Ctrl+C: cancel current run, second Ctrl+C terminates
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT)
	go func() {
		for range sig {
			ws.CancelMessage(chatID)
		}
	}()

	// If initial prompt given, send it first
	if initialPrompt != "" {
		if err := ws.SendMessage(agentChannel, chatID, initialPrompt, maxTurns); err != nil {
			return fmt.Errorf("send message: %w", err)
		}
		if err := streamEvents(ws, quiet, md, save); err != nil {
			return err
		}
	}

	scanner := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("\n> ")
		if !scanner.Scan() {
			// Ctrl+D
			if !quiet {
				fmt.Fprintf(os.Stderr, "\n%s[session ended]%s\n", cli.Dim, cli.Reset)
			}
			return nil
		}

		input := strings.TrimSpace(scanner.Text())
		if input == "" {
			continue
		}

		if err := ws.SendMessage(agentChannel, chatID, input, maxTurns); err != nil {
			return fmt.Errorf("send message: %w", err)
		}

		if err := streamEvents(ws, quiet, md, save); err != nil {
			return err
		}
	}
}

func streamEvents(ws chatEventSource, quiet bool, md *cli.MarkdownRenderer, save *cli.AtomicFile) error {
	startedAt := time.Now()
	flush := func() {
		if md != nil {
			fmt.Print(md.Flush())
		}
	}
	// saveErr captures the first error from Write/Commit so a script-mode
	// caller can detect that --save failed even though the on-screen
	// stream looked fine. Returning it from streamEvents propagates to a
	// non-zero exit at the cobra level.
	var saveErr error
	emitText := func(s string) {
		// Sanitise once so both the save file and the raw-terminal
		// branch get control-char-stripped bytes. The markdown
		// renderer does its own escaping so it still gets the
		// original `s`. Saved files are meant to be plain markdown
		// the user can re-process — not a screencast of ANSI codes.
		safe := sanitizeTerminal(s)
		if save != nil && saveErr == nil {
			if _, err := save.WriteString(safe); err != nil {
				saveErr = fmt.Errorf("save write: %w", err)
				fmt.Fprintf(os.Stderr, "%s[save]%s write failed: %v\n", cli.Yellow, cli.Reset, err)
			}
		}
		if md != nil {
			fmt.Print(md.Write(s))
		} else {
			// Raw text from the agent flows straight to the user's
			// terminal — strip control chars so a tool result can't
			// emit ANSI escapes / OSC links and rewrite the scrollback.
			fmt.Print(safe)
		}
	}
	// joinErrs combines a save-time error with a stream-time error so
	// the caller sees both. Without this, "agent error" and "save commit
	// failed" together would lose one — exit-code reliability matters
	// for scripts wrapping run/ask.
	joinErrs := func(streamErr error) error {
		if saveErr != nil && streamErr != nil {
			return fmt.Errorf("%v; %w", saveErr, streamErr)
		}
		if streamErr != nil {
			return streamErr
		}
		return saveErr
	}
	var closeReason string
	var wait provisioningWait
	for {
		msg, err := ws.ReadMessage()
		if err != nil {
			flush()
			// A dropped WS connection is a real failure — exit non-zero so
			// scripts (e.g. `crewship run x "y" || alert`) notice. Was
			// previously masking this as success when --save was unset.
			// #1386: if the server sent a rejection frame just before the
			// close, print WHY instead of a bare "ws read: EOF".
			if closeReason != "" {
				return joinErrs(fmt.Errorf("server rejected the connection: %s", closeReason))
			}
			if activeRunStop.endedUnconfirmed() {
				// A done followed the stop, but the server never
				// acknowledged it: an older server. The run is over and
				// its output complete; the stop is not confirmed.
				if save != nil && saveErr == nil {
					if err := save.Commit(); err != nil {
						saveErr = fmt.Errorf("save commit: %w", err)
					}
				}
				if !quiet {
					fmt.Fprintf(os.Stderr, "\n%s[ended — stop not confirmed]%s\n", cli.Yellow, cli.Reset)
				}
				return joinErrs(stopEndedUnconfirmedError())
			}
			if activeRunStop.didTimeOut() {
				return joinErrs(fmt.Errorf("stop was requested but the run did not confirm it within %s", runStopGrace))
			}
			if activeRunStop.wasRequested() {
				return joinErrs(stopLostError())
			}
			return joinErrs(fmt.Errorf("ws read: %w", err))
		}

		if refused, ok := sendRefused(msg); ok {
			flush()
			return joinErrs(refused)
		}

		// #1386: the server writes one error/session_revoked frame before
		// closing a refused connection. Capture its reason so the EOF above
		// can report it (x/net/websocket drops the WS close reason itself).
		if reason, ok := cli.CloseReason(msg); ok {
			closeReason = reason
			continue
		}

		if activeRunStop.wasRequested() {
			if activeRunStop.noteAccepted(msg) {
				continue
			}
			if matched, cancelled := cancellationResult(msg, activeRunStop.chatID, activeRunStop.requestID); matched {
				flush()
				why := stopReasonText[cancellationReason(msg)]
				if !cancelled {
					if why == "" {
						why = "server did not confirm cancellation"
					}
					return joinErrs(fmt.Errorf("%w: %s", errStopUnconfirmed, why))
				}
				if why != "" {
					fmt.Fprintf(os.Stderr, "\n%s[note]%s %s\n", cli.Yellow, cli.Reset, why)
				}
				if save != nil && saveErr == nil {
					saveErr = save.Commit()
				}
				if !quiet {
					fmt.Fprintf(os.Stderr, "\n%s[cancelled]%s\n", cli.Yellow, cli.Reset)
				}
				maybeNotifyRunComplete(startedAt, "", "CANCELLED")
				return saveErr
			}
		}

		event, err := cli.ParseChatEvent(msg)
		if err != nil || event == nil {
			if msg.Type == "pong" || msg.Type == "ping" {
				continue
			}
			continue
		}

		wait.observe(event)
		switch event.Type {
		case wsproto.CrewProvisioningEventType:
			if failed, notice := provisioningFailed(event); failed {
				flush()
				fmt.Fprintf(os.Stderr, "%s[error]%s %s\n", cli.Red, cli.Reset, notice)
				maybeNotifyRunComplete(startedAt, "", "FAILED")
				return joinErrs(fmt.Errorf("environment build failed to start: %s", notice))
			}
			if !quiet {
				printBuildProgress(event.Content)
			}
		case "text":
			emitText(event.Content)
		case "thinking":
			// --show-thinking emits the full reasoning to stdout so it
			// becomes part of the captured output; --quiet alone still
			// suppresses the dim stderr peek. Untruncated text can be
			// huge for some models — that's the user's choice.
			// sanitizeTerminal strips any control chars the model
			// emitted before they reach the user's terminal.
			thinking := sanitizeTerminal(event.Content)
			if showThinking {
				fmt.Print(thinking)
				if !strings.HasSuffix(thinking, "\n") {
					fmt.Println()
				}
			} else if !quiet {
				fmt.Fprintf(os.Stderr, "%s[thinking]%s %s\n", cli.Gray, cli.Reset, truncate(thinking, 100))
			}
		case "tool_call":
			if !quiet {
				fmt.Fprintf(os.Stderr, "%s[tool]%s %s\n", cli.Cyan, cli.Reset, truncate(sanitizeTerminal(event.Content), 100))
			}
		case "tool_result":
			if !quiet && flagVerbose {
				fmt.Fprintf(os.Stderr, "%s[result]%s %s\n", cli.Gray, cli.Reset, truncate(sanitizeTerminal(event.Content), 200))
			}
		case "status":
			if !quiet {
				fmt.Fprintf(os.Stderr, "%s[status]%s %s\n", cli.Dim, cli.Reset, sanitizeTerminal(event.Content))
			}
		case "result":
			// The run's summary (cost, tokens, turns) — what the web chat shows
			// under the reply.
			if summary := formatResultSummary(event.Metadata); !quiet && summary != "" {
				flush()
				fmt.Fprintf(os.Stderr, "%s[summary]%s %s\n", cli.Dim, cli.Reset, sanitizeTerminal(summary))
			}
		case "user_message":
			// The server's echo of this send, emitted once it is persisted. For
			// an ask form it is the delivery confirmation (the web sheet waits
			// for exactly this); otherwise it repeats what was just typed.
			if id := askSubmissionIDFromExtras(); id != "" && metaStr(eventMeta(event.Metadata), "ask_submission_id") == id && !quiet {
				fmt.Fprintf(os.Stderr, "%s[form delivered]%s\n", cli.Green, cli.Reset)
			}
		case "ask_submission_error":
			// A refused form: private to this sender, nothing was saved, and the
			// server sends no done after it — so it ends the exchange here.
			flush()
			notice := sanitizeTerminal(askSubmissionErrorText(event.Content, event.Metadata))
			fmt.Fprintf(os.Stderr, "%s[form refused]%s %s\n", cli.Red, cli.Reset, notice)
			return joinErrs(fmt.Errorf("form refused: %s", notice))
		case wsproto.AgentBusyEventType:
			// The send bounced off the per-agent run lock (#2269): the agent
			// already has a live run, this message was NOT persisted, and the
			// server deliberately sends no terminal `done` after this frame —
			// emitting one would travel the shared session channel and
			// finalize the WINNING sender's live turn mid-generation
			// (internal/ws/client.go). So this frame IS the end of the
			// exchange, and a client that does not return here waits for a
			// `done` that is never coming: before this case existed,
			// `crewship run` against a busy agent hung silently until the
			// caller's own timeout killed it.
			//
			// Non-zero exit, like every other unstarted-run path, so
			// `crewship run x "y" || alert` notices. No maybeNotifyRunComplete:
			// nothing ran, so there is no completion to report — the notice
			// below is the whole outcome.
			flush()
			// Same as the error case: leave save uncommitted so the caller's
			// deferred Close discards the tempfile rather than truncating a
			// previous artefact over a run that never produced output.
			label, notice, busyErr := busyRefusal(sanitizeTerminal(event.Content), isServerCapacity(event.Metadata), isCrewCapacity(event.Metadata))
			fmt.Fprintf(os.Stderr, "%s%s%s %s\n", cli.Yellow, label, cli.Reset, notice)
			return joinErrs(busyErr)
		case "error":
			flush()
			if kept, ok := keptFrame(event); ok {
				return joinErrs(kept)
			}
			// Don't commit save — defer Close in the caller discards the
			// tempfile so an aborted run never overwrites a previous artefact.
			// Sanitise once and reuse so both the stderr line and the
			// returned error string are uniformly free of control chars.
			safeErr := sanitizeTerminal(event.Content)
			fmt.Fprintf(os.Stderr, "%s[error]%s %s\n", cli.Red, cli.Reset, safeErr)
			maybeNotifyRunComplete(startedAt, "", "FAILED")
			return joinErrs(fmt.Errorf("agent error: %s", safeErr))
		case "done":
			if wait.deferredDone() {
				// The send was parked behind an environment build; this done
				// closes the deferral, not the run. The server replays the
				// message on this same session channel once the build
				// finishes and ends that run with its own done (or error).
				continue
			}
			if activeRunStop.wasRequested() {
				// Not a confirmation. noteDone arms the bounded fallback
				// for a server that never acknowledged the stop.
				activeRunStop.noteDone()
				continue
			}
			flush()
			if save != nil && saveErr == nil {
				if err := save.Commit(); err != nil {
					saveErr = fmt.Errorf("save commit: %w", err)
					fmt.Fprintf(os.Stderr, "%s[save]%s commit failed: %v\n", cli.Yellow, cli.Reset, err)
				}
			}
			if !quiet {
				fmt.Fprintf(os.Stderr, "\n%s[done]%s\n", cli.Green, cli.Reset)
			}
			maybeNotifyRunComplete(startedAt, "", "COMPLETED")
			return saveErr
		default:
			// An event type this client does not know. Silence here is how
			// the agent_busy hang survived: the server sent a frame, the
			// switch ignored it, and the loop went back to waiting for a
			// `done` that the server had already decided not to send. Under
			// -v, say what arrived so the next unhandled frame is one grep
			// away instead of an unexplained stall.
			if label, detail, ok := describeSessionEvent(event.Type, event.Content, event.Metadata); ok {
				if !quiet {
					fmt.Fprintf(os.Stderr, "%s[%s]%s %s\n", cli.Dim, label, cli.Reset, sanitizeTerminal(detail))
				}
			} else if flagVerbose {
				fmt.Fprintf(os.Stderr, "%s[unhandled event]%s type=%q content=%s\n",
					cli.Gray, cli.Reset, event.Type, truncate(sanitizeTerminal(event.Content), 120))
			}
		}
	}
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if utf8.RuneCountInString(s) > n {
		runes := []rune(s)
		return string(runes[:n-3]) + "..."
	}
	return s
}

var runListCmd = &cobra.Command{
	Use:   "list",
	Short: "List recent runs across all agents",
	Long: `List recent runs across all agents. With --format json, each run includes
mission_id, mission_identifier, crew_slug, pipeline_slug and pipeline_status
when recorded. Use --view running_agents with an optional --limit for live agent runs.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		page, _ := cmd.Flags().GetInt("page")
		if page < 1 || page > 1_000_000 {
			return fmt.Errorf("--page must be between 1 and 1000000")
		}
		limit, _ := cmd.Flags().GetInt("limit")
		if limit < 1 || limit > 100 {
			return fmt.Errorf("--limit must be between 1 and 100")
		}
		q := url.Values{}
		if view, _ := cmd.Flags().GetString("view"); view != "" {
			if view != "running_agents" {
				return fmt.Errorf("--view must be running_agents")
			}
			for _, name := range []string{"status", "agent", "mission", "trigger", "tag", "page"} {
				if cmd.Flags().Changed(name) {
					return fmt.Errorf("--view cannot be combined with --%s", name)
				}
			}
			q.Set("view", view)
		}
		if page > 1 {
			q.Set("page", fmt.Sprint(page))
		}
		if cmd.Flags().Changed("limit") {
			q.Set("limit", fmt.Sprint(limit))
		}
		if status, _ := cmd.Flags().GetString("status"); status != "" {
			q.Set("status", strings.ToUpper(status))
		}
		if agent, _ := cmd.Flags().GetString("agent"); agent != "" {
			id, err := resolveAgentID(client, agent)
			if err != nil {
				return err
			}
			q.Set("agent_id", id)
		}
		if mission, _ := cmd.Flags().GetString("mission"); mission != "" {
			// The workspace issue lookup accepts both IDs and identifiers.
			// The runs endpoint alone returns an empty page for unknown refs.
			mission = strings.TrimSpace(mission)
			if mission == "" || mission == "." || mission == ".." {
				return fmt.Errorf("--mission requires a mission ID or issue identifier")
			}
			var resolved struct {
				ID string `json:"id" yaml:"id"`
			}
			if err := getJSON(client, "/api/v1/issues/"+url.PathEscape(mission), &resolved); err != nil {
				var apiErr *cli.APIError
				if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
					return fmt.Errorf("mission not found: %q: %w", mission, err)
				}
				return fmt.Errorf("resolve --mission %q: %w", mission, err)
			}
			if resolved.ID == "" {
				return cli.NotFoundf("mission not found: %s", mission)
			}
			q.Set("mission_id", mission)
		}
		for _, name := range []string{"trigger", "tag"} {
			if value, _ := cmd.Flags().GetString(name); value != "" {
				q.Set(name, value)
			}
		}
		path := "/api/v1/runs"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var result struct {
			Data       []cli.RunDetail `json:"data" yaml:"data"`
			Pagination *historyPage    `json:"pagination" yaml:"pagination"`
		}
		if err := readListJSON(resp, &result, "data"); err != nil {
			return err
		}
		result.Pagination.hint(page)
		runs := result.Data

		f := newFormatter()
		// Seven columns is what fits: they answer "which run, whose, how did
		// it end, and which engine ran it". Model and the session-provenance
		// fields are per-run detail — `crewship run get <id>` shows them
		// without squeezing the listing. KIND was added for #2284: before
		// that fix, every row here was necessarily an ad-hoc agent run, so
		// the column would have said nothing; now a routine run can appear
		// too and the column is how a script (or a human) tells them apart
		// without guessing from TRIGGER, which routine runs don't populate.
		headers := []string{"ID", "AGENT", "STATUS", "KIND", "TRIGGER", "CREATED", "FINISHED"}
		var rows [][]string
		for _, r := range runs {
			finished := "-"
			if r.FinishedAt != nil {
				finished = *r.FinishedAt
			}
			// Truncate for the TABLE only — ShortID is what enforces that.
			// `--format quiet` renders the first cell of each row and exists
			// so a script can pipe ids into the next command; a 16-character
			// prefix is not an id, and feeding one back into `run get` answers
			// 404. This used to be an inline `f.Format != "quiet"` check here,
			// i.e. a rule every other list command had to rediscover — and
			// none of them had.
			id := r.ID
			if len(id) > 16 {
				id = f.ShortID(r.ID, id[:16])
			}
			rows = append(rows, []string{id, derefStr(r.AgentSlug, ""), r.Status, r.Kind, r.TriggerType, r.CreatedAt, finished})
		}
		if err := f.Auto(runs, headers, rows); err != nil {
			return err
		}
		// A skipped MCP server is the one piece of provenance that is a
		// finding rather than a label, and it is invisible in every column:
		// the run exited 0 and looks clean. Flag it under the table so a
		// listing cannot hide it. Machine formats already carry the field
		// verbatim and quiet is id-only for scripts, so the switch mirrors
		// Formatter.Auto's own.
		switch f.Format {
		case "json", "yaml", "ndjson", "quiet":
		default:
			printMCPSkipNotice(runs)
		}
		return nil
	},
}

// printMCPSkipNotice names the listed runs that started with an MCP server
// missing, and which servers those were. Prints nothing when every run got
// what it was configured with — a notice that appears unconditionally is one
// operators learn to skip.
func printMCPSkipNotice(runs []cli.RunDetail) {
	var affected []cli.RunDetail
	for _, r := range runs {
		if len(r.MCPServerErrors) > 0 {
			affected = append(affected, r)
		}
	}
	if len(affected) == 0 {
		return
	}
	noun := "run"
	if len(affected) > 1 {
		noun = "runs"
	}
	fmt.Printf("\n%s⚠ %d %s started with MCP servers skipped — the agent ran without them and still exited normally%s\n",
		cli.Yellow, len(affected), noun, cli.Reset)
	for _, r := range affected {
		names := make([]string, 0, len(r.MCPServerErrors)+1)
		for _, e := range r.MCPServerErrors {
			names = append(names, mcpSkipLabel(e))
		}
		// Same reason as in `run get`: this line is what an operator scans, and
		// naming three of five servers without saying so reads as five of five.
		if note := mcpSkipShortfall(len(r.MCPServerErrors), r.MCPServerErrorCount, r.MCPServerErrorsTruncated); note != "" {
			names = append(names, note)
		}
		fmt.Printf("  %s  %sskipped: %s%s\n", r.ID, cli.Dim, strings.Join(names, ", "), cli.Reset)
	}
	fmt.Printf("  %screwship run get <id> — shows why each one was skipped%s\n", cli.Dim, cli.Reset)
}

// mcpSkipLabel identifies one skipped server for a human: the name, qualified
// by the failure category when there is one.
//
// The fallback to the category alone is what makes the producer's
// "unrecognized_shape" sentinel usable. That entry is stored deliberately
// nameless — the CLI reported a skip in a shape the producer could not read,
// and it will not invent a server name — and both renderers here formatted
// these entries by NAME, so the alarm arrived empty: a banner counting runs
// with servers skipped, followed by nothing, and a bare "MCP skipped:" row.
// The alarm survived and the ability to act on it did not. The same fallback
// covers any real entry the CLI sends without a name.
func mcpSkipLabel(e cli.MCPServerError) string {
	switch {
	case e.Name == "" && e.Type == "":
		// Nothing to identify it by at all (a pre-projection run, or another
		// producer). The row still prints: that a server was skipped is the
		// alarm, and dropping it would be the one outcome worse than a vague
		// one.
		return "(unnamed)"
	case e.Name == "":
		return e.Type
	case e.Type == "":
		return e.Name
	default:
		return e.Name + " (" + e.Type + ")"
	}
}

var runGetCmd = &cobra.Command{
	Use:   "get <run-id>",
	Short: "Show one run in full, including how it was served",
	Long: `Print everything recorded about a single run.

Beyond status and timing this is where the session provenance lives: the CLI
version that served the run, which credential path resolved, the permission
mode in force, the CLI's own session id — and any MCP server that was skipped
at startup, which a run reports while still exiting 0.

Fields the run never recorded (older runs, non-Claude adapters) are omitted
rather than shown blank.

With --format json, recorded mission, crew and pipeline identifiers and pipeline status are included.

Examples:
  crewship run get msg_abc
  crewship run get msg_abc -f json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		run, err := client.GetRun(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		f := newFormatter()
		// Detail, not Table: this is one entity with a dozen optional fields,
		// several of them long (a session id, an MCP error message). A
		// key/value dump can skip the rows that have no answer; a table row
		// would have to render a placeholder for each.
		return f.AutoDetail(run, runDetailPairs(run))
	},
}

// runDetailPairs builds the key/value rows for `run get`. Optional fields are
// appended only when the server sent them: an empty "CLI version:" row would
// claim the run was asked and answered nothing, which is a different fact from
// a run that predates the field.
func runDetailPairs(r *cli.RunDetail) [][]string {
	pairs := [][]string{
		{"ID", r.ID},
		{"Status", r.Status},
	}
	// Kind (agent vs pipeline, #2284) is a plain string, not a pointer like
	// the optional fields below — but a server that predates the field
	// leaves it "" on decode, so still guard rather than print a blank row.
	if r.Kind != "" {
		pairs = append(pairs, []string{"Kind", r.Kind})
	}
	add := func(label string, v *string) {
		if v != nil && *v != "" {
			pairs = append(pairs, []string{label, *v})
		}
	}
	add("Agent", r.AgentSlug)
	add("Crew", r.CrewName)
	if r.TriggerType != "" {
		pairs = append(pairs, []string{"Trigger", r.TriggerType})
	}
	add("Triggered by", r.TriggeredBy)
	add("Chat", r.ChatID)
	add("Started", r.StartedAt)
	add("Finished", r.FinishedAt)
	if r.ExitCode != nil {
		pairs = append(pairs, []string{"Exit code", fmt.Sprintf("%d", *r.ExitCode)})
	}
	add("Error", r.ErrorMessage)
	add("Model", r.Model)
	add("CLI version", r.CLIVersion)
	add("Auth source", r.APIKeySource)
	add("Permission mode", r.PermissionMode)
	add("Session", r.SessionID)
	// One row per skipped server, each carrying its own reason — collapsing
	// them into a count would hide which capability was lost, and that is the
	// only actionable part.
	for _, e := range r.MCPServerErrors {
		detail := mcpSkipLabel(e)
		if e.Message != "" {
			detail += ": " + e.Message
		}
		pairs = append(pairs, []string{"MCP skipped", detail})
	}
	// The rows above are what the record could name, which is not always what
	// the CLI reported: entries whose fields the producer could not read are
	// dropped, and the list is capped. Saying so is the difference between a
	// partial list and a partial list that reads as complete.
	if note := mcpSkipShortfall(len(r.MCPServerErrors), r.MCPServerErrorCount, r.MCPServerErrorsTruncated); note != "" {
		pairs = append(pairs, []string{"MCP skipped", note})
	}
	// Tools the CLI refused to let the agent use. Without this row the run
	// reads as one that chose not to act, and the operator goes looking for a
	// prompt problem instead of a permission rule.
	if len(r.PermissionDenials) > 0 {
		names := make([]string, 0, len(r.PermissionDenials))
		for _, d := range r.PermissionDenials {
			names = append(names, deniedToolLabel(d))
		}
		pairs = append(pairs, []string{"Tools denied", strings.Join(names, ", ")})
		if r.PermissionDenialsTruncated {
			pairs = append(pairs, []string{"Tools denied",
				"… more tools were denied than this record kept (list capped)"})
		}
	}
	return pairs
}

// deniedToolLabel names one denied tool and, when the agent was refused more
// than once, how often. One refusal is an agent that tried something and moved
// on; forty is an agent hammering a wall it cannot see, and the two want
// different fixes. A "×1" on every other row would bury that difference in
// noise, so the count shows only when it carries the signal.
func deniedToolLabel(d cli.DeniedTool) string {
	if d.Count > 1 {
		return fmt.Sprintf("%s ×%d", d.ToolName, d.Count)
	}
	return d.ToolName
}

// mcpSkipShortfall describes what a skip list does NOT show: servers the record
// could not identify, or ones a cap cut. Empty when the list is everything the
// CLI reported — a caveat printed unconditionally is one operators learn to
// skip, and then the real one is invisible too.
//
// total is 0 on runs recorded before the count existed, which is why the
// shortfall is computed rather than assumed: reporting "-1 more" on every old
// run would be exactly that kind of noise.
func mcpSkipShortfall(shown, total int, truncated bool) string {
	switch {
	case total > shown && truncated:
		return fmt.Sprintf("… and %d more this record did not keep (list capped)", total-shown)
	case total > shown:
		// The CLI reported them; the producer could not read their fields, so
		// naming them is not possible — saying how many is.
		return fmt.Sprintf("… and %d more the CLI reported in a shape this record could not identify", total-shown)
	case truncated:
		return "… more servers were skipped than this record kept (list capped)"
	}
	return ""
}

// runInsightsResp mirrors the /api/v1/runs/insights response.
type runInsightsResp struct {
	Window string `json:"window" yaml:"window"`
	Totals struct {
		Total     int `json:"total" yaml:"total"`
		Succeeded int `json:"succeeded" yaml:"succeeded"`
		Failed    int `json:"failed" yaml:"failed"`
		Running   int `json:"running" yaml:"running"`
	} `json:"totals" yaml:"totals"`
	Duration struct {
		P50Ms int64 `json:"p50_ms" yaml:"p50_ms"`
		P95Ms int64 `json:"p95_ms" yaml:"p95_ms"`
	} `json:"duration" yaml:"duration"`
	ByTrigger []insightCat   `json:"by_trigger" yaml:"by_trigger"`
	ByModel   []insightCat   `json:"by_model" yaml:"by_model"`
	ByCrew    []insightCrew  `json:"by_crew" yaml:"by_crew"`
	TopAgents []insightAgent `json:"top_agents" yaml:"top_agents"`
	Truncated bool           `json:"truncated" yaml:"truncated"`
}

type insightCat struct {
	Key    string `json:"key" yaml:"key"`
	Total  int    `json:"total" yaml:"total"`
	Failed int    `json:"failed" yaml:"failed"`
}
type insightCrew struct {
	Name   string `json:"name" yaml:"name"`
	Total  int    `json:"total" yaml:"total"`
	Failed int    `json:"failed" yaml:"failed"`
}
type insightAgent struct {
	Name     string `json:"name" yaml:"name"`
	CrewName string `json:"crew_name" yaml:"crew_name"`
	Total    int    `json:"total" yaml:"total"`
	Failed   int    `json:"failed" yaml:"failed"`
}

var runInsightsCmd = &cobra.Command{
	Use:   "insights",
	Short: "Fleet operations overview — outcome, duration, and breakdowns across agent runs",
	Long: `Aggregate the workspace's ad-hoc agent runs (chat, CLI, webhook, cron — not
routine runs; see 'crewship routine') over a window into an operations
snapshot: success/fail split, duration percentiles, and breakdowns by trigger,
crew and model.

--agent and --crew narrow the aggregate BEFORE it is computed, so the totals
and every breakdown describe that scope alone. Both take a slug or an id.

Examples:
  crewship run insights
  crewship run insights --window 7d
  crewship run insights --crew backend
  crewship run insights --agent viktor --window 30d -f json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		window, _ := cmd.Flags().GetString("window")
		switch window {
		case "24h", "7d", "30d":
		default:
			return fmt.Errorf("bad --window %q: must be one of 24h, 7d, 30d", window)
		}

		client := newAPIClient()
		params := url.Values{}
		params.Set("window", window)
		// The server scopes on ids (journal.RunInsightsScoped matches
		// agent_id / crew_id on run.started), so a slug is resolved here —
		// and an unknown one is refused up front rather than sent through to
		// come back as an empty snapshot that reads as "no runs".
		if v, _ := cmd.Flags().GetString("agent"); v != "" {
			agentID, err := resolveAgentID(client, v)
			if err != nil {
				return err
			}
			params.Set("agent_id", agentID)
		}
		if v, _ := cmd.Flags().GetString("crew"); v != "" {
			crewID, err := resolveCrewID(client, v)
			if err != nil {
				return err
			}
			params.Set("crew_id", crewID)
		}
		resp, err := client.Get("/api/v1/runs/insights?" + params.Encode())
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body runInsightsResp
		if err := cli.ReadJSON(resp, &body); err != nil {
			return err
		}

		f := newFormatter()
		return f.AutoHuman(body, func() {
			// renderRunInsights only ever returns nil (it prints); the
			// AutoHuman human closure can't propagate an error anyway.
			_ = renderRunInsights(body)
		})
	},
}

// renderRunInsights prints the human-readable ops snapshot.
func renderRunInsights(b runInsightsResp) error {
	windowLabel := map[string]string{"24h": "last 24h", "7d": "last 7 days", "30d": "last 30 days"}[b.Window]
	fmt.Printf("%sFleet operations · %s%s\n", cli.Bold, windowLabel, cli.Reset)
	rate := "—"
	if b.Totals.Succeeded+b.Totals.Failed > 0 {
		rate = fmt.Sprintf("%d%%", int(float64(b.Totals.Succeeded)*100/float64(b.Totals.Succeeded+b.Totals.Failed)))
	}
	fmt.Printf("  %d runs   %d ok   %d failed   %d running   ·   success %s   ·   p50 %s  p95 %s\n\n",
		b.Totals.Total, b.Totals.Succeeded, b.Totals.Failed, b.Totals.Running, rate,
		fmtMillis(b.Duration.P50Ms), fmtMillis(b.Duration.P95Ms))

	printCatSection("By trigger", b.ByTrigger)
	printCrewSection("Top crews", b.ByCrew)
	printCatSection("By model", b.ByModel)
	printAgentSection("Top agents", b.TopAgents)

	if b.Truncated {
		fmt.Printf("%s(window exceeded the aggregation cap — figures cover the most recent runs only)%s\n", cli.Dim, cli.Reset)
	}
	if b.Totals.Total == 0 {
		fmt.Printf("%sNo runs in this window.%s\n", cli.Dim, cli.Reset)
	}
	return nil
}

func printCatSection(title string, cats []insightCat) {
	if len(cats) == 0 {
		return
	}
	fmt.Printf("%s%s%s\n", cli.Dim, title, cli.Reset)
	for _, c := range cats {
		fmt.Printf("  %-18s %5d   %sfail %d%s\n", c.Key, c.Total, cli.Dim, c.Failed, cli.Reset)
	}
	fmt.Println()
}

func printCrewSection(title string, crews []insightCrew) {
	if len(crews) == 0 {
		return
	}
	fmt.Printf("%s%s%s\n", cli.Dim, title, cli.Reset)
	for _, c := range crews {
		fmt.Printf("  %-18s %5d   %sfail %d%s\n", c.Name, c.Total, cli.Dim, c.Failed, cli.Reset)
	}
	fmt.Println()
}

func printAgentSection(title string, agents []insightAgent) {
	if len(agents) == 0 {
		return
	}
	fmt.Printf("%s%s%s\n", cli.Dim, title, cli.Reset)
	for _, a := range agents {
		crew := a.CrewName
		if crew == "" {
			crew = "—"
		}
		fmt.Printf("  %-18s %5d   %s%s · fail %d%s\n", a.Name, a.Total, cli.Dim, crew, a.Failed, cli.Reset)
	}
	fmt.Println()
}

// fmtMillis renders a millisecond count as a compact duration ("18.4s",
// "1m12s"), or "—" when zero (no finished runs to measure).
func fmtMillis(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	return (time.Duration(ms) * time.Millisecond).String()
}

func init() {
	runCmd.Flags().StringP("prompt", "p", "", "Prompt text, @file, or @- for stdin")
	runCmd.Flags().Bool("interactive", false, "Interactive chat mode")
	runCmd.Flags().String("chat", "", "Continue existing chat (chat ID)")
	runCmd.Flags().Bool("no-stream", false, "Wait for completion, show only result")
	runCmd.Flags().Bool("wait", false, "Wait for completion, show only result (alias for --no-stream, matches 'crewship pipeline run --wait')")
	runCmd.Flags().BoolP("quiet", "q", false, "Only output text, no meta info")
	runCmd.Flags().Int("timeout", 0, "Timeout in seconds (0 = no timeout)")
	runCmd.Flags().Bool("queue-if-busy", false, "If the agent is busy, queue the message and wait for its answer instead of failing with agent_busy")
	runCmd.Flags().String("client-message-id", "", "Your own id for this message (with --chat). Sending again with the same id never runs it twice: the server answers the original")
	runCmd.Flags().Int("max-turns", 0, "Cap the agent loop at N turns for this run (0 = no explicit chat limit)")
	runCmd.Flags().Bool("with-git-diff", false, "Append `git diff` as context")
	runCmd.Flags().Bool("with-git-staged", false, "Append `git diff --staged` as context")
	runCmd.Flags().Bool("with-git-log", false, "Append last 20 commits as context")
	runCmd.Flags().Bool("with-git-status", false, "Append `git status -s` as context")
	runCmd.Flags().StringSlice("with-file", nil, "Append file content(s) as context (repeatable)")
	runCmd.Flags().StringSlice("with-cmd", nil, "Append shell command output as context (repeatable)")
	runCmd.Flags().Bool("stdin", false, "Append piped stdin as context after the prompt (stdin is only read implicitly when no prompt is given)")
	runCmd.Flags().Bool("paste", false, "Append the system clipboard as context (pbpaste/wl-paste/xclip/xsel)")
	runCmd.Flags().Bool("dry-run", false, "Print the assembled prompt (with all context) and exit without running")
	runCmd.Flags().String("document-target", "", "Closed JSON file with original submission_id, page_id, schema, rev and generation for one existing Document update")
	runCmd.Flags().String("artifact-target", "", "Closed JSON file {submission_id,page_id,comment_id,base_version,kind?} (or {submission_id} to create) that starts one artifact task in its source --chat")
	runCmd.Flags().StringArray("project-file-version", nil, "Select an immutable project file version for a restricted native run; repeat up to 16 times")
	runCmd.Flags().Bool("estimate", false, "Print token count + cost estimate for the prompt and exit (no run)")
	runCmd.Flags().Bool("markdown", false, "Render markdown ANSI styling (overrides config)")
	runCmd.Flags().Bool("no-markdown", false, "Disable markdown ANSI styling (overrides config)")
	runCmd.Flags().String("save", "", "Also write the agent's text response (no ANSI) to this path")
	runCmd.Flags().Bool("plan", false, "Ask for a step-by-step plan (prompt-guided; tools remain available)")
	runCmd.Flags().String("effort", "", "Reasoning effort: minimal|low|medium|high|xhigh")
	runCmd.Flags().Bool("show-thinking", false, "Surface reasoning blocks on stdout (not truncated)")
	addRunExtrasFlags(runCmd, true, true)
	addRunArtifactFlag(runCmd)

	runInsightsCmd.Flags().String("window", "24h", "Aggregation window: 24h, 7d, or 30d")
	runInsightsCmd.Flags().String("agent", "", "Only this agent's runs (slug or ID)")
	runInsightsCmd.Flags().String("crew", "", "Only this crew's runs (slug or ID)")
	runListCmd.Flags().String("view", "", "Use running_agents without filters or --page")
	runListCmd.Flags().Int("page", 1, "Page of run history to show (1-based)")
	runListCmd.Flags().Int("limit", 50, "Runs per page (1-100)")
	runListCmd.Flags().String("status", "", "Filter by RUNNING, COMPLETED, FAILED, CANCELLED or TIMEOUT")
	runListCmd.Flags().String("agent", "", "Filter by agent slug or ID")
	runListCmd.Flags().String("mission", "", "Filter by mission ID or issue identifier (e.g. ENG-4)")
	runListCmd.Flags().String("trigger", "", "Match the exact trigger type")
	runListCmd.Flags().String("tag", "", "Match one exact run metadata tag")
	runCmd.AddCommand(runListCmd)
	runCmd.AddCommand(runGetCmd)
	runCmd.AddCommand(runInsightsCmd)
}
