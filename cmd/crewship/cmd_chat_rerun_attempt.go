package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

type chatRerunAttempt struct {
	Agent, Target, GeneratedKey, Binding string
	Revision                             *int64
	Started                              time.Time
}

// Bind the original credential, arguments and saved selection. No message,
// caller-supplied key or bearer is written to the local record.
func (a chatRerunAttempt) binding(client *cli.Client, path, override, key, text string) string {
	a.Binding = ""
	mac := hmac.New(sha256.New, []byte(client.Token))
	_ = json.NewEncoder(mac).Encode([]any{a, path, override, key, text})
	return hex.EncodeToString(mac.Sum(nil))
}

func runVersionedChat(cmd *cobra.Command, client *cli.Client, chatID, text string) error {
	key, _ := cmd.Flags().GetString("idempotency-key")
	key = strings.TrimSpace(key)
	if len(key) > 128 || strings.IndexFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
		return errors.New("invalid idempotency key")
	}
	override, _ := cmd.Flags().GetString("agent")
	kind := cmd.Name()
	path, lease, err := lockCommandAttempt(client, "chat", chatID, kind, key)
	if err != nil {
		return err
	}
	defer lease.Close()
	var a chatRerunAttempt
	raw, err := os.ReadFile(path)
	fresh := errors.Is(err, os.ErrNotExist)
	switch {
	case fresh:
		agent, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return errors.New("could not resolve chat agent; no request sent")
		}
		head, err := readChatHead(client, chatID)
		if err != nil {
			return errors.New("could not read chat history; no request sent")
		}
		target := answerAgainTurn(head.Messages)
		if kind == "edit-last" {
			target = lastUserMessageID(head.Messages)
		}
		if target == "" || head.Revision == nil {
			return errors.New("chat has no target with a known revision; no request sent")
		}
		a = chatRerunAttempt{Agent: agent, Target: target, Revision: head.Revision, Started: time.Now().UTC()}
		if key == "" {
			a.GeneratedKey = newCLIIdempotencyKey("")
		}
		a.Binding = a.binding(client, path, override, key, text)
		if err := saveCommandAttempt(path, a); err != nil {
			return err
		}
	case err != nil || json.Unmarshal(raw, &a) != nil || a.Revision == nil || a.Agent == "" || a.Target == "" || a.Started.IsZero() || a.Binding == "" || (key == "") != (a.GeneratedKey != ""):
		return invalidCommandAttempt(path)
	case a.Binding != a.binding(client, path, override, key, text):
		return errors.New("saved chat attempt does not match; use the original credential and arguments or choose a new --idempotency-key for a new attempt")
	case time.Since(a.Started) < 0 || time.Since(a.Started) >= 24*time.Hour:
		return errors.New("chat retry window expired; inspect chat history before choosing a new --idempotency-key")
	}
	body := map[string]any{"expected_revision": *a.Revision}
	if kind == "edit-last" {
		body["message_id"] = a.Target
		body["content"] = text
	} else {
		body["turn_id"] = a.Target
	}
	wireKey := key
	if wireKey == "" {
		wireKey = a.GeneratedKey
	}
	resp, err := client.WithContext(cmd.Context()).WithSinglePost().WithHeader("Idempotency-Key", wireKey).Post("/api/v1/agents/"+url.PathEscape(a.Agent)+"/chats/"+url.PathEscape(chatID)+"/"+kind, body)
	unknown := errors.New("chat outcome unknown; repeat the identical command here within 24 hours to reuse its original key, message and revision")
	if err != nil {
		return unknown
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout {
		if key == "" && fresh {
			if err := clearCommandAttempt(path, "chat request refused"); err != nil {
				return err
			}
		}
		return fmt.Errorf("chat request refused (HTTP %d); inspect chat history before starting a new attempt", resp.StatusCode)
	}
	var out rerunAccepted
	if resp.StatusCode != http.StatusAccepted || cli.ReadJSON(resp, &out) != nil || out.Status != "accepted" || out.RunID == "" || out.Kind != strings.ReplaceAll(kind, "-", "_") {
		return unknown
	}
	if err := printRerunAccepted(chatID, out); err != nil {
		return err
	}
	if key == "" {
		return clearCommandAttempt(path, "chat request accepted")
	}
	return nil
}
