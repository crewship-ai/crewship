package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/spf13/cobra"
)

// datasetStepResult describes one scenario in the operator's seed report.
// ID identifies the resource in the workspace. Detail must be safe to log.
type datasetStepResult struct {
	Step   string
	Status string
	ID     string
	Detail string
}

func checkDatasetFlags(cmd *cobra.Command, server *url.URL) error {
	name, _ := cmd.Flags().GetString("dataset")
	if name == "" && !cmd.Flags().Changed("dataset") {
		if attested, _ := cmd.Flags().GetBool("operator-attests-demo-scenarios"); attested {
			return fmt.Errorf("--operator-attests-demo-scenarios requires --dataset full")
		}
		return nil
	}
	if name != "full" {
		return fmt.Errorf("--dataset accepts full")
	}
	for _, label := range strings.FieldsFunc(strings.ToLower(server.Hostname()+"."+flagProfile+"."+os.Getenv("CREWSHIP_PROFILE")), func(r rune) bool { return r == '.' || r == '-' || r == '_' }) {
		if label == "prod" || label == "production" {
			return fmt.Errorf("full refuses production targets")
		}
	}
	if strings.TrimSpace(flagWorkspace) == "" {
		return fmt.Errorf("--dataset full requires an explicit --workspace ID")
	}
	for _, flag := range []string{"nuke", "offline-demo", "ui-tour", "skip-issues", "skip-showcase", "smoke-test", "test-backup", "verbose"} {
		if enabled, _ := cmd.Flags().GetBool(flag); enabled {
			return fmt.Errorf("--dataset full cannot be combined with --%s", flag)
		}
	}
	host := server.Hostname()
	local := host == "localhost" || net.ParseIP(host).IsLoopback()
	if strings.Trim(server.EscapedPath(), "/") != "" || (!local && (server.Scheme != "https" || !sameSeedServer(os.Getenv("SEED_DEV_SERVER"), server.String()))) {
		return fmt.Errorf("full requires a loopback origin or an HTTPS development origin explicitly configured in SEED_DEV_SERVER")
	}
	return nil
}

func runSeedDatasetFull(cmd *cobra.Command) (runErr error) {
	if err := requireAuth(); err != nil {
		return err
	}
	ctx := cmd.Context()
	client := newAPIClient().WithContext(ctx)
	ws, err := client.ResolveWorkspaceIDStrict(ctx)
	if err != nil || ws != flagWorkspace {
		return fmt.Errorf("full requires the stable workspace ID")
	}
	if err := checkDatasetEnvironment(client); err != nil {
		return err
	}
	if err := requireSeedRBACOwner(client); err != nil {
		return err
	}
	owner := resolveCurrentUserID(client)
	if _, err := safePathSegment(owner); err != nil || owner == "" {
		return fmt.Errorf("could not identify the authenticated workspace owner")
	}
	var server struct {
		Current string `json:"current" yaml:"current"`
	}
	if err := verifyBusinessGet(client, "/api/v1/system/version", &server); err != nil || server.Current == "" {
		return fmt.Errorf("could not verify server version")
	}
	if version != "dev" && version != server.Current {
		return fmt.Errorf("full requires matching CLI and server versions")
	}
	if err := requireCreateOnlyProvision(client); err != nil {
		return err
	}
	disk, err := datasetCheckDisk(client)
	printDatasetRows(cmd.OutOrStdout(), []datasetStepResult{disk})
	if err != nil {
		return err
	}
	base, _ := cmd.Flags().GetString("state-dir")
	state, err := teamSeedPrivateState(base, client.BaseURL, ws)
	if err != nil {
		return err
	}
	dir := filepath.Dir(state)
	lock := memory.NewFileLock(filepath.Join(dir, "full.lock"))
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Unlock()
	actor, actorID, err := datasetOwnerSession(ctx, client, dir)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, closeDatasetSession(actor)) }()
	ownerEmail := os.Getenv("SEED_DEMO_EMAIL")
	if ownerEmail == "" {
		ownerEmail = "demo@crewship.ai"
	}
	nameRow, nameErr := datasetOwnerName(client, actor, ownerEmail)
	printDatasetRows(cmd.OutOrStdout(), []datasetStepResult{nameRow})
	var sources datasetInboxSources
	sources.ScenariosEnabled, _ = cmd.Flags().GetBool("operator-attests-demo-scenarios")
	steps := []datasetPhase{
		{"users", func() (bool, error) {
			members, err := teamSeedMembers(client, ws)
			if err != nil {
				return false, err
			}
			var missing []demoUser
			for _, u := range append(append([]demoUser{}, demoUsers...), demoCapabilityUsers()...) {
				member := teamSeedFindMember(members, u.Email)
				if member == nil {
					missing = append(missing, u)
					continue
				}
				if member.Role != u.Role {
					return false, fmt.Errorf("existing fixture role differs; grants preserved")
				}
				if u.Capabilities != nil {
					if err := configureSeedCapabilities(client, ws, member.UserID, u.Capabilities, false); err != nil {
						return false, err
					}
				}
			}
			if len(missing) == 0 {
				return false, nil
			}
			return true, seedUserRoster(ctx, client, missing)
		}},
		{"base-with-memory", func() (bool, error) {
			crews, _, err := verifyListCrews(client)
			if err != nil {
				return false, err
			}
			// A prior default seed may have installed the base before full was
			// introduced. Preserve those operator-editable objects on adoption.
			if len(crews) == 0 {
				return true, runSeedBase(cmd, client, owner, true)
			}
			owned := map[string]string{}
			for _, c := range seeddata.ActiveCrews() {
				if crews[c.Slug] == "" {
					return false, fmt.Errorf("demo base missing crew %s", c.Slug)
				}
				owned[c.Slug] = crews[c.Slug]
			}
			agents, err := tourListBySlug(client, "/api/v1/agents?limit=500")
			if err != nil {
				return false, err
			}
			for _, a := range seeddata.ActiveAgents() {
				if agents[a.Slug] == "" {
					return false, fmt.Errorf("demo base missing agent %s", a.Slug)
				}
			}
			for _, page := range seeddata.Pages {
				ok, err := tourExists(client, "/api/v1/pages/"+url.PathEscape(page.Slug))
				if err != nil {
					return false, err
				}
				if !ok {
					return false, fmt.Errorf("demo base missing page %s", page.Slug)
				}
			}
			for _, routine := range seeddata.Routines {
				ok, err := tourExists(client, "/api/v1/workspaces/"+url.PathEscape(ws)+"/pipelines/"+url.PathEscape(routine.Slug))
				if err != nil {
					return false, err
				}
				if !ok {
					return false, fmt.Errorf("demo base missing routine %s", routine.Slug)
				}
			}
			var written int
			err = seedAgentMemoryCount(ctx, client, owned, true, time.Now(), &written)
			return written > 0, err
		}},
		{"model-access", func() (bool, error) { return seedDatasetModel(client, owner) }},
	}
	if err := runDatasetPhases(cmd.OutOrStdout(), steps); err != nil {
		return err
	}
	crews, _, err := verifyListCrews(client)
	if err != nil {
		return err
	}
	stateDirs, err := datasetPrivateStateDirs(client.BaseURL, ws, dir)
	if err != nil {
		return fmt.Errorf("local seed state: %w", err)
	}
	for _, stateDir := range stateDirs {
		generation, err := datasetCheckGeneration(stateDir, crews[seeddata.BoardCrew], time.Now())
		printDatasetRows(cmd.OutOrStdout(), []datasetStepResult{generation})
		if err != nil {
			return fmt.Errorf("local seed state: %w", err)
		}
	}
	// The team conversation and the tour are independent of the rest of the
	// dataset: a failure is reported and joined into the result, and the
	// remaining steps still run.
	teamErr := runDatasetPhases(cmd.OutOrStdout(), []datasetPhase{{"team-chat", func() (bool, error) {
		r, err := seedTeamChatRoster(ctx, client, base, actorID)
		if err == nil {
			sources.ConversationID = r.ChannelID
			sources.RecipientID = actorID
			if len(r.People) > 0 {
				sources.MentionAuthorID = r.People[0].UserID
			}
		}
		return r.channelCreated, err
	}}})
	tourErr := runDatasetPhases(cmd.OutOrStdout(), []datasetPhase{{"ui-tour", func() (bool, error) {
		stats, err := seedUITour(ctx, client)
		return stats != (uiTourStats{}), err
	}}})
	craftRows, craftErr := seedDatasetCraftApps(ctx, client, 5*time.Minute, os.Getenv("SEED_CRAFT_PACKAGES_DIR"))
	printDatasetRows(cmd.OutOrStdout(), craftRows)
	vaultRows, vaultErr := seedDatasetVault(actor, actorID, dir)
	printDatasetRows(cmd.OutOrStdout(), vaultRows)
	showcaseErr := runDatasetPhases(cmd.OutOrStdout(), []datasetPhase{{"showcase", func() (bool, error) {
		stats, err := seedShowcase(ctx, client, cmd.ErrOrStderr())
		if stats.ClosedWord+stats.ClosedGrid > 0 {
			for _, item := range seeddata.ShowcaseCrafts {
				if item.Application == "gridcraft" && stats.ClosedGrid > 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "PREREQ showcase/%s native Sheet closed by administrator\n", item.Slug)
				} else if item.Application == "wordcraft" && stats.ClosedWord > 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "PREREQ showcase/%s native Word closed by administrator\n", item.Slug)
				}
			}
		}
		if stats.DocsDisabled > 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "PREREQ showcase/%s documents service not configured on this installation\n", seeddata.MirrorQakfDoc.Slug)
		}
		return datasetShowcaseOutcome(stats, err)
	}}})
	// The human-chat and memory scenarios also run on installations where
	// a separate document editor is unavailable.
	rows, boardErr := seedDatasetBoard(ctx, actor, cmd.OutOrStdout())
	liveErr := seedDatasetLiveChats(ctx, actor, dir, actorID, cmd.OutOrStdout(), &sources)
	ops, opsErr := seedDatasetOps(ctx, actor, cmd.OutOrStdout())
	printDatasetRows(cmd.OutOrStdout(), ops)
	producers, producerInboxErr := seedDatasetInboxProducers(ctx, actor, cmd.OutOrStdout())
	printDatasetRows(cmd.OutOrStdout(), producers)
	sources.KeeperDenied = datasetKeeperDenied(producers)
	// The demo owner administers the development instance on every full
	// run, whether or not the server enables the demo scenarios.
	demoAdminRow, demoAdminErr := datasetEnsureDemoInstanceAdmin(client, actorID)
	sources.InstanceAdminMissing = demoAdminRow.Status == "PREREQ"
	printDatasetRows(cmd.OutOrStdout(), []datasetStepResult{demoAdminRow})
	// The backup incident scenario encrypts to a key its caller registered.
	var recoveryErr error
	if sources.ScenariosEnabled {
		var recoveryRow datasetStepResult
		recoveryRow, recoveryErr = datasetEnsureRecoveryRecipient(client, client.GetWorkspaceID())
		printDatasetRows(cmd.OutOrStdout(), []datasetStepResult{recoveryRow})
	}
	inbox, inboxErr := seedDatasetInboxScenarios(ctx, actor, client, io.Discard, sources)
	if sources.ScenariosEnabled && errors.Is(boardErr, errBoardScenarioUnavailable) && datasetScenarioRouteUnavailable(inbox) {
		for i := range rows {
			if rows[i].Step == "board.inbox-review" && rows[i].Status == "MISSING" {
				rows[i].Status, rows[i].Detail = "PREREQ", datasetScenarioPrerequisite
				boardErr = nil
			}
		}
	}
	printDatasetRows(cmd.OutOrStdout(), rows)
	printDatasetRows(cmd.OutOrStdout(), inbox)
	mailbox, mailboxErr := seedDatasetMailbox(ctx, actor)
	printDatasetRows(cmd.OutOrStdout(), mailbox)
	return finishDatasetPageProducers(pageProducerRoutineSlugs(seeddata.Pages), func(slug string) error {
		if pack, ok := seeddata.PackForRoutine(slug); ok {
			if ready, _ := packRunnable(pack); !ready {
				fmt.Fprintf(cmd.OutOrStdout(), "SKIP producer/%s missing optional integration\n", slug)
				return nil
			}
		}
		result, err := seedDatasetProducer(client, ws, slug)
		fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s\n", result.Status, result.Step, result.ID)
		return err
	}, nameErr, teamErr, tourErr, craftErr, vaultErr, showcaseErr, boardErr, liveErr, opsErr, producerInboxErr, demoAdminErr, recoveryErr, inboxErr, mailboxErr)
}

func finishDatasetPageProducers(slugs []string, run func(string) error, failures ...error) error {
	for _, slug := range slugs {
		failures = append(failures, run(slug))
	}
	return errors.Join(failures...)
}

type datasetPhase struct {
	name string
	run  func() (bool, error)
}

func runDatasetPhases(out io.Writer, phases []datasetPhase) error {
	var failure error
	for _, phase := range phases {
		status := "SKIP"
		if failure == nil {
			created, err := phase.run()
			switch {
			case err != nil:
				status = "FAILED"
				failure = fmt.Errorf("%s: %w", phase.name, err)
			case created:
				status = "CREATED"
			default:
				status = "EXISTING"
			}
		}
		fmt.Fprintf(out, "%s %s\n", status, phase.name)
	}
	return failure
}

func checkDatasetEnvironment(client *cli.Client) error {
	var posture struct {
		Environment string `json:"environment" yaml:"environment"`
	}
	if err := verifyBusinessGet(client, "/api/v1/admin/security-posture", &posture); err != nil ||
		(posture.Environment != "dev" && posture.Environment != "development") {
		return fmt.Errorf("full requires a server reporting a development environment")
	}
	return nil
}

// A deferred start does not reserve the caller's idempotency key. Use the
// normal immediate start, which serializes claims on the server. Look through
// durable run history first because the live reservation has a finite TTL.
func seedDatasetProducer(client *cli.Client, ws, slug string) (datasetStepResult, error) {
	result := datasetStepResult{Step: "producer/" + slug, Status: "FAILED"}
	path := "/api/v1/workspaces/" + url.PathEscape(ws) + "/pipelines/" + url.PathEscape(slug)
	key := "seed-full-v1-" + slug
	before := ""
	for {
		var runs []runRecordRow
		if err := verifyBusinessGet(client, path+"/run-records?limit=100&before="+url.QueryEscape(before), &runs); err != nil {
			return result, err
		}
		for _, run := range runs {
			if run.IdempotencyKey == key || (run.IdempotencyKey == "" && strings.EqualFold(run.Status, "completed")) {
				result.ID = run.ID
				if !strings.EqualFold(run.Status, "completed") {
					return result, fmt.Errorf("dataset producer %s has an unfinished or unsuccessful run; inspect its run record", slug)
				}
				result.Status = "EXISTING"
				return result, nil
			}
		}
		if len(runs) < 100 {
			break
		}
		next := runs[len(runs)-1].ID
		if next == "" || next == before {
			return result, fmt.Errorf("invalid run history cursor")
		}
		before = next
	}
	resp, err := client.WithHeader("Idempotency-Key", key).WithTimeout(10*time.Minute).Post(path+"/run", map[string]bool{"queue_if_busy": false})
	if err != nil {
		return result, fmt.Errorf("dataset producer %s submission uncertain; reconcile its run history", slug)
	}
	if err := cli.CheckError(resp); err != nil {
		return result, fmt.Errorf("dataset producer %s refused start (HTTP %d)", slug, resp.StatusCode)
	}
	var receipt struct {
		RunID  string `json:"run_id" yaml:"run_id"`
		Status string `json:"status" yaml:"status"`
	}
	if err := cli.ReadJSON(resp, &receipt); err != nil || receipt.RunID == "" {
		return result, fmt.Errorf("dataset producer %s returned no run receipt", slug)
	}
	result.ID = receipt.RunID
	switch strings.ToUpper(receipt.Status) {
	case "COMPLETED":
		result.Status = "CREATED"
	case "DEDUPED":
		return result, fmt.Errorf("dataset producer %s already submitted; reconcile its run history", slug)
	default:
		return result, fmt.Errorf("dataset producer %s did not complete", slug)
	}
	return result, nil
}

func datasetShowcaseOutcome(stats showcaseStats, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	unavailable := stats.Unavailable - stats.ClosedWord - stats.ClosedGrid - stats.UnavailableFiles - stats.DocsDisabled
	if stats.Incomplete != 0 || unavailable != 0 {
		return false, fmt.Errorf("required showcase objects: %d incomplete, %d unavailable", stats.Incomplete, unavailable)
	}
	return stats.Created+stats.Completed > 0, nil
}

func printDatasetRows(out io.Writer, rows []datasetStepResult) {
	for _, row := range rows {
		fmt.Fprint(out, row.Status, " ", row.Step)
		if row.ID != "" {
			fmt.Fprint(out, " ", row.ID)
		}
		if row.Detail != "" {
			fmt.Fprint(out, " ", row.Detail)
		}
		fmt.Fprintln(out)
	}
}
