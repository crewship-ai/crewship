package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"

	"github.com/crewship-ai/crewship/internal/cli"
)

// listValue follows lib/list-answer.ts. A null list is empty, but a missing
// list is a failed read. No keys means a bare list. Include "" among named
// keys for endpoints which also accept a legacy bare list.
func listValue(raw []byte, keys ...string) ([]byte, error) {
	if !json.Valid(raw) {
		return nil, fmt.Errorf("decode response: invalid JSON list document")
	}
	raw = bytes.TrimSpace(raw)
	if len(keys) == 0 || keys[0] == "" && raw[0] != '{' {
		if raw[0] == '[' || bytes.Equal(raw, []byte("null")) {
			return raw, nil
		}
		return nil, fmt.Errorf("decode response: expected a list")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decode response: expected an object containing a list")
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if value, ok := fields[key]; ok {
			if value[0] == '[' || bytes.Equal(value, []byte("null")) {
				return value, nil
			}
			return nil, fmt.Errorf("decode response: %q is not a list", key)
		}
	}
	return nil, fmt.Errorf("decode response: missing list %v", keys)
}

// Decode the original document to preserve metadata and the command's wire format.
func readListJSON(resp *http.Response, dst any, keys ...string) error {
	raw, err := readServerDocument(resp)
	if err != nil {
		return err
	}
	if _, err = listValue(raw, keys...); err != nil {
		return err
	}
	if err = json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

const maxListPages = 200

// A catalog can have an empty page before the end: the server applies
// tag filters after calculating X-Next-Offset. Only that header advances it.
func fetchListPages[T any](client *cli.Client, path string) (rows []T, truncated bool, err error) {
	u, err := url.Parse(path)
	if err != nil {
		return nil, false, err
	}
	q := u.Query()
	offset := 0
	for page := 0; page < maxListPages; page++ {
		resp, err := client.Get(u.String())
		if err != nil {
			return nil, false, err
		}
		if err := cli.CheckError(resp); err != nil {
			return nil, false, err
		}
		var batch []T
		if err := readListJSON(resp, &batch); err != nil {
			return nil, false, err
		}
		rows = append(rows, batch...)
		next, err := nextListOffset(resp, offset)
		if err != nil {
			return nil, false, err
		}
		if next == 0 {
			return rows, false, nil
		}
		offset = next
		q.Set("offset", strconv.Itoa(offset))
		u.RawQuery = q.Encode()
	}
	return rows, true, nil
}

// Return the error after writing the complete JSON or YAML document.
// exitWithError reports it on stderr and sets a non-zero exit status.
func finishList(truncated bool, renderErr error) error {
	if renderErr != nil {
		return renderErr
	}
	if truncated {
		return fmt.Errorf("incomplete list: stopped after %d pages while the server still indicated another page", maxListPages)
	}
	return nil
}

type historyPage struct {
	Page       int `json:"page" yaml:"page"`
	TotalPages int `json:"total_pages" yaml:"total_pages"`
}

func (p *historyPage) hint(requested int) {
	if p == nil {
		return
	}
	page := p.Page
	if page == 0 {
		page = max(requested, 1)
	}
	if p.TotalPages > page {
		fmt.Fprintf(os.Stderr, "more results: --page %d (%d pages total)\n", page+1, p.TotalPages)
	}
}

// Some histories expose only a limit, with no total or continuation token.
func warnHistoryLimit(shown, limit, maximum int) {
	if shown < limit || limit <= 0 {
		return
	}
	if limit < maximum {
		fmt.Fprintf(os.Stderr, "history may be incomplete: request more with --limit %d\n", min(limit*2, maximum))
	} else {
		fmt.Fprintf(os.Stderr, "history may be incomplete: reached the server limit of %d rows\n", maximum)
	}
}

func nextListOffset(resp *http.Response, offset int) (int, error) {
	values := resp.Header.Values("X-Next-Offset")
	if len(values) == 0 {
		return 0, nil
	}
	next, err := strconv.Atoi(values[0])
	if len(values) != 1 || err != nil || next <= offset {
		return 0, fmt.Errorf("invalid next offset after %d", offset)
	}
	return next, nil
}
