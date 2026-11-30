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
)

type datasetChatTurn struct {
	agent, scenario, turn, prompt, expected string
	actor                                   string
	metadata                                map[string]any
}

func datasetChatID(workspace, agent, scenario string) string {
	h := sha256.Sum256([]byte("full-chat-v1/" + workspace + "/" + agent + "/" + scenario))
	return "c" + hex.EncodeToString(h[:12])
}

// Match the response following this exact user turn. A later conversation,
// including a person's subsequent edits and replies, belongs to the user.
var sheetQuantity = regexp.MustCompile(`(?i)^Licence Crewship Team: 25 kusů$`)
var sheetPrice = regexp.MustCompile(`(?i)^Licence Crewship Team: 2[ \x{a0}\x{202f}]?500 Kč$`)

func datasetTurnState(rows []map[string]any, turn datasetChatTurn) (sent bool, replyID string) {
	for _, row := range rows {
		switch row["role"] {
		case "user":
			if sent {
				return true, ""
			}
			prompt, slug := retryContent(row)
			sent = prompt == turn.prompt
			if sent && turn.scenario == "sheet-quote" {
				page := eventMeta(eventMeta(row["metadata"])["page_context"])
				if slug != "cenova-nabidka" || metaStr(page, "snapshot_at") == "" || metaStr(page, "page_id") == "" {
					return true, ""
				}
			}
		case "assistant":
			if !sent {
				continue
			}
			content, _ := row["content"].(string)
			matches := strings.Contains(strings.ToLower(content), strings.ToLower(turn.expected))
			if turn.scenario == "sheet-quote" {
				if turn.turn == "quantity" {
					matches = sheetQuantity.MatchString(strings.TrimSpace(content))
				} else {
					matches = sheetPrice.MatchString(strings.TrimSpace(content))
				}
			}
			if matches {
				if id, _ := row["id"].(string); id != "" {
					return true, id
				}
			}
		}
	}
	return sent, ""
}

type datasetSearchHit struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Role      string `json:"role"`
}

func (hit datasetSearchHit) matches(chat, reply string) bool {
	return reply != "" && hit.SessionID == chat && hit.ID == reply && hit.Role == "assistant"
}

// Reserve the turn before the WebSocket send. A process that loses its
// acknowledgement may observe the transcript but cannot submit it again.
func reserveDatasetTurn(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, f.Close()
}

func seedDatasetTurn(ctx context.Context, client *cli.Client, dir string, turn datasetChatTurn) (datasetStepResult, error) {
	id := datasetChatID(client.GetWorkspaceID()+"/"+turn.actor, turn.agent, turn.scenario)
	result := datasetStepResult{Step: "chat/" + turn.scenario + "/" + turn.turn, Status: "FAILED", ID: id}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	client = client.WithContext(ctx)
	r, err := client.Post("/api/v1/agents/"+url.PathEscape(turn.agent)+"/chats", map[string]string{"session_id": id, "origin": "CLI"})
	if err != nil {
		return result, errors.New("cannot open scenario chat")
	}
	var chat struct {
		ID string `json:"id"`
	}
	if cli.CheckError(r) != nil || cli.ReadJSON(r, &chat) != nil || chat.ID != id {
		return result, errors.New("server did not confirm scenario chat identity")
	}
	read := func() (bool, string, error) {
		rows, err := fetchChatMessages(client, id)
		if err != nil {
			return false, "", errors.New("cannot read scenario transcript")
		}
		sent, complete := datasetTurnState(rows, turn)
		return sent, complete, nil
	}
	sent, complete, err := read()
	if err != nil {
		return result, err
	}
	created := false
	if !sent && complete == "" {
		token, err := cli.WSTokenFromServer(client)
		if err != nil {
			return result, errors.New("cannot authenticate chat transport")
		}
		socket, err := cli.NewWSClient(client.BaseURL, token)
		if err != nil {
			return result, errors.New("cannot connect chat transport")
		}
		defer socket.Close()
		if err = socket.Subscribe("session:" + id); err != nil {
			return result, errors.New("cannot subscribe to chat")
		}
		claimed, err := reserveDatasetTurn(filepath.Join(dir, id+"-"+turn.turn+".submitted"))
		if err != nil {
			return result, errors.New("cannot persist scenario submission")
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
	for complete == "" {
		select {
		case <-ctx.Done():
			return result, errors.New("no verified reply; submission retained for reconciliation")
		case <-ticker.C:
			_, complete, err = read()
			if err != nil {
				return result, err
			}
		}
	}
	var found struct {
		Hits []datasetSearchHit `json:"hits"`
	}
	// Search the mirror independently of the transcript. Missing indexing is
	// recoverable and never authorizes another paid send.
	query := turn.expected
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

func seedDatasetLiveChats(ctx context.Context, client *cli.Client, dir, actorID string, out io.Writer) error {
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
		result, err := seedDatasetTurn(ctx, client, dir, t)
		fmt.Fprintf(out, "%s %s %s\n", result.Status, result.Step, result.ID)
		return err
	}
	for _, a := range seeddata.ActiveAgents() {
		id := agents[a.Slug]
		if id == "" {
			return fmt.Errorf("missing demo agent %s", a.Slug)
		}
		t := datasetChatTurn{agent: id, scenario: a.Slug + "-handoff", turn: "intro", expected: "předání", prompt: "Připrav krátké předání práce pro příští směnu ve své roli v ukázkové firmě Harbor Goods. Uveď jeden konkrétní krok. Začni slovem Předání. Neprováděj změny."}
		if err := run(t); err != nil {
			return err
		}
	}
	lead := agents["alex"]
	const fact = "Jantar47"
	write := datasetChatTurn{agent: lead, scenario: "memory-write", turn: "record", prompt: "Přidej běžnou operací memory.write do své trvalé paměti nový ukázkový fakt: interní označení vzorové zásilky je Jantar47. Zachovej všechny ostatní záznamy. Po úspěchu potvrď označení.", expected: fact}
	if err := run(write); err != nil {
		return err
	}
	var memory struct {
		Documents []seedMemoryDocument `json:"documents"`
	}
	if err := verifyBusinessGet(client, "/api/v1/memory/export?agent_slug=alex&crew_id="+url.QueryEscape(crews["engineering"]), &memory); err != nil {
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
	if err := run(datasetChatTurn{agent: lead, scenario: "memory-recall", turn: "recall", prompt: "Jaké interní označení vzorové zásilky jsme si ponechali v trvalé paměti? Načti ho a odpověz označením.", expected: fact}); err != nil {
		return err
	}
	sheet := datasetChatTurn{agent: lead, scenario: "sheet-quote", turn: "quantity", prompt: "Přečti z přiloženého sešitu Cenová nabídka množství u položky Licence Crewship Team. Použij jediný řádek přesně ve formátu Licence Crewship Team: <množství> kusů.", expected: "25", metadata: map[string]any{"page_context": map[string]string{"slug": "cenova-nabidka"}}}
	if err := run(sheet); err != nil {
		return err
	}
	sheet.turn = "price"
	sheet.prompt = "Ve stejném řádku vyhledej ještě jednotkovou cenu. Použij jediný řádek přesně ve formátu Licence Crewship Team: <jednotková cena> Kč."
	sheet.expected = "2500"
	if err := run(sheet); err != nil {
		return err
	}
	agent := agents["casey"]
	chat := datasetChatID(client.GetWorkspaceID()+"/"+actorID, agent, "form-delivery")
	prompt, envelope, err := buildAskSubmission(ctx, client, agent, chat, "check-form", []string{"record=FORM-103", "destination=Demo sales inbox", "problem=The demo inquiry did not arrive."}, nil)
	if err != nil {
		return err
	}
	return run(datasetChatTurn{agent: agent, scenario: "form-delivery", turn: "investigate", prompt: prompt, expected: "FORM-103", metadata: map[string]any{askforms.EnvelopeMetadataKey: envelope}})
}
