package componentcatalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/crewship-ai/crewship/internal/craftassets"
)

// The catalog document is the future signed overlay on a named baseline
// (docs/prd/component-catalog.md, "Decisions after review"). Phase 1 only
// parses and validates it; nothing applies one yet.

// DocumentSchemaVersion is the one document schema this binary reads.
const DocumentSchemaVersion = 1

const (
	// MaxDocumentBytes bounds a document before it is decoded.
	MaxDocumentBytes = 1 << 20
	// MaxLifetime is the longest a document may be valid for.
	MaxLifetime = 90 * 24 * time.Hour
	// PriceUnit is the only rate unit a document may use.
	PriceUnit = "usd_per_million_tokens"

	maxListLen   = 1000
	maxRate      = 10000.0
	maxSerial    = 1 << 53
	maxLabelLen  = 120
	maxProtocol  = 1000
	maxTierLimit = 1 << 31
)

// Document is a parsed and validated catalog document.
type Document struct {
	SchemaVersion int `json:"schema_version"`
	// Serial orders documents of one channel; a higher one supersedes.
	Serial int64 `json:"serial"`
	// Baseline names the compiled baseline the document is an overlay on.
	Baseline string `json:"baseline"`
	// IssuedAt and ExpiresAt are UTC RFC 3339 times ending in "Z".
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`

	AgentCLIs []DocumentCLI   `json:"agent_clis"`
	Models    *DocumentModels `json:"models"`
	Craft     []DocumentCraft `json:"craft"`
}

// DocumentCLI selects a version for one adapter. It carries no install
// recipe, source or option: those stay in the binary.
type DocumentCLI struct {
	Adapter string `json:"adapter"`
	Version string `json:"version"`
}

// DocumentModels adds models, roles, defaults and prices.
type DocumentModels struct {
	Providers map[string]DocumentProvider      `json:"providers"`
	Adapters  map[string]DocumentAdapterModels `json:"adapters"`
	Prices    map[string]DocumentPrice         `json:"prices"`
}

// DocumentProvider adds curated models and sets roles and the default.
type DocumentProvider struct {
	Add     []DocumentModel   `json:"add"`
	Roles   map[string]string `json:"roles"`
	Default string            `json:"default"`
}

// DocumentModel is one added curated model.
type DocumentModel struct {
	ID              string   `json:"id"`
	Label           string   `json:"label"`
	Category        string   `json:"category"`
	ReasoningLevels []string `json:"reasoning_levels"`
}

// DocumentAdapterModels adds models to an adapter's picker, optionally with
// the minimum CLI version each one needs.
type DocumentAdapterModels struct {
	Add           []string          `json:"add"`
	Default       string            `json:"default"`
	MinCLIVersion map[string]string `json:"min_cli_version"`
}

// DocumentPrice is a full rate card: base rates, context tiers and the unit.
// An absent cache rate mirrors the input rate of the same tier, as in the
// models.dev snapshot.
type DocumentPrice struct {
	Unit       string              `json:"unit"`
	Input      float64             `json:"input"`
	Output     float64             `json:"output"`
	CacheRead  *float64            `json:"cache_read"`
	CacheWrite *float64            `json:"cache_write"`
	Tiers      []DocumentPriceTier `json:"tiers"`
}

// DocumentPriceTier replaces the base rates above a prompt size.
type DocumentPriceTier struct {
	AboveContextTokens int64    `json:"above_context_tokens"`
	Input              float64  `json:"input"`
	Output             float64  `json:"output"`
	CacheRead          *float64 `json:"cache_read"`
	CacheWrite         *float64 `json:"cache_write"`
}

// DocumentCraft pins one Craft package and the protocol and engine ABI it
// needs.
type DocumentCraft struct {
	Application    string `json:"application"`
	Version        string `json:"version"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Protocol       int    `json:"protocol"`
	EngineABI      int    `json:"engine_abi"`
}

var (
	baselinePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]{0,63}$`)
	providerPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	// Model ids may be provider-qualified: the gateway providers (opencode,
	// opencode_go, zai_coding_plan) and OpenCode's picker use
	// "opencode/gpt-6-astra", OpenRouter rows nest one level more.
	modelIDPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}(/[a-z0-9][a-z0-9._:-]{0,127}){0,2}$`)
	adapterKeyPattern   = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,31}$`)
	craftVersionPattern = regexp.MustCompile(`^[0-9A-Za-z.+_-]{1,64}$`)
	sha256Pattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	utcPattern          = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)

	categories      = set("frontier", "fast", "legacy", "reasoning", "cheap", "local")
	reasoningLevels = set("none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "persistent")
	roleNames       = set(string(ModelRoleCheap), string(ModelRoleDefault), string(ModelRoleTop))
)

func set(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, i := range items {
		m[i] = true
	}
	return m
}

// ParseDocument decodes a catalog document strictly: it refuses oversize
// input, duplicate object keys, unknown fields, trailing data and every value
// outside the limits below. It checks the document on its own; Compatibility
// checks it against a baseline and CheckTime against a clock.
func ParseDocument(raw []byte) (*Document, error) {
	if len(raw) > MaxDocumentBytes {
		return nil, fmt.Errorf("catalog document is %d bytes, more than %d", len(raw), MaxDocumentBytes)
	}
	if err := checkJSONShape(raw, reflect.TypeOf(documentWire{})); err != nil {
		return nil, err
	}
	var wire documentWire
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return nil, fmt.Errorf("catalog document: %w", err)
	}
	if wire.SchemaVersion == nil || *wire.SchemaVersion != DocumentSchemaVersion {
		return nil, fmt.Errorf("catalog document: schema_version must be %d", DocumentSchemaVersion)
	}
	if wire.Serial == nil || *wire.Serial < 1 || *wire.Serial > maxSerial {
		return nil, fmt.Errorf("catalog document: serial must be between 1 and %d", int64(maxSerial))
	}
	if !baselinePattern.MatchString(wire.Baseline) {
		return nil, fmt.Errorf("catalog document: baseline %q is not a baseline name", wire.Baseline)
	}
	issued, err := parseUTC("issued_at", wire.IssuedAt)
	if err != nil {
		return nil, err
	}
	expires, err := parseUTC("expires_at", wire.ExpiresAt)
	if err != nil {
		return nil, err
	}
	if !expires.After(issued) {
		return nil, fmt.Errorf("catalog document: expires_at is not after issued_at")
	}
	if expires.Sub(issued) > MaxLifetime {
		return nil, fmt.Errorf("catalog document: valid for %s, more than %s", expires.Sub(issued), MaxLifetime)
	}
	d := &Document{
		SchemaVersion: *wire.SchemaVersion, Serial: *wire.Serial, Baseline: wire.Baseline,
		IssuedAt: issued, ExpiresAt: expires,
		AgentCLIs: wire.AgentCLIs, Models: wire.Models, Craft: wire.Craft,
	}
	var errs []error
	errs = append(errs, validateDocumentCLIs(d.AgentCLIs)...)
	if d.Models != nil {
		errs = append(errs, validateDocumentModels(d.Models)...)
	}
	errs = append(errs, validateDocumentCraft(d.Craft)...)
	if len(errs) > 0 {
		return nil, fmt.Errorf("catalog document: %w", errors.Join(errs...))
	}
	return d, nil
}

// documentWire is the document as it travels. Times stay strings until
// parseUTC has checked their form.
type documentWire struct {
	SchemaVersion *int            `json:"schema_version"`
	Serial        *int64          `json:"serial"`
	Baseline      string          `json:"baseline"`
	IssuedAt      string          `json:"issued_at"`
	ExpiresAt     string          `json:"expires_at"`
	AgentCLIs     []DocumentCLI   `json:"agent_clis"`
	Models        *DocumentModels `json:"models"`
	Craft         []DocumentCraft `json:"craft"`
}

const (
	// maxDepth bounds nesting; the schema itself is five levels deep.
	maxDepth = 8
	// maxKeyLen bounds an object key before it is compared or reported.
	maxKeyLen = 256
)

// checkJSONShape walks the raw tokens once against the schema type t:
// exactly one top-level object, struct fields named exactly as their JSON
// tags (encoding/json alone would also accept "Serial" for "serial"), no
// duplicate key in any object, values of the expected kind, bounded depth and
// key length, and nothing after the document.
func checkJSONShape(raw []byte, t reflect.Type) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := walkValue(dec, t, 0); err != nil {
		return fmt.Errorf("catalog document: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("catalog document: data after the document")
	}
	return nil
}

func jsonFields(t reflect.Type) map[string]reflect.Type {
	fields := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			fields[name] = f.Type
		}
	}
	return fields
}

func walkValue(dec *json.Decoder, t reflect.Type, depth int) error {
	if depth > maxDepth {
		return fmt.Errorf("nested more than %d levels", maxDepth)
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		// encoding/json would read null as the zero value: an empty provider,
		// a missing list. Leaving a field out is the one way to omit it.
		return fmt.Errorf("null is not allowed; leave the field out instead")
	}
	delim, isDelim := tok.(json.Delim)
	switch t.Kind() {
	case reflect.Struct:
		if !isDelim || delim != '{' {
			return fmt.Errorf("expected an object")
		}
		fields := jsonFields(t)
		seen := map[string]bool{}
		for dec.More() {
			key, err := objectKey(dec)
			if err != nil {
				return err
			}
			ft, ok := fields[key]
			if !ok {
				return fmt.Errorf("unknown field %q", key)
			}
			if seen[key] {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[key] = true
			if err := walkValue(dec, ft, depth+1); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
		_, err = dec.Token()
		return err
	case reflect.Map:
		if !isDelim || delim != '{' {
			return fmt.Errorf("expected an object")
		}
		seen := map[string]bool{}
		for dec.More() {
			key, err := objectKey(dec)
			if err != nil {
				return err
			}
			if seen[key] {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[key] = true
			if err := walkValue(dec, t.Elem(), depth+1); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
		_, err = dec.Token()
		return err
	case reflect.Slice:
		if !isDelim || delim != '[' {
			return fmt.Errorf("expected an array")
		}
		for i := 0; dec.More(); i++ {
			if err := walkValue(dec, t.Elem(), depth+1); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
		_, err = dec.Token()
		return err
	default:
		if isDelim {
			return fmt.Errorf("expected a %s, got %s", t.Kind(), delim)
		}
		return nil // scalar kinds are checked by the typed decode
	}
}

func objectKey(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	key, _ := tok.(string)
	if len(key) > maxKeyLen {
		return "", fmt.Errorf("object key longer than %d bytes", maxKeyLen)
	}
	return key, nil
}

func parseUTC(field, v string) (time.Time, error) {
	if !utcPattern.MatchString(v) {
		return time.Time{}, fmt.Errorf("catalog document: %s %q is not a UTC time like 2026-12-13T12:00:00Z", field, v)
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("catalog document: %s %q: %w", field, v, err)
	}
	return t.UTC(), nil
}

func validLabel(s string) bool {
	if strings.TrimSpace(s) == "" || len(s) > maxLabelLen {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func validateDocumentCLIs(clis []DocumentCLI) []error {
	var errs []error
	if len(clis) > maxListLen {
		return []error{fmt.Errorf("agent_clis has %d entries, more than %d", len(clis), maxListLen)}
	}
	seen := map[string]bool{}
	for i, c := range clis {
		base, ok := baselineCLIFor(c.Adapter)
		if !ok {
			errs = append(errs, fmt.Errorf("agent_clis[%d]: unknown adapter %q", i, c.Adapter))
			continue
		}
		if seen[c.Adapter] {
			errs = append(errs, fmt.Errorf("agent_clis[%d]: adapter %s listed twice", i, c.Adapter))
		}
		seen[c.Adapter] = true
		if err := ValidVersion(base.Scheme, c.Version); err != nil {
			errs = append(errs, fmt.Errorf("agent_clis[%d] %s: %w", i, c.Adapter, err))
		}
	}
	return errs
}

func baselineCLIFor(adapter string) (CLI, bool) {
	for _, c := range baselineCLIs {
		if c.Adapter == adapter {
			return c, true
		}
	}
	return CLI{}, false
}

func validateDocumentModels(m *DocumentModels) []error {
	var errs []error
	if len(m.Providers) > maxListLen || len(m.Adapters) > maxListLen || len(m.Prices) > maxListLen {
		return []error{fmt.Errorf("models has more than %d providers, adapters or prices", maxListLen)}
	}
	for _, key := range sortedKeys(m.Providers) {
		p := m.Providers[key]
		where := "models.providers." + key
		if !providerPattern.MatchString(key) {
			errs = append(errs, fmt.Errorf("%s: invalid provider id", where))
		}
		if len(p.Add) > maxListLen {
			errs = append(errs, fmt.Errorf("%s: more than %d models", where, maxListLen))
			continue
		}
		ids := map[string]bool{}
		for i, model := range p.Add {
			at := fmt.Sprintf("%s.add[%d]", where, i)
			if !modelIDPattern.MatchString(model.ID) {
				errs = append(errs, fmt.Errorf("%s: invalid model id %q", at, model.ID))
			} else if ids[model.ID] {
				errs = append(errs, fmt.Errorf("%s: model %q added twice", at, model.ID))
			}
			ids[model.ID] = true
			if !validLabel(model.Label) {
				errs = append(errs, fmt.Errorf("%s: label must be 1 to %d printable characters", at, maxLabelLen))
			}
			if !categories[model.Category] {
				errs = append(errs, fmt.Errorf("%s: unknown category %q", at, model.Category))
			}
			levels := map[string]bool{}
			for _, l := range model.ReasoningLevels {
				if !reasoningLevels[l] || levels[l] {
					errs = append(errs, fmt.Errorf("%s: invalid or repeated reasoning level %q", at, l))
				}
				levels[l] = true
			}
		}
		for _, role := range sortedKeys(p.Roles) {
			if !roleNames[role] {
				errs = append(errs, fmt.Errorf("%s.roles: unknown role %q", where, role))
			}
			if !modelIDPattern.MatchString(p.Roles[role]) {
				errs = append(errs, fmt.Errorf("%s.roles.%s: invalid model id %q", where, role, p.Roles[role]))
			}
		}
		if p.Default != "" && !modelIDPattern.MatchString(p.Default) {
			errs = append(errs, fmt.Errorf("%s: invalid default model id %q", where, p.Default))
		}
	}
	for _, key := range sortedKeys(m.Adapters) {
		a := m.Adapters[key]
		where := "models.adapters." + key
		base, known := baselineCLIFor(key)
		if !adapterKeyPattern.MatchString(key) || !known {
			errs = append(errs, fmt.Errorf("%s: unknown adapter", where))
			continue
		}
		added := map[string]bool{}
		for i, id := range a.Add {
			if !modelIDPattern.MatchString(id) || added[id] {
				errs = append(errs, fmt.Errorf("%s.add[%d]: invalid or repeated model id %q", where, i, id))
			}
			added[id] = true
		}
		if a.Default != "" && !modelIDPattern.MatchString(a.Default) {
			errs = append(errs, fmt.Errorf("%s: invalid default model id %q", where, a.Default))
		}
		for _, id := range sortedKeys(a.MinCLIVersion) {
			if !modelIDPattern.MatchString(id) {
				errs = append(errs, fmt.Errorf("%s.min_cli_version: invalid model id %q", where, id))
			}
			if err := ValidVersion(base.Scheme, a.MinCLIVersion[id]); err != nil {
				errs = append(errs, fmt.Errorf("%s.min_cli_version.%s: %w", where, id, err))
			}
		}
	}
	for _, key := range sortedKeys(m.Prices) {
		errs = append(errs, validateDocumentPrice("models.prices."+key, key, m.Prices[key])...)
	}
	return errs
}

func validateDocumentPrice(where, key string, p DocumentPrice) []error {
	var errs []error
	provider, model, ok := strings.Cut(key, "/")
	if !ok || !providerPattern.MatchString(provider) || !modelIDPattern.MatchString(model) {
		errs = append(errs, fmt.Errorf("%s: key is not <provider>/<model>", where))
	}
	if p.Unit != PriceUnit {
		errs = append(errs, fmt.Errorf("%s: unit must be %q", where, PriceUnit))
	}
	rates := func(at string, in, out float64, cacheRead, cacheWrite *float64) {
		// A hosted model is never free in a catalog: free is a claim only the
		// hand-written table makes, for local models.
		for _, r := range []struct {
			name string
			v    float64
		}{{"input", in}, {"output", out}} {
			if math.IsNaN(r.v) || r.v <= 0 || r.v > maxRate {
				errs = append(errs, fmt.Errorf("%s: %s rate must be above 0 and at most %v", at, r.name, maxRate))
			}
		}
		for _, r := range []struct {
			name string
			v    *float64
		}{{"cache_read", cacheRead}, {"cache_write", cacheWrite}} {
			if r.v != nil && (math.IsNaN(*r.v) || *r.v < 0 || *r.v > maxRate) {
				errs = append(errs, fmt.Errorf("%s: %s rate must be between 0 and %v", at, r.name, maxRate))
			}
		}
	}
	rates(where, p.Input, p.Output, p.CacheRead, p.CacheWrite)
	if len(p.Tiers) > 16 {
		errs = append(errs, fmt.Errorf("%s: more than 16 tiers", where))
	}
	var last int64
	for i, t := range p.Tiers {
		at := fmt.Sprintf("%s.tiers[%d]", where, i)
		if t.AboveContextTokens <= last || t.AboveContextTokens > maxTierLimit {
			errs = append(errs, fmt.Errorf("%s: above_context_tokens must increase and stay at most %d", at, int64(maxTierLimit)))
		}
		last = t.AboveContextTokens
		rates(at, t.Input, t.Output, t.CacheRead, t.CacheWrite)
	}
	return errs
}

func validateDocumentCraft(craft []DocumentCraft) []error {
	var errs []error
	if len(craft) > maxListLen {
		return []error{fmt.Errorf("craft has more than %d entries", maxListLen)}
	}
	apps := set(craftassets.Applications...)
	seen := map[string]bool{}
	for i, c := range craft {
		at := fmt.Sprintf("craft[%d]", i)
		if !apps[c.Application] {
			errs = append(errs, fmt.Errorf("%s: unknown application %q", at, c.Application))
		} else if seen[c.Application] {
			errs = append(errs, fmt.Errorf("%s: application %s listed twice", at, c.Application))
		}
		seen[c.Application] = true
		if !craftVersionPattern.MatchString(c.Version) {
			errs = append(errs, fmt.Errorf("%s: invalid version %q", at, c.Version))
		}
		if !sha256Pattern.MatchString(c.ManifestSHA256) {
			errs = append(errs, fmt.Errorf("%s: manifest_sha256 is not a lowercase SHA-256", at))
		}
		if c.Protocol < 1 || c.Protocol > maxProtocol || c.EngineABI < 1 || c.EngineABI > maxProtocol {
			errs = append(errs, fmt.Errorf("%s: protocol and engine_abi must be between 1 and %d", at, maxProtocol))
		}
	}
	return errs
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// CheckTime reports whether the document may be used at now: issued no later
// than now plus skew, and not yet expired.
func (d *Document) CheckTime(now time.Time, skew time.Duration) error {
	now = now.UTC()
	if d.IssuedAt.After(now.Add(skew)) {
		return fmt.Errorf("catalog document %d is issued in the future (%s)", d.Serial, d.IssuedAt.Format(time.RFC3339))
	}
	if !now.Before(d.ExpiresAt) {
		return fmt.Errorf("catalog document %d expired at %s", d.Serial, d.ExpiresAt.Format(time.RFC3339))
	}
	return nil
}

// Ignored is a document entry this binary would not use, and why.
type Ignored struct {
	Entry  string `json:"entry"`
	Reason string `json:"reason"`
}

// Compatibility lists the entries of d that the catalog c would ignore. A
// document that overlays another baseline is ignored as a whole. Otherwise:
// CLI versions outside c's compatibility ranges, a version for an unmanaged
// CLI (its installer does not pin one), roles and defaults that name a model
// neither c nor d provides, and minimum CLI versions an adapter's range can
// never meet. A later phase shows these in the admin view.
func (d *Document) Compatibility(c *Catalog) []Ignored {
	if d.Baseline != c.Version {
		return []Ignored{{Entry: "baseline", Reason: "the document overlays baseline " + d.Baseline + ", this Crewship runs " + c.Version}}
	}
	var out []Ignored
	for _, dc := range d.AgentCLIs {
		entry := "agent_clis." + dc.Adapter
		cli, ok := c.CLIFor(dc.Adapter)
		switch {
		case !ok:
			out = append(out, Ignored{Entry: entry, Reason: "this Crewship has no such adapter"})
		case cli.Accepts(dc.Version) != nil:
			out = append(out, Ignored{Entry: entry, Reason: cli.Accepts(dc.Version).Error()})
		case !cli.Managed && dc.Version != cli.Version:
			out = append(out, Ignored{Entry: entry, Reason: dc.Adapter + " is installed by its vendor's installer, which does not pin a version"})
		}
	}
	if d.Models == nil {
		return out
	}
	for _, provider := range sortedKeys(d.Models.Providers) {
		p := d.Models.Providers[provider]
		has := map[string]bool{}
		if base, ok := c.Models.Providers[provider]; ok {
			for _, m := range base.Models {
				has[m.ID] = true
			}
		}
		for _, m := range p.Add {
			has[m.ID] = true
		}
		for _, role := range sortedKeys(p.Roles) {
			if !has[p.Roles[role]] {
				out = append(out, Ignored{Entry: "models.providers." + provider + ".roles." + role, Reason: "model " + p.Roles[role] + " is not in the catalog"})
			}
		}
		if p.Default != "" && !has[p.Default] {
			out = append(out, Ignored{Entry: "models.providers." + provider + ".default", Reason: "model " + p.Default + " is not in the catalog"})
		}
	}
	for _, adapter := range sortedKeys(d.Models.Adapters) {
		a := d.Models.Adapters[adapter]
		cli, ok := c.CLIFor(adapter)
		if !ok {
			continue
		}
		offered := map[string]bool{}
		for _, id := range c.Models.Adapters[adapter].Models {
			offered[id] = true
		}
		for _, id := range a.Add {
			offered[id] = true
		}
		if a.Default != "" && !offered[a.Default] {
			out = append(out, Ignored{Entry: "models.adapters." + adapter + ".default", Reason: "model " + a.Default + " is not offered by " + adapter})
		}
		for _, id := range sortedKeys(a.MinCLIVersion) {
			min := a.MinCLIVersion[id]
			if !offered[id] {
				out = append(out, Ignored{Entry: "models.adapters." + adapter + ".min_cli_version." + id, Reason: "model " + id + " is not offered by " + adapter})
				continue
			}
			lo, _ := versionKey(cli.Scheme, min)
			hi, _ := versionKey(cli.Scheme, cli.Compatible.Below)
			if compareKeys(lo, hi) >= 0 {
				out = append(out, Ignored{Entry: "models.adapters." + adapter + ".min_cli_version." + id, Reason: "needs " + adapter + " " + min + ", above the range this Crewship supports"})
			}
		}
	}
	return out
}
