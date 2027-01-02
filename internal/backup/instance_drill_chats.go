package backup

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// drillChats reads every chat's transcript back from the restored output
// store. The database lists a chat and counts its messages, but what was said
// is in conversations/<chat>.jsonl; without that file the chat opens empty.
//
// The search index gets its row after the transcript line is written and keeps
// it when the message is replaced, so every indexed message must be in the
// transcript. A chat the index does not know (it is older than the index) can
// only be checked for being there and readable: lines lost from its end leave
// no trace, and the result says so.
func drillChats(ctx context.Context, db *sql.DB, outputDir string) DrillCheck {
	c := DrillCheck{Name: DrillCheckChats}
	fail := func(err error) DrillCheck {
		c.Status, c.Detail = DrillStatusFailed, err.Error()
		return c
	}
	chats, err := drillStrings(ctx, db, `SELECT id FROM chats c WHERE COALESCE(message_count, 0) > 0
		OR EXISTS (SELECT 1 FROM conversation_messages m WHERE m.session_id = c.id) ORDER BY id`)
	if err != nil {
		return fail(err)
	}
	var bad []string
	unindexed := 0
	for _, id := range chats {
		indexed, err := drillStrings(ctx, db, `SELECT id FROM conversation_messages WHERE session_id = ?`, id)
		if err != nil {
			return fail(err)
		}
		c.Checked++
		ok, err := drillTranscript(ctx, outputDir, id, indexed)
		if err != nil {
			return fail(err)
		}
		if !ok {
			c.Failed++
			if len(bad) < 5 {
				bad = append(bad, id)
			}
		} else if len(indexed) == 0 {
			unindexed++
		}
	}
	c = finishCheck(c, "chat(s) readable, no indexed message missing", "chat(s) have a missing or damaged transcript", bad)
	if unindexed > 0 {
		c.Detail += fmt.Sprintf("; %d not in the search index, so messages lost from them would not show", unindexed)
	}
	return c
}

func drillStrings(ctx context.Context, db *sql.DB, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// drillTranscript reports whether one transcript is there, is readable to its
// last line and holds every indexed message. The error is only for a cancelled
// drill.
func drillTranscript(ctx context.Context, outputDir, chatID string, indexed []string) (bool, error) {
	if _, err := safepath.ValidateComponent(chatID); err != nil || chatID == "" {
		return false, nil
	}
	f, err := os.Open(filepath.Join(outputDir, "conversations", chatID+".jsonl"))
	if err != nil {
		return false, nil
	}
	defer func() { _ = f.Close() }()
	missing := make(map[string]struct{}, len(indexed))
	for _, id := range indexed {
		missing[id] = struct{}{}
	}
	r := bufio.NewReader(f)
	messages := 0
	for {
		line, oversized, err := readPinnedTranscriptLine(ctx, r)
		if errors.Is(err, io.EOF) {
			return messages > 0 && len(missing) == 0, nil
		}
		if err != nil {
			return false, ctx.Err()
		}
		// A last line without its end is a record cut short by a crash.
		if oversized || !bytes.HasSuffix(line, []byte("\n")) || !validPinnedTranscriptLine(line, chatID) {
			return false, nil
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row struct {
			ID     string `json:"id"`
			Record string `json:"record"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return false, nil
		}
		// Control rows, such as the one that replaces an edited message, are
		// not messages.
		if row.Record != "" {
			continue
		}
		messages++
		delete(missing, row.ID)
	}
}
