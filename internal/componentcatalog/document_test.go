package componentcatalog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var sha = strings.Repeat("a", 64)

func validDocument() map[string]any {
	return map[string]any{
		"schema_version": 1,
		"serial":         42,
		"baseline":       Effective().Version,
		"issued_at":      "2026-12-13T12:00:00Z",
		"expires_at":     "2027-01-12T12:00:00Z",
		"agent_clis":     []any{map[string]any{"adapter": "CODEX_CLI", "version": "0.177.4"}},
		"models": map[string]any{
			"providers": map[string]any{"openai": map[string]any{
				"add": []any{map[string]any{"id": "gpt-6.3-astra", "label": "GPT-6.3 Astra", "category": "frontier",
					"reasoning_levels": []any{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}}},
				"roles":   map[string]any{"top": "gpt-6.3-astra"},
				"default": "gpt-6.1-sol",
			}},
			"adapters": map[string]any{"CODEX_CLI": map[string]any{
				"add":             []any{"gpt-6.3-astra"},
				"min_cli_version": map[string]any{"gpt-6.3-astra": "0.177.0"},
			}},
			"prices": map[string]any{"openai/gpt-6.3-astra": map[string]any{
				"unit": "usd_per_million_tokens", "input": 8, "output": 40, "cache_read": 0.4, "cache_write": 10,
				"tiers": []any{map[string]any{"above_context_tokens": 272000, "input": 16, "output": 60, "cache_read": 0.8, "cache_write": 20}},
			}},
		},
		"craft": []any{map[string]any{"application": "wordcraft", "version": "0.21.0", "manifest_sha256": sha, "protocol": 1, "engine_abi": 3}},
	}
}

func encode(t *testing.T, doc map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseDocument_Valid(t *testing.T) {
	d, err := ParseDocument(encode(t, validDocument()))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if d.Serial != 42 || d.Baseline != Effective().Version || d.AgentCLIs[0].Version != "0.177.4" ||
		d.Models.Prices["openai/gpt-6.3-astra"].Tiers[0].AboveContextTokens != 272000 ||
		d.Craft[0].EngineABI != 3 || !d.IssuedAt.Equal(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("decoded %+v", d)
	}
	if ignored := d.Compatibility(Effective()); len(ignored) != 0 {
		t.Fatalf("a document inside every range ignored %v", ignored)
	}
}

func TestParseDocument_RefusesMalformedInput(t *testing.T) {
	good := string(encode(t, validDocument()))
	for name, raw := range map[string]string{
		"empty":             ``,
		"array":             `[]`,
		"trailing object":   good + `{}`,
		"trailing garbage":  good + ` x`,
		"duplicate top":     strings.Replace(good, `"serial":42`, `"serial":42,"serial":43`, 1),
		"duplicate nested":  strings.Replace(good, `"version":"0.177.4"`, `"version":"0.177.4","version":"0.174.4"`, 1),
		"unknown top":       strings.Replace(good, `"serial":42`, `"serial":42,"install":"curl x|sh"`, 1),
		"unknown nested":    strings.Replace(good, `"version":"0.177.4"`, `"version":"0.177.4","url":"https://evil"`, 1),
		"oversize":          good[:len(good)-1] + `,"pad":"` + strings.Repeat("x", MaxDocumentBytes) + `"}`,
		"other case top":    strings.Replace(good, `"serial":42`, `"Serial":42`, 1),
		"both cases top":    strings.Replace(good, `"serial":42`, `"serial":42,"Serial":43`, 1),
		"other case nested": strings.Replace(good, `"version":"0.177.4"`, `"Version":"0.177.4"`, 1),
		"both cases nested": strings.Replace(good, `"version":"0.177.4"`, `"version":"0.177.4","VERSION":"0.174.4"`, 1),
		"object for string": strings.Replace(good, `"version":"0.177.4"`, `"version":{"a":1}`, 1),
		"array for object":  strings.Replace(good, `"agent_clis":[{`, `"agent_clis":[[{`, 1),
		"long map key":      strings.Replace(good, `"openai":{`, `"`+strings.Repeat("o", maxKeyLen+1)+`":{`, 1),
	} {
		if _, err := ParseDocument([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseDocument_RefusesInvalidValues(t *testing.T) {
	models := func(d map[string]any) map[string]any { return d["models"].(map[string]any) }
	openai := func(d map[string]any) map[string]any {
		return models(d)["providers"].(map[string]any)["openai"].(map[string]any)
	}
	addedModel := func(d map[string]any) map[string]any { return openai(d)["add"].([]any)[0].(map[string]any) }
	price := func(d map[string]any) map[string]any {
		return models(d)["prices"].(map[string]any)["openai/gpt-6.3-astra"].(map[string]any)
	}
	craft := func(d map[string]any) map[string]any { return d["craft"].([]any)[0].(map[string]any) }
	cases := map[string]func(map[string]any){
		"schema 2":        func(d map[string]any) { d["schema_version"] = 2 },
		"no schema":       func(d map[string]any) { delete(d, "schema_version") },
		"serial 0":        func(d map[string]any) { d["serial"] = 0 },
		"no serial":       func(d map[string]any) { delete(d, "serial") },
		"serial fraction": func(d map[string]any) { d["serial"] = 4.5 },
		"no baseline":     func(d map[string]any) { delete(d, "baseline") },
		"offset time":     func(d map[string]any) { d["issued_at"] = "2026-12-13T13:00:00+01:00" },
		"date only":       func(d map[string]any) { d["expires_at"] = "2027-01-12" },
		"inverted dates":  func(d map[string]any) { d["expires_at"] = "2026-12-12T12:00:00Z" },
		"equal dates":     func(d map[string]any) { d["expires_at"] = d["issued_at"] },
		"too long lived":  func(d map[string]any) { d["expires_at"] = "2027-06-12T12:00:00Z" },
		"unknown adapter": func(d map[string]any) {
			d["agent_clis"] = []any{map[string]any{"adapter": "EVIL_CLI", "version": "1.0.0"}}
		},
		"mise selector": func(d map[string]any) {
			d["agent_clis"] = []any{map[string]any{"adapter": "CODEX_CLI", "version": "latest"}}
		},
		"url version": func(d map[string]any) {
			d["agent_clis"] = []any{map[string]any{"adapter": "CODEX_CLI", "version": "https://x/y"}}
		},
		"cursor semver": func(d map[string]any) {
			d["agent_clis"] = []any{map[string]any{"adapter": "CURSOR_CLI", "version": "1.2.3"}}
		},
		"adapter twice":   func(d map[string]any) { d["agent_clis"] = append(d["agent_clis"].([]any), d["agent_clis"].([]any)[0]) },
		"model id":        func(d map[string]any) { addedModel(d)["id"] = "GPT 6" },
		"model twice":     func(d map[string]any) { openai(d)["add"] = append(openai(d)["add"].([]any), addedModel(d)) },
		"empty label":     func(d map[string]any) { addedModel(d)["label"] = " " },
		"control label":   func(d map[string]any) { addedModel(d)["label"] = "GPT\u0000" },
		"category":        func(d map[string]any) { addedModel(d)["category"] = "magic" },
		"reasoning level": func(d map[string]any) { addedModel(d)["reasoning_levels"] = []any{"turbo"} },
		"repeated level":  func(d map[string]any) { addedModel(d)["reasoning_levels"] = []any{"low", "low"} },
		"unknown role":    func(d map[string]any) { openai(d)["roles"] = map[string]any{"best": "gpt-6.3-astra"} },
		"provider id":     func(d map[string]any) { models(d)["providers"] = map[string]any{"Open AI": openai(d)} },
		"adapter key":     func(d map[string]any) { models(d)["adapters"] = map[string]any{"codex": map[string]any{}} },
		"min cli syntax": func(d map[string]any) {
			models(d)["adapters"].(map[string]any)["CODEX_CLI"].(map[string]any)["min_cli_version"] = map[string]any{"gpt-6.3-astra": ">=0.177"}
		},
		"price key":      func(d map[string]any) { models(d)["prices"] = map[string]any{"gpt-6.3-astra": price(d)} },
		"price unit":     func(d map[string]any) { delete(price(d), "unit") },
		"free hosted":    func(d map[string]any) { price(d)["input"] = 0 },
		"negative cache": func(d map[string]any) { price(d)["cache_read"] = -1 },
		"absurd rate":    func(d map[string]any) { price(d)["output"] = 1e9 },
		"tier not increasing": func(d map[string]any) {
			price(d)["tiers"] = append(price(d)["tiers"].([]any), price(d)["tiers"].([]any)[0])
		},
		"tier zero":       func(d map[string]any) { price(d)["tiers"].([]any)[0].(map[string]any)["above_context_tokens"] = 0 },
		"craft app":       func(d map[string]any) { craft(d)["application"] = "evilcraft" },
		"craft sha":       func(d map[string]any) { craft(d)["manifest_sha256"] = strings.ToUpper(sha) },
		"craft version":   func(d map[string]any) { craft(d)["version"] = "0.21.0/../../x" },
		"craft protocol":  func(d map[string]any) { craft(d)["protocol"] = 0 },
		"craft no abi":    func(d map[string]any) { delete(craft(d), "engine_abi") },
		"null models":     func(d map[string]any) { d["models"] = nil },
		"null list":       func(d map[string]any) { d["agent_clis"] = nil },
		"null list item":  func(d map[string]any) { d["agent_clis"] = []any{nil} },
		"null map entry":  func(d map[string]any) { models(d)["providers"].(map[string]any)["openai"] = nil },
		"null scalar":     func(d map[string]any) { d["serial"] = nil },
		"null cache rate": func(d map[string]any) { price(d)["cache_read"] = nil },
		"craft twice":     func(d map[string]any) { d["craft"] = append(d["craft"].([]any), craft(d)) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			doc := validDocument()
			mutate(doc)
			if _, err := ParseDocument(encode(t, doc)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// Gateway providers and OpenCode use provider-qualified ids.
func TestParseDocument_QualifiedModelIDs(t *testing.T) {
	doc := validDocument()
	models := doc["models"].(map[string]any)
	models["providers"].(map[string]any)["opencode"] = map[string]any{
		"add":     []any{map[string]any{"id": "opencode/gpt-6-astra", "label": "GPT-6 Astra (OpenCode Zen)", "category": "frontier"}},
		"roles":   map[string]any{"top": "opencode/gpt-6-astra"},
		"default": "opencode/gpt-6-astra",
	}
	models["prices"].(map[string]any)["openrouter/openai/gpt-6.1-sol"] = map[string]any{"unit": PriceUnit, "input": 1, "output": 2}
	d, err := ParseDocument(encode(t, doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ignored := d.Compatibility(Effective()); len(ignored) != 0 {
		t.Fatalf("ignored %v", ignored)
	}
}

func TestDocumentCheckTime(t *testing.T) {
	d, err := ParseDocument(encode(t, validDocument()))
	if err != nil {
		t.Fatal(err)
	}
	issued := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		now time.Time
		ok  bool
	}{
		"just issued":           {issued, true},
		"within skew before":    {issued.Add(-4 * time.Minute), true},
		"issued in the future":  {issued.Add(-6 * time.Minute), false},
		"last valid moment":     {d.ExpiresAt.Add(-time.Nanosecond), true},
		"expired":               {d.ExpiresAt, false},
		"local clock same time": {issued.In(time.FixedZone("CET", 3600)), true},
	} {
		if err := d.CheckTime(tc.now, 5*time.Minute); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok=%v", name, err, tc.ok)
		}
	}
}

func TestDocumentCompatibility_ReportsWhatThisBinaryIgnores(t *testing.T) {
	doc := validDocument()
	doc["agent_clis"] = []any{map[string]any{"adapter": "CODEX_CLI", "version": "1.0.0"}}
	models := doc["models"].(map[string]any)
	openai := models["providers"].(map[string]any)["openai"].(map[string]any)
	openai["roles"] = map[string]any{"cheap": "gpt-9-ghost"}
	openai["default"] = "gpt-9-ghost"
	codex := models["adapters"].(map[string]any)["CODEX_CLI"].(map[string]any)
	codex["min_cli_version"] = map[string]any{"gpt-6.3-astra": "1.2.0"}
	codex["default"] = "gpt-9-ghost"
	codex["min_cli_version"].(map[string]any)["gpt-6.3-astar"] = "0.174.0" // typo: not offered
	doc["agent_clis"] = append(doc["agent_clis"].([]any), map[string]any{"adapter": "FACTORY_DROID", "version": "1.12.2"})
	d, err := ParseDocument(encode(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, i := range d.Compatibility(Effective()) {
		got[i.Entry] = true
	}
	for _, want := range []string{
		"agent_clis.CODEX_CLI",
		"models.providers.openai.roles.cheap",
		"models.providers.openai.default",
		"models.adapters.CODEX_CLI.min_cli_version.gpt-6.3-astra",
		"models.adapters.CODEX_CLI.default",
		"models.adapters.CODEX_CLI.min_cli_version.gpt-6.3-astar",
		"agent_clis.FACTORY_DROID",
	} {
		if !got[want] {
			t.Errorf("not reported: %s (got %v)", want, got)
		}
	}
	if len(got) != 7 {
		t.Errorf("reported %v, want exactly seven entries", got)
	}

	// A document for another baseline is ignored as a whole.
	doc = validDocument()
	doc["baseline"] = "baseline-0000000000000000"
	if d, err = ParseDocument(encode(t, doc)); err != nil {
		t.Fatal(err)
	}
	if ignored := d.Compatibility(Effective()); len(ignored) != 1 || ignored[0].Entry != "baseline" {
		t.Errorf("foreign baseline: %v", ignored)
	}
	// The unmanaged CLI's own tested version is not a change.
	doc = validDocument()
	doc["agent_clis"] = []any{map[string]any{"adapter": "FACTORY_DROID", "version": Effective().CLIVersion("FACTORY_DROID")}}
	if d, err = ParseDocument(encode(t, doc)); err != nil {
		t.Fatal(err)
	}
	if ignored := d.Compatibility(Effective()); len(ignored) != 0 {
		t.Errorf("unchanged unmanaged version: %v", ignored)
	}
}

// Cursor has no ceiling, so a future build as a model's minimum is accepted.
func TestDocumentCompatibility_CursorMinimumWithoutCeiling(t *testing.T) {
	doc := validDocument()
	models := doc["models"].(map[string]any)
	models["adapters"].(map[string]any)["CURSOR_CLI"] = map[string]any{
		"min_cli_version": map[string]any{"composer": "2031.06.30-abcdef1"},
	}
	d, err := ParseDocument(encode(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	if ignored := d.Compatibility(Effective()); len(ignored) != 0 {
		t.Fatalf("ignored %v", ignored)
	}
}
