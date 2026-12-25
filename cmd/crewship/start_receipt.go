package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"syscall"

	"github.com/crewship-ai/crewship/internal/cli"
)

func uncertainStartResponse(resp *http.Response) bool {
	return resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 300 && resp.StatusCode < 400
}

// Never wrap an uncertain response. Transport errors may contain the URL,
// and an upstream error page may echo submitted data.
func startReceiptError(action string, resp *http.Response, cause error) error {
	code := cli.ExitGeneric
	if cause != nil {
		code = cli.ExitCodeFor(cause)
	}
	detail := "connection interrupted"
	if errors.Is(cause, context.DeadlineExceeded) {
		return cli.WithExitCode(fmt.Errorf("%s unconfirmed: %w", action, context.DeadlineExceeded), code)
	}
	if errors.Is(cause, syscall.ECONNREFUSED) {
		detail = "connection refused"
	}
	if resp != nil {
		detail = "missing or invalid receipt"
		if uncertainStartResponse(resp) {
			code = (&cli.APIError{Status: resp.StatusCode}).ExitCode()
			detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
	}
	return cli.WithExitCode(fmt.Errorf("%s unconfirmed (%s)", action, detail), code)
}

func unconfirmedStart(action, flag, key string, resp *http.Response, cause error) error {
	advice := "Check history before trying again. Effects may already have occurred."
	if key != "" {
		advice += " If retrying, use the same arguments and " + flag + " " + shellArg(key) + "."
	}
	return fmt.Errorf("%w. %s", startReceiptError(action, resp, cause), advice)
}
