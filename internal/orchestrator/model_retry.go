package orchestrator

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ModelRetryEventType is the one normalised event every adapter emits when the
// CLI is retrying a request to the model API (B3). Each runtime reports the
// same situation in its own shape:
//
//   - Claude Code: `system` / `api_retry` with attempt, max_retries,
//     retry_delay_ms, error_status and error (all fields known);
//   - Codex: an `error` envelope whose message reads "Reconnecting... n/m"
//     (attempt and maximum only);
//   - OpenCode: a `retry` envelope with attempt, nextRetryAt and error.
//
// The runtime-specific event is still emitted unchanged (journals, the legacy
// chat status line and the in-band failure classifier read it). This event is
// emitted right after it, so a chat client renders one sentence for all three
// runtimes: "<runtime> can't reach the model API (503 · overloaded). Retrying
// in 4 s · attempt 2 of 5".
const ModelRetryEventType = "model_retry"

// ModelRetry is the normalised payload. Zero values mean "the runtime did not
// say": MaxAttempts 0 is an unknown maximum, Status 0 is "no HTTP response",
// a zero RetryAt / DelayMs is an unknown wait.
type ModelRetry struct {
	Runtime     string
	Attempt     int
	MaxAttempts int
	DelayMs     int64
	RetryAt     time.Time
	Reason      string
	Status      int
	Message     string
}

// Event renders the normalised retry as an AgentEvent. retry_at and delay_ms
// are kept consistent: when only one is known the other is derived from now.
func (r ModelRetry) Event(now time.Time) AgentEvent {
	if r.DelayMs <= 0 && !r.RetryAt.IsZero() {
		if d := r.RetryAt.Sub(now).Milliseconds(); d > 0 {
			r.DelayMs = d
		}
	}
	if r.RetryAt.IsZero() && r.DelayMs > 0 {
		r.RetryAt = now.Add(time.Duration(r.DelayMs) * time.Millisecond)
	}
	meta := map[string]interface{}{
		"runtime":      r.Runtime,
		"attempt":      r.Attempt,
		"max_attempts": r.MaxAttempts,
		"reason":       r.Reason,
		"status":       r.Status,
	}
	if r.DelayMs > 0 {
		meta["delay_ms"] = r.DelayMs
	}
	if !r.RetryAt.IsZero() {
		meta["retry_at"] = r.RetryAt.UTC().Format("2006-01-02T15:04:05.000Z07:00")
	}
	if r.Message != "" {
		meta["message"] = r.Message
	}
	content := fmt.Sprintf("Retrying the model request (attempt %d)", r.Attempt)
	if r.MaxAttempts > 0 {
		content = fmt.Sprintf("Retrying the model request (attempt %d of %d)", r.Attempt, r.MaxAttempts)
	}
	return AgentEvent{Type: ModelRetryEventType, Content: content, Metadata: meta, Timestamp: now}
}

// claudeRetryReason maps Claude Code's api_retry `error` class onto the
// normalised reason. Unknown classes pass through so a new upstream class is
// still shown rather than collapsed.
func claudeRetryReason(errClass string, status int, noResponse bool) string {
	errClass = strings.TrimSpace(errClass)
	switch {
	case errClass != "":
		return errClass
	case noResponse:
		return "no_response"
	case status == 0:
		return "unreachable"
	default:
		return httpStatusReason(status)
	}
}

// httpStatusReason names the common retryable HTTP statuses.
func httpStatusReason(status int) string {
	switch status {
	case 429:
		return "rate_limit"
	case 529:
		return "overloaded"
	case 500, 502, 503, 504:
		return "server_error"
	case 0:
		return ""
	default:
		return "http_" + strconv.Itoa(status)
	}
}

// claudeModelRetry builds the normalised event from Claude Code's api_retry
// envelope.
func claudeModelRetry(msg streamJSONMessage) ModelRetry {
	noResponse := len(msg.NoResponse) > 0 && strings.TrimSpace(string(msg.NoResponse)) != "null"
	r := ModelRetry{
		Runtime:     "claude_code",
		Attempt:     msg.Attempt,
		MaxAttempts: msg.MaxRetries,
		DelayMs:     int64(msg.RetryDelayMs),
		Status:      msg.ErrorStatus,
		Reason:      claudeRetryReason(msg.ErrorMessage, msg.ErrorStatus, noResponse),
	}
	if r.DelayMs <= 0 && noResponse {
		var nr struct {
			RetryWaitMs float64 `json:"retry_wait_ms"`
		}
		if json.Unmarshal(msg.NoResponse, &nr) == nil && nr.RetryWaitMs > 0 {
			r.DelayMs = int64(nr.RetryWaitMs)
		}
	}
	return r
}

// codexStatusPattern finds an HTTP status inside Codex's free-text reconnect
// reason, e.g. "Reconnecting... 2/5 (unexpected status 503 Service Unavailable)".
var codexStatusPattern = regexp.MustCompile(`\b([45][0-9][0-9])\b`)

// codexModelRetry builds the normalised event from a Codex "Reconnecting...
// n/m (reason)" progress message. ok is false when the text does not match the
// strict pattern isCodexReconnectProgress already accepted.
func codexModelRetry(message string) (ModelRetry, bool) {
	parts := codexReconnectPattern.FindStringSubmatch(strings.TrimSpace(message))
	if parts == nil {
		return ModelRetry{}, false
	}
	attempt, err1 := strconv.Atoi(parts[1])
	limit, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil {
		return ModelRetry{}, false
	}
	r := ModelRetry{Runtime: "codex", Attempt: attempt, MaxAttempts: limit, Reason: "reconnecting", Message: strings.TrimSpace(message)}
	if open := strings.Index(message, "("); open >= 0 {
		detail := strings.TrimSuffix(strings.TrimSpace(message[open+1:]), ")")
		if m := codexStatusPattern.FindStringSubmatch(detail); m != nil {
			r.Status, _ = strconv.Atoi(m[1])
			if reason := httpStatusReason(r.Status); reason != "" {
				r.Reason = reason
			}
		}
		if lower := strings.ToLower(detail); strings.Contains(lower, "overloaded") {
			r.Reason = "overloaded"
		} else if strings.Contains(lower, "rate limit") {
			r.Reason = "rate_limit"
		}
	}
	return r, true
}

// opencodeRetryEnvelope is OpenCode 2.x's
// {"type":"retry","attempt":n,"nextRetryAt":<epoch ms|RFC3339>,"error":{...}}.
type opencodeRetryEnvelope struct {
	Attempt     json.Number     `json:"attempt"`
	NextRetryAt json.RawMessage `json:"nextRetryAt"`
	Error       json.RawMessage `json:"error"`
}

// opencodeModelRetry parses one retry envelope. Unknown or malformed fields
// degrade to zero values; the event is still emitted so the user sees that
// the runtime is retrying.
func opencodeModelRetry(line []byte, now time.Time) ModelRetry {
	r := ModelRetry{Runtime: "opencode", Reason: "retrying"}
	var env opencodeRetryEnvelope
	dec := json.NewDecoder(strings.NewReader(string(line)))
	dec.UseNumber()
	if dec.Decode(&env) != nil {
		return r
	}
	if n, err := env.Attempt.Int64(); err == nil && n > 0 {
		r.Attempt = int(n)
	} else if f, err := env.Attempt.Float64(); err == nil && f > 0 {
		r.Attempt = int(f)
	}
	r.RetryAt = parseOpenCodeRetryAt(env.NextRetryAt)
	if !r.RetryAt.IsZero() {
		if d := r.RetryAt.Sub(now).Milliseconds(); d > 0 {
			r.DelayMs = d
		}
	}
	if s := strings.TrimSpace(string(env.Error)); s != "" && s != "null" {
		r.Message = decodeOpenCodeError(env.Error)
		var obj struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			StatusCode int    `json:"statusCode"`
			Data       struct {
				StatusCode int    `json:"statusCode"`
				Message    string `json:"message"`
			} `json:"data"`
		}
		if json.Unmarshal(env.Error, &obj) == nil {
			r.Status = obj.Data.StatusCode
			if r.Status == 0 {
				r.Status = obj.StatusCode
			}
		}
		lower := strings.ToLower(r.Message)
		switch {
		case strings.Contains(lower, "overloaded"):
			r.Reason = "overloaded"
		case strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests"):
			r.Reason = "rate_limit"
		case r.Status != 0:
			r.Reason = httpStatusReason(r.Status)
		case strings.Contains(lower, "network") || strings.Contains(lower, "connect") || strings.Contains(lower, "fetch failed"):
			r.Reason = "unreachable"
		}
	}
	return r
}

// parseOpenCodeRetryAt accepts nextRetryAt as epoch milliseconds (number or
// numeric string) or an RFC 3339 timestamp.
func parseOpenCodeRetryAt(raw json.RawMessage) time.Time {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return time.Time{}
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		s = strings.TrimSpace(str)
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t
		}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		// Seconds are plausible from older emitters; anything below year
		// 2001 in milliseconds is treated as seconds.
		if f < 1e12 {
			return time.UnixMilli(int64(f * 1000))
		}
		return time.UnixMilli(int64(f))
	}
	return time.Time{}
}
