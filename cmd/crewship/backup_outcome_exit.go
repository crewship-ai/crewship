package main

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/crewship-ai/crewship/internal/cli"
)

// exitPartial is the exit code of a backup, restore or drill that finished
// but did not get everything back: a restore or drill whose result is
// "partial", or a backup run whose status is "incomplete". It is kept apart
// from cli.ExitGeneric (1), which those commands still use for "failed", so a
// script can tell "nothing usable" from "usable, with gaps listed" without
// parsing prose. The output (human or --format json/yaml) is written in full
// before the command exits with it.
const exitPartial = 10

// partialResultError is returned by a backup command whose outcome was
// partial or incomplete. Its message names what to read next.
type partialResultError struct {
	msg string
}

func (e *partialResultError) Error() string { return e.msg }

// ExitCode implements cli.ExitCoder.
func (e *partialResultError) ExitCode() int { return exitPartial }

func newPartialResultError(format string, args ...any) error {
	return &partialResultError{msg: fmt.Sprintf(format, args...)}
}

var _ cli.ExitCoder = (*partialResultError)(nil)

// readJSONDocument decodes a 2xx response body twice from one read: into v
// for the human renderer, and into a generic document that keeps every field
// the server sent, for --format json/yaml/ndjson. A machine consumer then
// gets the server's fields, including ones this CLI does not know about yet,
// instead of a subset of them.
func readJSONDocument(resp *http.Response, v any) (map[string]any, error) {
	var raw json.RawMessage
	if err := cli.ReadJSON(resp, &raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return doc, nil
}
