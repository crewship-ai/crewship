package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/askforms"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/google/uuid"
)

type datasetChatTurn struct {
	agent, scenario, turn, prompt, expected string
	actor, legacyPrompt, legacyExpected     string
	metadata                                map[string]any
}

// A previously submitted turn keeps its original prompt and reservation.
func (turn datasetChatTurn) matchesPrompt(text string) bool {
	return text == turn.prompt || (turn.legacyPrompt != "" && text == turn.legacyPrompt)
}

func datasetChatID(workspace, agent, scenario string) string {
	h := sha256.Sum256([]byte("full-chat-v1/" + workspace + "/" + agent + "/" + scenario))
	return "c" + hex.EncodeToString(h[:12])
}

// Match the response following this exact user turn. A later conversation,
// including a person's subsequent edits and replies, belongs to the user.
var sheetQuantity = regexp.MustCompile(`(?i)^(?:Licence Crewship Team: 25 kusů|Crewship Team license: 25 units)\.?$`)
var sheetPrice = regexp.MustCompile(`(?i)^(?:Licence Crewship Team: 2[ \x{a0}\x{202f}]?500 Kč|Crewship Team license: 2[ ,\x{a0}\x{202f}]?500 CZK)\.?$`)

// datasetFinalLine returns the last non-empty line of an agent reply. A reply
// that read a file carries the agent's progress notes before the answer, so
// the requested one-line format is checked on the line that ends the reply.
//
// The seeded agent memory asks agents to sign off reports with "⛵ <name>"
// (cmd_seed_data_memory.go), so a trailing sign-off line is skipped.
func datasetFinalLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for len(lines) > 1 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if last != "" && !strings.HasPrefix(last, "⛵") {
			break
		}
		lines = lines[:len(lines)-1]
	}
	return strings.TrimSpace(lines[len(lines)-1])
}

// datasetNotRunTurn returns the saved prompt ID and exact text when the server saved
// it without running it (the agent was busy) and no answer followed, so the
// seed may resend it.
func datasetNotRunTurn(rows []map[string]any, turn datasetChatTurn) (id, text string) {
	notRun := false
	for _, row := range rows {
		rowID, _ := row["id"].(string)
		switch row["role"] {
		case "user":
			if content, _ := retryContent(row); turn.matchesPrompt(content) && id == "" {
				id, text = rowID, content
			}
		case "assistant":
			if id != "" {
				return "", ""
			}
		default:
			if id != "" && rowID == "notrun-"+id {
				notRun = true
			}
		}
	}
	if notRun {
		return id, text
	}
	return "", ""
}

func datasetTurnState(rows []map[string]any, turn datasetChatTurn) (sent bool, replyID, expected string) {
	expected = turn.expected
	for _, row := range rows {
		switch row["role"] {
		case "user":
			if sent {
				return true, "", expected
			}
			prompt, slug := retryContent(row)
			sent = turn.matchesPrompt(prompt)
			if prompt == turn.legacyPrompt && turn.legacyExpected != "" {
				expected = turn.legacyExpected
			}
			if sent && turn.scenario == "sheet-quote" {
				page := eventMeta(eventMeta(row["metadata"])["page_context"])
				if slug != "cenova-nabidka" || metaStr(page, "snapshot_at") == "" || metaStr(page, "page_id") == "" {
					return true, "", expected
				}
			}
		case "assistant":
			if !sent {
				continue
			}
			content, _ := row["content"].(string)
			matches := strings.Contains(strings.ToLower(content), strings.ToLower(expected))
			if turn.scenario == "sheet-quote" {
				if turn.turn == "quantity" || turn.turn == "file-quantity" || turn.turn == "workbook-quantity" {
					matches = sheetQuantity.MatchString(datasetFinalLine(content))
				} else {
					matches = sheetPrice.MatchString(datasetFinalLine(content))
				}
			}
			if matches {
				if id, _ := row["id"].(string); id != "" {
					return true, id, expected
				}
			}
		}
	}
	return sent, "", expected
}

type datasetSearchHit struct {
	ID        string `json:"id" yaml:"id"`
	SessionID string `json:"session_id" yaml:"session_id"`
	Role      string `json:"role" yaml:"role"`
}

func (hit datasetSearchHit) matches(chat, reply string) bool {
	return reply != "" && hit.SessionID == chat && hit.ID == reply && hit.Role == "assistant"
}

// Reserve the turn before the WebSocket send. A process that loses its
// acknowledgement may observe the transcript but cannot submit it again.
func reserveDatasetTurn(path string) (bool, error) {
	err := reserveDatasetFile(path, nil)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

// Older clients recorded submissions locally before sending. Honor those receipts,
// then let the server serialize new submissions across hosts.
func claimDatasetChatSubmission(client *cli.Client, path, channel, actor, key, notice string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, errors.New("cannot inspect scenario submission")
	}
	claimed, err := claimDatasetTurn(client, channel, actor, key, notice)
	if err != nil || !claimed {
		return false, err
	}
	return reserveDatasetTurn(path)
}

func seedDatasetTurn(ctx context.Context, client *cli.Client, dir, channel string, turn datasetChatTurn) (datasetStepResult, error) {
	id := datasetChatID(client.GetWorkspaceID()+"/"+turn.actor, turn.agent, turn.scenario)
	result := datasetStepResult{Step: "chat/" + turn.scenario + "/" + turn.turn, Status: "FAILED", ID: id}
	// A turn whose agent is busy with another run (an issue execution the
	// board started) is saved without running and sent again once the agent
	// is free, so the turn allows for that wait.
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	client = client.WithContext(ctx)
	r, err := client.Post("/api/v1/agents/"+url.PathEscape(turn.agent)+"/chats", map[string]string{"session_id": id, "origin": "CLI"})
	if err != nil {
		return result, errors.New("cannot open scenario chat")
	}
	var chat struct {
		ID string `json:"id" yaml:"id"`
	}
	if cli.CheckError(r) != nil || cli.ReadJSON(r, &chat) != nil || chat.ID != id {
		return result, errors.New("server did not confirm scenario chat identity")
	}
	notRun, resendPrompt := "", ""
	query := turn.expected
	read := func() (bool, string, error) {
		rows, err := fetchChatMessages(client, id)
		if err != nil {
			return false, "", errors.New("cannot read scenario transcript")
		}
		sent, complete, expected := datasetTurnState(rows, turn)
		query = expected
		notRun, resendPrompt = datasetNotRunTurn(rows, turn)
		return sent, complete, nil
	}
	var socket *cli.WSClient
	defer func() {
		if socket != nil {
			socket.Close()
		}
	}()
	connect := func() error {
		if socket != nil {
			return nil
		}
		token, err := cli.WSTokenFromServer(client)
		if err != nil {
			return errors.New("cannot authenticate chat transport")
		}
		ws, err := cli.NewWSClient(client.BaseURL, token)
		if err != nil {
			return errors.New("cannot connect chat transport")
		}
		if err = ws.Subscribe("session:" + id); err != nil {
			ws.Close()
			return errors.New("cannot subscribe to chat")
		}
		socket = ws
		return nil
	}
	sent, complete, err := read()
	if err != nil {
		return result, err
	}
	created := false
	if !sent && complete == "" {
		if err := datasetWaitAgentIdle(ctx, client, turn.agent, 2*time.Second); err != nil {
			return result, err
		}
		if err := connect(); err != nil {
			return result, err
		}
		key := "demo-turn-" + id + "-" + turn.turn
		notice := datasetTurnNotice(turn.scenario)
		claimed, err := claimDatasetChatSubmission(client, filepath.Join(dir, id+"-"+turn.turn+".submitted"), channel, turn.actor, key, notice)
		if err != nil {
			return result, err
		}
		if claimed {
			created = true
			// Even if the send returns an error, its acceptance can be ambiguous.
			// Reconcile against durable history until the deadline.
			_ = sendRunMessage(socket, "agent:"+turn.agent, id, turn.prompt, 8, turn.metadata)
		}
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var resent time.Time
	for complete == "" {
		select {
		case <-ctx.Done():
			if notRun != "" {
				return result, errors.New("agent stayed busy with another run; the saved turn was not answered")
			}
			return result, errors.New("no verified reply; submission retained for reconciliation")
		case <-ticker.C:
			_, complete, err = read()
			if err != nil {
				return result, err
			}
			if complete == "" && notRun != "" && time.Since(resent) > 30*time.Second {
				// "Send again" replays the saved message; the server refuses
				// it once the message has an answer, so it never runs twice.
				if err := connect(); err != nil {
					return result, err
				}
				resent = time.Now()
				metadata := map[string]any{"resend_of": notRun}
				for k, v := range turn.metadata {
					metadata[k] = v
				}
				_ = sendRunMessage(socket, "agent:"+turn.agent, id, resendPrompt, 8, metadata)
			}
		}
	}
	var found struct {
		Hits []datasetSearchHit `json:"hits" yaml:"hits"`
	}
	// Search the mirror independently of the transcript. Missing indexing is
	// recoverable and never authorizes another paid send.
	if turn.scenario == "sheet-quote" {
		query = "Crewship Team"
	}
	resp, err := client.Post("/api/v1/conversations/search", map[string]any{"agent_id": turn.agent, "query": query, "limit": 100})
	if err != nil || cli.CheckError(resp) != nil || cli.ReadJSON(resp, &found) != nil {
		return result, errors.New("cannot verify searchable chat history")
	}
	for _, hit := range found.Hits {
		if hit.matches(id, complete) {
			result.Status = "EXISTING"
			if created {
				result.Status = "CREATED"
			}
			return result, nil
		}
	}
	return result, errors.New("reply persisted but absent from conversation search")
}

func seedDatasetLiveChats(ctx context.Context, client *cli.Client, dir, actorID string, out io.Writer, sources *datasetInboxSources) error {
	crews, _, err := verifyListCrews(client)
	if err != nil {
		return err
	}
	for _, target := range collectProvisionTargets(crews) {
		status, err := fetchProvisionStatus(client, target.id)
		if err != nil {
			return err
		}
		if status.Status == "completed" {
			continue
		}
		if status.Status == "idle" || status.Status == "failed" {
			if err := triggerProvisionOnce(ctx, client, target.id, 10*time.Minute); err != nil {
				return fmt.Errorf("cannot start provisioning %s", target.slug)
			}
		}
		if err := pollProvisionStatus(ctx, client, target.id, 15*time.Minute); err != nil {
			return fmt.Errorf("crew %s did not finish provisioning", target.slug)
		}
	}
	agents, err := tourListBySlug(client, "/api/v1/agents?limit=500")
	if err != nil {
		return err
	}
	run := func(t datasetChatTurn) error {
		t.actor = actorID
		result, err := seedDatasetTurn(ctx, client, dir, sources.ConversationID, t)
		fmt.Fprintf(out, "%s %s %s\n", result.Status, result.Step, result.ID)
		return err
	}
	// One failed chat is reported and the rest of the phase still runs.
	var handoffErr error
	for _, a := range seeddata.ActiveAgents() {
		id := agents[a.Slug]
		if id == "" {
			handoffErr = errors.Join(handoffErr, fmt.Errorf("missing demo agent %s", a.Slug))
			continue
		}
		t := datasetChatTurn{agent: id, scenario: a.Slug + "-handoff", turn: "intro", expected: "handoff", prompt: "Write a short handoff for the next shift in your role at Harbor Goods. Name one concrete next step. Start with the word Handoff. Do not make any changes."}
		if err := run(t); err != nil {
			handoffErr = errors.Join(handoffErr, fmt.Errorf("%s handoff: %w", a.Slug, err))
		}
	}
	lead := agents["alex"]
	memoryErr := seedDatasetMemoryConversation(client, lead, crews["engineering"], run)
	sheetErr := seedDatasetSheetConversation(ctx, client, lead, actorID, dir, run)
	askErr := seedDatasetAskConversation(ctx, client, agents["casey"], actorID, run)
	docErr := seedDatasetDocumentConversation(client, lead, actorID, out, run, sources)
	kinds, kindsErr := datasetHistoryKinds(client, actorID, lead, agents["casey"])
	printDatasetRows(out, kinds)
	stopped, stopErr := seedDatasetInterruptedChat(ctx, client, actorID, lead, sources.ConversationID)
	if stopErr != nil {
		stopped.Detail = stopErr.Error()
	}
	printDatasetRows(out, []datasetStepResult{stopped})
	return errors.Join(handoffErr, memoryErr, sheetErr, askErr, docErr, kindsErr, stopErr)
}

func seedDatasetMemoryConversation(client *cli.Client, lead, crew string, run func(datasetChatTurn) error) error {
	const fact = "Jantar47"
	write := datasetChatTurn{agent: lead, scenario: "memory-write", turn: "record", prompt: "Use a normal memory.write to add one fact to your long-term memory: the internal reference for the sample shipment is Jantar47. Keep all other entries. Confirm the reference once it is saved.", expected: fact}
	if err := run(write); err != nil {
		return err
	}
	var memory struct {
		Documents []seedMemoryDocument `json:"documents" yaml:"documents"`
	}
	if err := verifyBusinessGet(client, "/api/v1/memory/export?agent_slug=alex&crew_id="+url.QueryEscape(crew), &memory); err != nil {
		return errors.New("cannot read agent memory")
	}
	durable := false
	for _, doc := range memory.Documents {
		if strings.Contains(doc.Body, fact) {
			durable = true
			break
		}
	}
	if !durable {
		return errors.New("agent memory lacks the recorded demonstration fact")
	}
	if err := run(datasetChatTurn{agent: lead, scenario: "memory-recall", turn: "recall", prompt: "Which internal reference for the sample shipment did we keep in long-term memory? Look it up and reply with the reference.", expected: fact}); err != nil {
		return err
	}
	return nil
}

func seedDatasetSheetConversation(ctx context.Context, client *cli.Client, lead, actor, dir string, run func(datasetChatTurn) error) error {
	chat := datasetChatID(client.GetWorkspaceID()+"/"+actor, lead, "sheet-quote")
	path, err := datasetSheetAttachment(ctx, client, lead, chat)
	if err != nil {
		return err
	}
	// workbook-quantity replaces file-quantity: without the workbook's layout
	// the agent spent its turn finding the sheet inside the zip and ended
	// before reading it. A new turn name gives a fresh reservation.
	sheet := datasetChatTurn{agent: lead, scenario: "sheet-quote", turn: "workbook-quantity", prompt: "Read the attached cenova-nabidka.xlsx workbook and find the quantity for the Crewship Team license in its first worksheet. Use python3 with openpyxl load_workbook(path, data_only=True), or zipfile to read xl/worksheets/sheet1.xml and its inline strings. After checking the cell, end your reply with exactly: Crewship Team license: <quantity> units.", expected: "25", metadata: map[string]any{"page_context": map[string]string{"slug": "cenova-nabidka"}}}
	sheet.prompt = composeMessageWithAttachments(sheet.prompt, []string{path})
	sheet.legacyPrompt = composeMessageWithAttachments("Přečti z připojeného sešitu cenova-nabidka.xlsx list Nabídka a najdi množství u položky Licence Crewship Team. Sešit načti v python3: s openpyxl přes load_workbook(cesta, data_only=True), jinak přes zipfile. Uvnitř zipu je list Nabídka v souboru xl/worksheets/sheet1.xml (cesta bez úvodního lomítka) a texty jsou přímo v buňkách jako inlineStr. Odpověz až po přečtení hodnoty a jako poslední řádek odpovědi uveď přesně: Licence Crewship Team: <množství> kusů.", []string{path})
	if _, err := os.Stat(filepath.Join(dir, chat+"-quantity.submitted")); err == nil {
		if err := memory.WriteFileDurable(filepath.Join(dir, chat+"-quantity.superseded"), []byte("file-quantity\n"), 0600); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := run(sheet); err != nil {
		return err
	}
	sheet.turn = "price"
	sheet.prompt = "Find the unit price in the same row. Use this exact final line: Crewship Team license: <unit price> CZK."
	sheet.legacyPrompt = "Ve stejném řádku vyhledej ještě jednotkovou cenu. Použij jediný řádek přesně ve formátu Licence Crewship Team: <jednotková cena> Kč."
	sheet.expected = "2500"
	if err := run(sheet); err != nil {
		return err
	}
	return nil
}

func seedDatasetAskConversation(ctx context.Context, client *cli.Client, agent, actorID string, run func(datasetChatTurn) error) error {
	chat := datasetChatID(client.GetWorkspaceID()+"/"+actorID, agent, "form-delivery")
	prompt, envelope, err := buildAskSubmission(ctx, client, agent, chat, "check-form", []string{"record=FORM-103", "destination=Sales inbox", "problem=A customer sent the contact form, but the inquiry never reached the sales inbox."}, nil)
	if err != nil {
		return err
	}
	return run(datasetChatTurn{agent: agent, scenario: "form-delivery", turn: "investigate", prompt: prompt, expected: "FORM-103", metadata: map[string]any{askforms.EnvelopeMetadataKey: envelope}})
}

type datasetDocumentResult struct {
	PageID     string `json:"page_id" yaml:"page_id"`
	Slug       string `json:"page_slug" yaml:"page_slug"`
	Agent      string `json:"agent_id" yaml:"agent_id"`
	Owner      string `json:"on_behalf_of_user_id" yaml:"on_behalf_of_user_id"`
	Run        string `json:"run_id" yaml:"run_id"`
	Revision   *int   `json:"revision" yaml:"revision"`
	Type       string `json:"type" yaml:"type"`
	Submission string `json:"submission_id" yaml:"submission_id"`
}

func (r datasetDocumentResult) matchesSubmission(submission, actor, agent string) bool {
	return submission != "" && r.Submission == submission && r.Type == "document" && r.Agent == agent && r.Owner == actor && r.PageID != "" && r.Slug != "" && r.Run != "" && r.Revision != nil && *r.Revision == 0
}

func seedDatasetDocumentConversation(client *cli.Client, agent, actor string, out io.Writer, run func(datasetChatTurn) error, sources *datasetInboxSources) error {
	var status struct {
		Enabled *bool `json:"enabled" yaml:"enabled"`
	}
	if err := teamSeedJSON(client, "GET", "/api/v1/documents/status", nil, &status); err != nil || status.Enabled == nil {
		return errors.New("cannot confirm Documents availability")
	}
	if !*status.Enabled {
		fmt.Fprintln(out, "PREREQ chat/create-document documents service not configured on this installation")
		return nil
	}
	const scenario = "create-document"
	chat := datasetChatID(client.GetWorkspaceID()+"/"+actor, agent, scenario)
	submission := uuid.NewSHA1(uuid.NameSpaceOID, []byte(chat+"/create")).String()
	if err := run(datasetChatTurn{agent: agent, scenario: scenario, turn: "create", prompt: "Create a document named Shipping in this private chat and write a short procedure for the sample shipment. Confirm the full name after saving.", legacyPrompt: "V tomto soukromém chatu vytvoř nový dokument s názvem Expedice a napiš do něj krátký postup pro vzorovou zásilku. Po uložení potvrď název Expedice.", expected: "shipping", legacyExpected: "expedice", metadata: map[string]any{documents.ComposerCreationMetadataKey: map[string]any{"submission_id": submission, "drafting": true}}}); err != nil {
		return err
	}
	var result struct {
		Results []datasetDocumentResult `json:"results" yaml:"results"`
	}
	if err := teamSeedJSON(client, "GET", "/api/v1/chats/"+chat+"/document-results", nil, &result); err != nil {
		return err
	}
	for _, r := range result.Results {
		if r.matchesSubmission(submission, actor, agent) {
			var page struct {
				ID       string `json:"id" yaml:"id"`
				Document bool   `json:"has_document" yaml:"has_document"`
			}
			if err := teamSeedJSON(client, "GET", "/api/v1/pages/"+url.PathEscape(r.Slug), nil, &page); err == nil && page.ID == r.PageID && page.Document {
				sources.DocumentPageID = page.ID
				sources.DocumentChatID = chat
				sources.SubmissionID = r.Submission
				sources.AgentID = r.Agent
				fmt.Fprintf(out, "EXISTING document/chat-result %s\n", page.ID)
				return nil
			}
		}
	}
	fmt.Fprintln(out, "MISSING document/chat-result")
	return errors.New("created Document absent from the source conversation or inaccessible")
}

// datasetTurnNotice is the team-chat line that claims a scenario turn. It is
// visible to people, so it explains the conversation instead of naming the
// scenario key; the client_id keeps the claim idempotent.
func datasetTurnNotice(scenario string) string {
	switch {
	case strings.HasSuffix(scenario, "-handoff"):
		return "I asked a colleague for a short handoff for the next shift."
	case scenario == "memory-write":
		return "I asked the shipping lead to remember the reference for the sample shipment."
	case scenario == "memory-recall":
		return "I asked the shipping lead to look up the sample shipment reference from memory."
	case scenario == "sheet-quote":
		return "I asked the shipping lead to read the quantity and price from the price quote workbook."
	case scenario == "form-delivery":
		return "I asked Casey to find out why a website inquiry never reached the sales inbox."
	default:
		return "I started a conversation with an agent about today's work."
	}
}
