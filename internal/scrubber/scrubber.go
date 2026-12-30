package scrubber

import (
	"fmt"
	"github.com/crewship-ai/crewship/internal/literalfilter"
	"regexp"
	"sync"
)

type pattern struct {
	filter literalfilter.Filter
	name   string
	re     *regexp.Regexp
}

// Scrubber detects and redacts credential patterns from text.
// It is safe for concurrent use.
type Scrubber struct {
	mu       sync.RWMutex
	patterns []pattern
}

// builtinPatterns holds the built-in credential regexes, compiled ONCE at
// package init (#1054). Order matters: more specific patterns first, generic
// last. New() copies this slice into each Scrubber so per-instance AddPattern
// can't mutate the shared set. Previously New() ran ~17 regexp.MustCompile on
// every call, and the keeper /execute hot path builds a fresh Scrubber per
// request.
var builtinPatterns = []pattern{
	// SSH/RSA/EC private keys (multiline)
	{name: "ssh_private_key", filter: literalfilter.ExactAll("-----BEGIN OPENSSH PRIVATE KEY-----"), re: regexp.MustCompile(`-----BEGIN OPENSSH PRIVATE KEY-----[\s\S]*?-----END OPENSSH PRIVATE KEY-----`)},
	{name: "private_key", filter: literalfilter.ExactAll("-----BEGIN ", "PRIVATE KEY-----", "-----END "), re: regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |ED25519 )?PRIVATE KEY-----[\s\S]*?-----END (?:RSA |EC |DSA |ED25519 )?PRIVATE KEY-----`)},

	// Anthropic API keys: sk-ant-* (also covers sk-ant-oat for OAuth tokens)
	{name: "anthropic_key", filter: literalfilter.ExactAll("sk-ant-"), re: regexp.MustCompile(`sk-ant-[a-zA-Z0-9_-]{10,}`)},

	// OpenRouter (used by OpenCode multi-provider routing): sk-or-*. Ahead of
	// openai_key because that pattern's sk-… fallback below now accepts `-` and
	// `_` too and would otherwise swallow this one, relabelling an OpenRouter
	// key as an OpenAI key. Redaction is what matters, but the marker names the
	// provider an operator then goes and rotates.
	{name: "openrouter_key", filter: literalfilter.ExactAll("sk-or-"), re: regexp.MustCompile(`sk-or-[a-zA-Z0-9_-]{20,}`)},

	// OpenAI API keys: sk-proj-*, sk-svcacct-*, sk-{20+ chars}.
	//
	// The trailing fallback's character class includes `-` and `_` because the
	// sk- prefix is not OpenAI's alone: every OpenAI-compatible gateway an
	// operator can now point us at (LiteLLM, vLLM, an OpenRouter-style proxy)
	// mints its own sk-… key, and those routinely carry separators —
	// `sk-my_proxy-abc…` matched nothing at all under the alphanumeric-only
	// class and survived in logs only where the bearer_token or "apiKey":
	// patterns happened to cover the same text.
	{name: "openai_key", filter: literalfilter.ExactAll("sk-"), re: regexp.MustCompile(`sk-(?:proj|svcacct)-[a-zA-Z0-9_-]{10,}|sk-[a-zA-Z0-9_-]{20,}`)},

	// Google API keys: AIzaSy...
	{name: "google_key", filter: literalfilter.ExactAll("AIzaSy"), re: regexp.MustCompile(`AIzaSy[a-zA-Z0-9_-]{33}`)},

	// Cursor API keys: cur_* (added with the multi-CLI wave). Pre-fix
	// scrubber missed these — Cursor key leaked in agent stdout would
	// flow unscrubbed into chat UI + journal entries.
	{name: "cursor_key", filter: literalfilter.ExactAll("cur_"), re: regexp.MustCompile(`cur_[a-zA-Z0-9_-]{20,}`)},

	// Factory Droid API keys: fact_* / factory_* (per Factory CLI docs).
	{name: "factory_key", filter: literalfilter.ExactAny("fact_", "factory_"), re: regexp.MustCompile(`fact(?:ory)?_[a-zA-Z0-9_-]{20,}`)},

	// xAI / Grok keys: xai-*
	{name: "xai_key", filter: literalfilter.ExactAll("xai-"), re: regexp.MustCompile(`xai-[a-zA-Z0-9]{20,}`)},

	// Groq keys: gsk_*
	{name: "groq_key", filter: literalfilter.ExactAll("gsk_"), re: regexp.MustCompile(`gsk_[a-zA-Z0-9]{20,}`)},

	// GitHub tokens: ghp_, gho_, ghu_, ghs_, ghr_, github_pat_. A fine-grained
	// token has an underscore inside, so its body has its own character class.
	{name: "github_token", filter: literalfilter.ExactAny("ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"), re: regexp.MustCompile(`github_pat_[a-zA-Z0-9_]{10,}|gh[pousr]_[a-zA-Z0-9]{10,}`)},

	// GitLab personal access tokens: glpat-*
	{name: "gitlab_token", filter: literalfilter.ExactAll("glpat-"), re: regexp.MustCompile(`glpat-[a-zA-Z0-9_-]{20,}`)},

	// Slack tokens: xoxb-, xoxp-, xoxa-, xoxr-
	{name: "slack_token", filter: literalfilter.ExactAny("xoxb-", "xoxp-", "xoxa-", "xoxr-"), re: regexp.MustCompile(`xox[bpar]-[a-zA-Z0-9-]+`)},

	// AWS access key IDs: AKIA*
	{name: "aws_key", filter: literalfilter.ExactAll("AKIA"), re: regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},

	// Bearer tokens in Authorization headers. Matches JWT-shaped AND opaque
	// tokens (an authenticated local-model endpoint / LiteLLM proxy issues
	// opaque bearers, not JWTs — #974 S2). 12+ non-space chars after "Bearer".
	{name: "bearer_token", filter: literalfilter.FoldedAll("bearer"), re: regexp.MustCompile(`(?i)Bearer\s+\S{12,}`)},

	// Generic password/secret patterns in JSON or env var format.
	// Case-insensitive so camelCase `"apiKey":` (emitted into
	// OPENCODE_CONFIG_CONTENT by the local-model endpoint, #974 S2) is caught
	// alongside snake_case and SCREAMING_CASE variants.
	{name: "", filter: literalfilter.FoldedAny(`"password":`, `"secret":`, `"token":`, `"api_key":`, `"apikey":`, `"secret_key":`), re: regexp.MustCompile(`(?i)"(?:password|secret|token|api_key|apikey|secret_key)":\s*"[^"]+"`)},
	{name: "", filter: literalfilter.FoldedAny("password=", "secret=", "secret_key=", "api_key=", "apikey="), re: regexp.MustCompile(`(?i)(?:PASSWORD|SECRET|SECRET_KEY|API_KEY|APIKEY)=[^\s]{6,}`)},
}

// New creates a Scrubber with built-in patterns for common credential types.
// The built-in regexes are compiled once at package init (see builtinPatterns);
// New() only copies the slice, so it is cheap enough for the per-request keeper
// /execute path. The copy has its own backing array so a later AddPattern on
// this instance never mutates the shared built-in set.
func New() *Scrubber {
	return &Scrubber{
		patterns: append([]pattern(nil), builtinPatterns...),
	}
}

// AddPattern registers a custom credential pattern.
// Returns an error if the regex is invalid instead of panicking.
func (s *Scrubber) AddPattern(name, regex string) error {
	re, err := regexp.Compile(regex)
	if err != nil {
		return fmt.Errorf("invalid scrubber pattern %q: %w", name, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.patterns = append(s.patterns, pattern{
		name: name,
		re:   re,
	})
	return nil
}

// Scrub replaces all detected credential patterns with [REDACTED] markers.
//
// Input is normalised before pattern matching to defeat trivial obfuscation
// — zero-width characters (U+200B/C/D/FEFF, BOM) inside an otherwise-valid
// key form would otherwise let an attacker print "sk-ant-​abcd..." and slip
// past the regex char class. The normalised string is what's pattern-
// matched; the *output* is the normalised string with REDACTED markers
// substituted so we don't accidentally re-emit the embedded zero-width
// character downstream and re-create the bypass for the next sink.
//
// This is intentionally narrower than full Unicode normalisation —
// zero-width-only is enough to close the documented bypass without risk
// of mutating legitimate non-ASCII text in agent output.
func (s *Scrubber) Scrub(input string) string {
	if input == "" {
		return ""
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	result := stripZeroWidth(input)
	view := literalfilter.NewView(result)
	for _, p := range s.patterns {
		if !view.MayMatch(p.filter) {
			continue
		}
		replacement := "[REDACTED]"
		if p.name != "" {
			replacement = "[REDACTED:" + p.name + "]"
		}

		if p.name == "" {
			// Generic patterns need special handling to preserve the key name
			result = s.scrubGeneric(result, p.re)
		} else {
			result = p.re.ReplaceAllString(result, replacement)
		}
		view = literalfilter.NewView(result)
	}
	return result
}

// zeroWidthRunes is the small, fixed set of invisible characters we strip
// before pattern matching. These are documented-as-zero-width in Unicode
// and have no semantic meaning in key/token contexts — anything else
// (BiDi marks, NBSP, etc.) is left alone to avoid unintended behaviour.
var zeroWidthRunes = map[rune]struct{}{
	'\u200B': {}, // ZERO WIDTH SPACE
	'\u200C': {}, // ZERO WIDTH NON-JOINER
	'\u200D': {}, // ZERO WIDTH JOINER
	'\u2060': {}, // WORD JOINER
	'\uFEFF': {}, // ZERO WIDTH NO-BREAK SPACE / BOM
}

func stripZeroWidth(s string) string {
	// Fast path: nothing to strip.
	hasZW := false
	for _, r := range s {
		if _, ok := zeroWidthRunes[r]; ok {
			hasZW = true
			break
		}
	}
	if !hasZW {
		return s
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if _, skip := zeroWidthRunes[r]; skip {
			continue
		}
		out = append(out, r)
	}
	return string(out)
}

var (
	// Case-insensitive to preserve the key of camelCase secrets like
	// `"apiKey":` (kept in sync with the generic patterns in New(), #974 S2).
	jsonKVRe = regexp.MustCompile(`(?i)^("(?:password|secret|token|api_key|apikey|secret_key)":\s*)"[^"]+"$`)
	envKVRe  = regexp.MustCompile(`(?i)^((?:PASSWORD|SECRET|SECRET_KEY|API_KEY|APIKEY)=)`)
)

// scrubGeneric handles patterns like "password": "value" -> "password": "[REDACTED]"
// and PASSWORD=value -> PASSWORD=[REDACTED].
//
// NOTE: The `re` parameter is used for match detection, but the replacement logic
// uses the package-level jsonKVRe/envKVRe regexes for submatch extraction. These
// must stay in sync with the generic patterns registered in New(). This coupling
// is intentional: the detection patterns are broad, while the replacement patterns
// capture the key name to preserve it in the redacted output.
func (s *Scrubber) scrubGeneric(input string, re *regexp.Regexp) string {
	return re.ReplaceAllStringFunc(input, func(match string) string {
		if m := jsonKVRe.FindStringSubmatch(match); len(m) > 1 {
			return m[1] + `"[REDACTED]"`
		}
		if m := envKVRe.FindStringSubmatch(match); len(m) > 1 {
			return m[1] + "[REDACTED]"
		}
		return "[REDACTED]"
	})
}

// matchBounds returns the [start,end) byte ranges of every pattern match found
// in input, across all registered patterns. It is used by StreamScrubber to
// avoid cutting an emit boundary through a complete credential match. Matching
// is done on the raw input (not zero-width-stripped) since callers only need
// boundary positions, not the redacted form.
func (s *Scrubber) matchBounds(input string) [][2]int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out [][2]int
	view := literalfilter.NewView(input)
	for _, p := range s.patterns {
		if !view.MayMatch(p.filter) {
			continue
		}
		for _, loc := range p.re.FindAllStringIndex(input, -1) {
			out = append(out, [2]int{loc[0], loc[1]})
		}
	}
	return out
}

// ContainsSecret returns true if the input contains any known credential pattern.
// Like Scrub, this matches against the zero-width-stripped form so the
// detector and the redactor agree on whether a string is sensitive.
func (s *Scrubber) ContainsSecret(input string) bool {
	if input == "" {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	normalized := stripZeroWidth(input)
	view := literalfilter.NewView(normalized)
	for _, p := range s.patterns {
		if !view.MayMatch(p.filter) {
			continue
		}
		if p.re.MatchString(normalized) {
			return true
		}
	}
	return false
}
