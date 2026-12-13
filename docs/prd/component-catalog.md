# PRD: Component catalog — agent CLIs, models and Craft packages without a Crewship upgrade

Status: draft 1, 13 December 2026. Owner: Pavel Srba. Author: coordinator (orchestrator slot).
Target location in the repository: `docs/prd/component-catalog.md`.

## 1. Problem

Three things change much faster than Crewship itself, and today each of them is compiled into the binary:

| Component | Where it is fixed today | How often it changes upstream |
|---|---|---|
| Agent CLI versions (Claude Code, Codex, Gemini, OpenCode, Cursor, Droid) | `internal/devcontainer/adapter_clis.go` (`adapterCLIs[].Version`) | weekly, sometimes daily |
| Curated model list, roles and defaults | `config/models.json` embedded through `config.ModelsJSON`, plus the models.dev snapshot `internal/modelcatalog/data/models.dev.json` | several times a month |
| Craft package pins | `craftassets.releaseCatalog`, set by release ldflags from `tools/craft-components/catalog.txt` | with every Craft release |

So a customer has to install a new Crewship release to get a new Codex version, to see GPT-6.3 Astra in the picker, or to run a newer WordCraft. #5871 (13 December) is a typical example: six version strings, a few model rows, no code. Forcing a full upgrade for that is slow for us and risky for the customer: every upgrade also brings unrelated code changes.

## 2. Goals

1. An administrator gets new agent CLI versions, new models and new Craft packages without upgrading Crewship.
2. Nothing in the catalog can make Crewship run code it would not run today. The catalog selects; it never adds a download location, an install command or a new adapter.
3. The catalog is signed by our release infrastructure and verified by the binary before it is used. A tampered, replayed or stale catalog is refused.
4. Offline and air-gapped instances keep working with the baseline compiled into the binary, and can import a catalog file by hand.
5. Every change is visible and reversible: the administrator sees what an update changes, applies it (or lets the instance apply it by policy) and can return to the previous catalog in one step.
6. A catalog can never move a component outside the range this binary has been tested with.

## 3. Non-goals

- Updating Crewship code. A CLI whose output format changes still needs a Crewship release, as it does today.
- Third-party catalogs. An operator mirror may serve our signed catalog; it cannot sign its own.
- Per-workspace catalogs. The catalog is instance-wide; customer crew pins stay authoritative as today.
- Reasoning-effort plumbing to the CLIs (separate feature; the catalog only carries which levels a model offers).

## 4. Existing building blocks

- `internal/update/sigverify.go`: cosign keyless verification against the embedded Fulcio roots, with a pinned workflow identity and OIDC issuer. Self-update already trusts release artifacts this way.
- `internal/craftassets`: packages are verified against a manifest SHA-256 pin, may come from a configured mirror, and operator configuration can already replace the release pins (`Catalog.Operator`).
- `internal/devcontainer`: `AdapterReleasePolicy` records which CLI versions built a crew image; an image built with other versions re-enters provisioning when next needed. Explicit compatible customer pins already win.
- `/api/v1/models`: live listing for providers with an API key, curated fallback otherwise; custom model ids are accepted since #5376.

## 5. Design

### 5.1 Baseline and effective catalog

Every binary keeps its compiled baseline (today's three sources). The server computes one **effective catalog** at start and after every catalog change:

```
effective = baseline  ⊕  applied signed catalog (if any)  ⊕  operator overrides (config, as today)
            filtered by this binary's compatibility ranges
```

All consumers (provisioning, the model picker and `/api/v1/models`, Keeper housekeeping roles, Craft installation) read the effective catalog through one package, `internal/componentcatalog`, instead of reading `adapterCLIs`, `config.ModelsJSON` and `releaseCatalog` directly. Phase 1 is this refactor with the baseline only: no behaviour change.

### 5.2 Compatibility ranges (compiled into the binary)

Each adapter declares **hard technical bounds**, not a tested range (decided after the second review, below): the oldest CLI version whose flags and output the adapter needs, and the next major as the ceiling. A 0.x CLI gets an explicit ceiling only when a breaking change is known; dated Cursor builds have no ceiling. A catalog entry outside the bounds is ignored for that binary and reported in the admin view ("needs Crewship ≥ x"). Inside the bounds, a version is offered for automatic update only with conformance evidence for this binary's release line. Phase 1 compiles these bounds, each minimum documented from the adapter:

| Adapter | Bounds | Evidence for the minimum |
|---|---|---|
| `CLAUDE_CODE` | `>=2.1.226 <3.0.0` | `--setting-sources` and the tool surface measured on 2.1.226 (`adapter_claude.go`) |
| `CODEX_CLI` | `>=0.159.0 <1.0.0` | the offered model `gpt-6.1-terra` needs 0.159.0 (`config/models.json`) |
| `GEMINI_CLI` | `>=0.68.0 <1.0.0` | headless `-p --output-format stream-json` verified on 0.68.0 (`adapter_gemini.go`) |
| `OPENCODE` | `>=2.3.0 <3.0.0` | `run --standalone --format json` verified on 2.3.0 (`adapter_opencode.go`); nothing documents 2.0–2.2 |
| `CURSOR_CLI` | `>=2026.11.13` | the first build Crewship pinned (a historical pin, not a known failure of older builds); dated builds have no major |
| `FACTORY_DROID` | `>=1.12.1 <2.0.0`, unmanaged | the release first tested with (a historical pin); its installer is not pinned |

Craft entries carry the mooring protocol and engine ABI they need; the binary accepts only what it implements. The ranges are the contract that keeps "no upgrade needed" honest.

### 5.3 Catalog document

One JSON document, `component-catalog.json`:

```json
{
  "schema_version": 1,
  "serial": 42,
  "issued_at": "2026-12-13T12:00:00Z",
  "expires_at": "2027-01-12T12:00:00Z",
  "agent_clis": [
    { "adapter": "CODEX_CLI", "version": "0.177.4" }
  ],
  "models": {
    "providers": { "openai": { "add": [ { "id": "gpt-6.3-astra", "label": "GPT-6.3 Astra", "category": "frontier",
                                          "reasoning_levels": ["low","medium","high","xhigh","max","ultra","persistent"] } ],
                               "roles": { "top": "gpt-6.3-astra" } } },
    "adapters":  { "CODEX_CLI": { "add": ["gpt-6.3-astra"], "min_cli_version": { "gpt-6.3-astra": "0.177.0" } } },
    "prices": { "openai/gpt-6.3-astra": { "input": 8, "output": 40, "cache_read": 0.4 } }
  },
  "craft": [
    { "application": "wordcraft", "version": "0.21.0", "manifest_sha256": "…", "protocol": 1 }
  ]
}
```

Deliberate limits:
- `agent_clis` carries a version only. The install recipe (mise tool, npm package, Factory installer) stays in the binary, so a catalog cannot point an install at another source.
- `craft` carries pins only. Downloads keep using the release base URL or the operator mirror; the manifest digest still decides.
- `models` may add models, set roles and defaults and carry prices; it may not remove a model an agent uses (removal only hides it from the picker for new agents).
- Prices go through the same validation as the snapshot (`internal/modelcatalog` tests) in the publishing workflow; Paymaster uses them only where its hand-written table has no row.

### 5.4 Signing and publication

- A dedicated workflow on `main`, `.github/workflows/component-catalog.yml`, builds the document from files in the repository (`catalog/component-catalog.json`) and signs it with cosign keyless. The binary pins this workflow's identity, separately from the release identity.
- Before signing, the workflow runs the conformance lane for every CLI version in the document against the **supported Crewship release lines** (the latest stable and the previous one): install, `--help` flag check, one recorded non-interactive run through the adapter parser. A catalog that would break a supported release is not published.
- The signed document is published at a fixed HTTPS location (a GitHub release asset `component-catalog` updated in place, mirrored like the Craft packages).

### 5.5 Verification on the instance

A catalog is accepted only if all hold:
1. the cosign signature and certificate verify against the embedded roots and the pinned workflow identity;
2. `schema_version` is one this binary reads;
3. `serial` is greater than the serial of the applied catalog (anti-rollback), unless the administrator explicitly returns to a stored earlier catalog;
4. `expires_at` is in the future (anti-freeze). An expired applied catalog stays in force but the admin view and health report warn; the instance never falls back silently.

This is a deliberately small subset of TUF (signature, rollback and freeze protection). Key rotation is covered by keyless signing: the trust anchor is the workflow identity, not a key we must rotate. If we later need delegated or threshold signing, `go-tuf` is the upgrade path; the document format does not change.

### 5.6 Fetch, apply and roll back

- Policy setting `component_catalog.update`: `off` (air-gapped; import only), `notify` (default: fetch daily, show the update, administrator applies) or `auto` (apply after verification).
- Stored in a new table `component_catalogs` (serial, document, signature, certificate, fetched_at, applied_at, state). The previous applied catalog is kept for rollback.
- Admin view **Settings → Components**: baseline and applied serial, an available update with a readable diff (per CLI old → new, added models, Craft versions), entries ignored by compatibility, Apply, Return to previous.
- CLI: `crewship admin catalog status | check | apply | rollback | import <file> --signature <sig> --certificate <pem>`.
- Applying a catalog never interrupts running agents. CLI version changes take effect through the existing image invalidation when a crew next needs its image; the admin view shows how many crew images will be rebuilt.

### 5.7 Live models (later phase)

For Codex with ChatGPT sign-in, `codex debug models` inside the crew container returns the per-account list with reasoning levels. Exposing it through `/api/v1/models` (source `live`) would make the curated list a fallback only. Separate phase; it needs a running container and per-credential caching.

## 6. Phases

| Phase | Content | Behaviour change |
|---|---|---|
| 1 | `internal/componentcatalog`: effective catalog from the baseline; all consumers read through it; compatibility ranges per adapter; document parser and validator with tests | none |
| 2 | Signature verification (reuse `sigverify`), `component_catalogs` table, import/apply/rollback CLI and API, admin view, policy `off`/`notify` | administrators can import and apply a signed catalog |
| 3 | Publishing workflow with conformance against supported releases; periodic fetch; policy `auto` | catalogs arrive without a Crewship upgrade |
| 4 | Craft pins through the catalog (with the WordCraft engine-digest compatibility path); live Codex model discovery | Craft updates without upgrade |

## 7. Risks and answers

| Risk | Answer |
|---|---|
| A compromised catalog chooses a malicious CLI | It can only choose a version from the official registry the binary already installs from, within the tested range. |
| Replay of an old catalog with a vulnerable CLI version | Serial anti-rollback; administrator rollback only to locally stored catalogs. |
| Freeze (an attacker withholds updates) | `expires_at`; warning in the admin view and health report. |
| A new CLI version breaks the parser on customer instances | Compatibility ranges in the binary plus conformance against supported releases before publication. |
| Mass image rebuild after an update | Rebuilds stay lazy (next needed); the admin view shows the count; `notify` is the default. |
| Paymaster prices from the catalog are wrong | Same validation as the snapshot in the publishing workflow; hand-written table keeps priority. |
| Air-gapped instance | Policy `off`, baseline, manual import of a signed file. |

## 8. Open questions for the owner

1. Default policy for new instances: `notify` (proposed) or `auto`?
2. Should the catalog be allowed to change defaults (for example the default OpenAI model), or only add models and roles?
3. Which release lines count as supported for the conformance gate: latest stable only, or latest two?

## Oponentura Codex

Reviewed 13 December 2026 against `origin/main` at `3fa8a2073` and the model additions in #5871. Keep phase 1 independent. Resolve the following before enabling signed imports or automatic updates.

### Trust, freshness and recovery (§§5.4–5.6)

1. **Require proof of signing time.** `internal/update/sigverify.go:164–188` verifies the leaf at its own `NotBefore + 1s` and skips Rekor. A detached certificate and signature cannot establish when the signing key was used. The document's own `issued_at` cannot supply that evidence. Publish, import and store the exact signed bytes and a [Sigstore bundle](https://docs.sigstore.dev/about/bundle/). Verify the signature, trusted signing time within certificate validity, log inclusion and signed checkpoint offline against independently provisioned trust material. Pin the full workflow URI through `@refs/heads/main` and the GitHub Actions issuer. The current release regex stops at `@` and leaves the ref unrestricted. Plan rotation and revocation of Fulcio, log and timestamp trust roots, including an offline update path. Test a valid historical signature after leaf expiry, missing evidence, the wrong ref and a mismatched bundle.

2. **Separate trusted update history from the active selection.** Under §5.5, activating 42 and returning to 39 makes 40 eligible again. Persist the highest trusted serial and its digest per product and channel across rollback. Track the selected serial separately. Reject a different digest at the same serial, treat identical downloads as idempotent and allow an approved, already verified candidate to be applied once. Recheck freshness, compatibility, revocations and expected active digest inside the serialized apply operation. Bind approval to the reviewed candidate digest. Include a release floor for first boot and define recovery after restoring an older database. A counter restored from that same backup cannot detect the rewind by itself.

3. **Use [TUF metadata](https://theupdateframework.github.io/specification/latest/) for distribution from the first networked release.** Keep the JSON as a target. Publish immutable, hash-addressed targets and bundles before snapshot and timestamp metadata. A mutable three-file release can expose mixed generations. Bootstrap trusted root metadata in the binary and persist verified metadata across updates. Sigstore can independently attest the publishing workflow. TUF adds root rotation, expiry and version checks. It requires a repository layout, persistent client state and a metadata chain in offline imports. A single signed JSON file cannot provide those guarantees. Include a policy for a newly signed higher serial that selects a withdrawn component.

4. **Define expiry at each transition.** Require UTC timestamps, bounded clock skew and a maximum signed lifetime. Reject future issuance, inverted dates, expired downloads and candidates that expire between notification and apply. Rechecking an installed snapshot at restart must distinguish previously accepted, now expired content from corrupted content. Keep verified running workloads available, mark stale state in health and block activation of expired or revoked targets, including manual rollback. Specify recovery for invalid clocks, no network and an unusable previous version. A warning detects a prolonged freeze but cannot ensure fresh updates arrive.

5. **Authorize changes at instance scope.** Apply, rollback, import, policy edits and manual network checks affect every tenant. Require instance administration on both API and CLI, audit actor, policy, before/after digests and result, and test denial for a workspace owner. Keep mirrors in operator configuration, enforce destination policy across redirects, cap download and decompressed sizes and use deadlines. Validate the same signed bytes on all paths, rejecting duplicate keys, unknown fields, trailing data, invalid IDs and unbounded values. Limit version syntax per installer, including Cursor's dated build IDs. Reject arbitrary mise selectors, options and URLs.

### Where the current implementation changes the design

6. **CLI policy does not prove which binary ran.** `internal/devcontainer/adapter_clis.go:53–60,171–195,264–280` runs Factory's floating installer and skips features and explicit or locked pins. `internal/database/crew_devcontainer_default.go:84–85` supplies its own Claude feature version. A policy change can rebuild an image with the same old CLI. Distinguish generated defaults from customer selections. Require reproducible artifacts and verified digests per platform for managed installs, or mark that adapter unmanaged. Check the observed toolchain before marking an image ready or offering a model with a minimum CLI version. Include effective selections in build cache keys and prevent an older build finishing after apply from claiming current coverage. Test a locked older CLI, a feature and a mismatched installer. Conformance should check permission levels, auth modes, usage and failure events as well as successful JSON output on each supported parser.

7. **Craft needs an addressable archive and a durable set of retained engines.** `.goreleaser.yml:66` uses the binary's release tag by default. `internal/craftassets/catalog.go:27–48` appends an unversioned application filename. Changing a pin alone fetches the old archive and fails integrity checks. Derive immutable paths from a validated digest under a fixed trusted base or mirror. Support local archive import and verify all files with `Store.OpenVerified` before activation. Preserve the existing whole-set replacement semantics for operator pins. A mirror alone does not replace trust. `internal/server/craft_apps.go:66–137,141–166` loads components at startup and retains a compiled list of earlier WordCraft engines. Preserve every engine and editor referenced by documents, including documents created after an update that is later rolled back. Check the actual manifest and supported ABI before switching. The sample omits the ABI. Test A → B → C → B, restart offline and reopen documents from all three generations.

8. **Publish a consistent model view.** `lib/model-catalog.ts:1` imports JSON into the static web export. `internal/llm/models_curated.go:60` parses it once. `internal/api/models.go:99–123,176–225` lists by provider, with live implementations for Anthropic, OpenAI and Ollama. A live result does not carry the full adapter, role or default contract. Serve a versioned runtime catalog to the UI and CLI, keeping credential-specific availability separate and scoped to the authorized workspace, agent and account. Validate provider-qualified adapter entries, unique roles, defaults and minimum CLI constraints after merging. `internal/api/onboarding_setup_crew.go:129–136` caches the Anthropic role and default at package initialization and panics if the required role is absent. Replace these globals with validated runtime lookups. Define each serial as a complete overlay on a named compatible baseline so skipping releases works. Test an upgrade, rollback and running agent that still references a model absent from the older picker.

9. **Price and reserve from the same generation.** `internal/paymaster/catalog_pricing.go` caches rates with `sync.OnceValue`. `internal/paymaster/trusted_reservations.go:42–49` looks up the embedded catalog independently and denies unknown models under hard or tiered budgets. The example's 8/40 Astra rates omit the 16/60 long-context ceiling and cache-write tier in #5871. Carry full validated rate tiers and limits, including explicit units and cache rates. Preserve hand-written and local wildcard precedence. Bind each reservation, settlement and ledger entry to the same rates across apply and rollback. Test a hard budget, a long prompt, missing prices and an update in mid-call.

### Acceptance before rollout

Build one immutable candidate from verified inputs, validate dependencies together and stage required artifacts before committing the active selection. Publish one generation to consumers and reconstruct it after a crash. Retain the previous usable generation. Test concurrent apply and rollback, disk full, restart between commit and publication, an interrupted fetch and import with networking disabled. Offline metadata alone cannot install missing CLI or Craft bytes. Show unavailable artifacts before approval.

Start with **notify**, keep changes to defaults and roles behind explicit approval, and publish compatibility evidence for the latest two supported lines. Treat unsupported lines as ineligible for automatic updates. A version interval alone cannot prove compatibility with a future CLI.

## Decisions after review (coordinator, 13 December 2026)

All nine findings are accepted. They change the design as follows; where this section and §§5–6 disagree, this section wins.

1. **Distribution uses TUF, not a single signed file.** `go-tuf` client with root metadata bootstrapped in the binary; targets are immutable, hash-addressed (`component-catalog/<sha256>.json`, Craft archives by digest). Timestamp, snapshot and targets roles give rollback, freeze and mix-and-match protection; root rotation replaces "keyless needs no rotation". Sigstore keeps a second, independent role: every target carries a Sigstore bundle (Rekor inclusion proof, signed checkpoint, signing time) pinned to `…/.github/workflows/component-catalog.yml@refs/heads/main` and the GitHub Actions issuer. The existing `sigverify` regex is not reused as is (it leaves the ref open). Offline import takes the full metadata chain plus targets and bundles. (findings 1, 3)
2. **History and selection are separate.** Persist the highest trusted version and digest per channel; the active selection is a separate pointer. Rollback moves the pointer only among stored, still-valid candidates; it never lowers the trusted maximum. Same version with a different digest is refused. Approval binds to the candidate digest; apply rechecks freshness, compatibility, revocation and the expected active digest inside one serialized operation. A release floor applies at first boot; restoring an old database keeps the floor from the binary and the TUF client state stored outside the database. (findings 2, 4)
3. **Expiry rules are explicit:** UTC only, bounded skew, maximum lifetime, future issuance and inverted dates refused; expired content keeps running but cannot be activated or rolled back to; health reports stale state. (finding 4)
4. **Instance-administrator scope** for every catalog action on API and CLI, full audit (actor, policy, before/after digests, result), strict JSON (unknown fields, duplicates, trailing data refused), per-installer version syntax, no free-form mise selectors, bounded downloads with redirect policy. (finding 5)
5. **Managed vs unmanaged CLIs.** A CLI is managed only when its install is reproducible and its artifact digest per platform is in the catalog; the image is ready only after the observed version matches. Factory Droid stays unmanaged until its installer can be pinned. Generated defaults are distinguished from customer selections (features and locks stay customer-owned). Effective selections join the image cache key. (finding 6)
6. **Craft archives are addressed by digest** and installable from a local file; every engine and editor any document references is retained across updates and rollbacks; ABI is checked before switching. Craft moves to phase 4 together with the WordCraft compatibility path. (finding 7)
7. **One runtime model catalog** served by the server to UI and CLI, versioned, replacing the static web import and the package-level globals (onboarding role/default lookup). Credential-specific live availability stays separate. Each catalog version is a complete overlay on a named baseline. (finding 8)
8. **Pricing is generation-bound:** full tiers and limits, reservation and settlement use the same catalog generation, hand-written precedence kept. (finding 9)
9. **Owner questions, proposed answers** (owner may overrule): default policy `notify`; defaults and roles change only with explicit approval; compatibility evidence for the latest two release lines, older lines get no automatic updates.

### Revised phases

| Phase | Content | Behaviour change |
|---|---|---|
| 1 | `internal/componentcatalog`: one validated effective catalog from the compiled baseline (CLIs with managed/unmanaged and compatibility ranges, models with roles/defaults, prices with tiers, Craft pins); all Go consumers read through it; onboarding globals replaced by validated lookups; server endpoint serving the runtime model catalog with a version; strict parser for the future document | none |
| 2 | UI and CLI read the runtime model catalog instead of the static import; generation-bound pricing | none visible |
| 3 | TUF client and repository layout, Sigstore bundles, offline import, history/selection store, admin view and CLI, policy `off`/`notify`, publishing workflow with conformance for two release lines | administrators can apply catalogs |
| 4 | Managed CLI digests and observed-version gate; Craft by digest with retained engines; live Codex models; policy `auto` | CLI and Craft updates without upgrade |

## Decisions after the second review (coordinator, 13 December 2026, external review)

The external review gave the project a green light and found one blocking defect in the phase 1 implementation. Accepted:

1. **Compatibility is proven by tests, not by narrow ranges.** #5872 compiled ranges ending at the next minor (`CODEX_CLI >=0.174.0 <0.175.0`). Of the five managed updates in #5871, only Claude Code would have passed: the catalog would have blocked the very problem it exists to solve. New model:
   - The binary keeps only **hard technical bounds**: the oldest version whose flags and output the adapter needs, and the next major (or, for 0.x CLIs, an explicit ceiling set only when a breaking change is known). Example: `CODEX_CLI >=0.159.0 <1.0.0`, `OPENCODE >=2.3.0 <3.0.0` (the adapter's `run --standalone --format json` is verified on 2.3.0; nothing documents 2.0–2.2), `CLAUDE_CODE >=2.1.226 <3.0.0`.
   - Inside the bounds, a version is usable only with **signed compatibility evidence**: conformance results published with the catalog for each pair (Crewship release line × CLI version). No evidence for this binary's line: not offered for automatic update, shown as "untested with this Crewship".
   - Acceptance test: every update in #5871 must be accepted by the phase 1 bounds.
2. **One catalog, independently approved components.** Models with prices, each CLI and each Craft application are applied and rolled back separately; the admin view approves per component.
3. **Artifact digests from the first CLI update**, not only in phase 4. No own mirror yet.
4. **TUF for network distribution, Sigstore for provenance**, with genuinely separate authorities (different signing identities and storage for TUF roles and for the Sigstore workflow).
5. **Default `notify`.** Later, automatic addition of models allowed when it changes no existing price, role or default.
6. **Live model listing combined with the catalog:** the customer sees what their account actually offers; Crewship knows prices and limits from the catalog.

### Phases after the second review

| Phase | Content |
|---|---|
| 1 | Finish the refactor (#5872) with technical bounds as above |
| 2A | Models from the server, account availability, consistent billing |
| 2B | Signed offline import of models and prices |
| 3 | Network distribution (TUF), administration, updates |
| 4 | Verified CLIs one by one, Craft |

**Proof inside phase 2:** demonstrate a real Codex update without a Crewship upgrade (offline signed import with artifact digest and conformance evidence) before investing in phase 3. That is the evidence that the whole investment solves the original problem.
