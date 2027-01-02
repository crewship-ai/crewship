#!/usr/bin/env bash
# gen-frontend-licenses-test.sh — regression tests for the frontend license
# generator against a synthetic .pnpm store (S1 review):
#   - scoped (@scope/name) and unscoped packages both collected
#   - peer-variant store entries deduplicated
#   - unreadable package.json FAILS (not a silent layout skip)
#   - missing license without an exception FAILS
#   - the real-repo run inventory is sanity-checked for known scoped deps
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GEN="$REPO_ROOT/scripts/gen-frontend-licenses.mjs"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

write_stub_pnpm() { # write_stub_pnpm <expected-json-body-file>
  mkdir -p "$TMP/bin"
  {
    printf '%s\n' '#!/usr/bin/env bash'
    printf '%s\n' '[ "$1 $2 $3" = "licenses list --prod" ] || { echo "stub pnpm: unexpected args" >&2; exit 1; }'
    printf '%s\n' "cat \"$1\""
  } > "$TMP/bin/pnpm"
  chmod +x "$TMP/bin/pnpm"
}

JSON_OK="$TMP/expected-ok.json"
cat > "$JSON_OK" <<'J'
{"MIT": [
  {"name": "plain-demo", "versions": ["1.0.0"]},
  {"name": "@example/scoped-demo", "versions": ["2.0.0"]},
  {"name": "peer-demo", "versions": ["3.0.0"]}
]}
J
JSON_BROKEN="$TMP/expected-broken.json"
cat > "$JSON_BROKEN" <<'J'
{"MIT": [{"name": "broken", "versions": ["1.0.0"]}]}
J
JSON_NOLIC="$TMP/expected-nolic.json"
cat > "$JSON_NOLIC" <<'J'
{"MIT": [{"name": "nolic", "versions": ["1.0.0"]}]}
J

mkpkg() { # mkpkg <store-entry> <pkg-path> <name> <version> <license-content|->
  local dir="$TMP/node_modules/.pnpm/$1/node_modules/$2"
  mkdir -p "$dir"
  if [ "$5" != "-" ]; then printf '%s' "$5" > "$dir/LICENSE"; fi
  printf '{"name": "%s", "version": "%s"}' "$3" "$4" > "$dir/package.json"
}

# ── case 1: scoped + unscoped + peer dedup, with manifest ──────────────────
mkpkg "plain-demo@1.0.0" "plain-demo" "plain-demo" "1.0.0" "plain license"
mkpkg "@example+scoped-demo@2.0.0" "@example/scoped-demo" "@example/scoped-demo" "2.0.0" "scoped license"
mkpkg "peer-demo@3.0.0" "peer-demo" "peer-demo" "3.0.0" "peer license"
mkpkg "peer-demo@3.0.0_react@19" "peer-demo" "peer-demo" "3.0.0" "peer license"
write_stub_pnpm "$JSON_OK"
OUT="$TMP/out1"
( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$OUT" ) > "$TMP/log1" 2>&1

for want in "plain-demo" "@example/scoped-demo"; do
  grep -q -F "\"name\": \"$want\"" "$OUT/npm-licenses.json" || {
    echo "TEST FAIL: $want missing from inventory (S1 scoped walk)" >&2; cat "$TMP/log1" >&2; exit 1; }
done
n="$(grep -c -F '"name": "peer-demo"' "$OUT/npm-licenses.json")"
[ "$n" -eq 1 ] || { echo "TEST FAIL: peer-demo appears $n times (dedup)" >&2; exit 1; }
[ -f "$OUT/texts/@example/scoped-demo@2.0.0/LICENSE" ] || {
  echo "TEST FAIL: scoped text not written" >&2; exit 1; }
[ -s "$OUT/manifest.tsv" ] || { echo "TEST FAIL: manifest empty" >&2; exit 1; }
grep -q -F '@example/scoped-demo' "$OUT/manifest.tsv" || {
  echo "TEST FAIL: scoped package missing from manifest" >&2; exit 1; }
echo "ok  scoped + unscoped + peer-dedup collection with manifest"

# ── case 2: unreadable package.json fails ──────────────────────────────────
mkpkg "broken@1.0.0" "broken" "broken" "1.0.0" "x"
echo '{ not json' > "$TMP/node_modules/.pnpm/broken@1.0.0/node_modules/broken/package.json"
write_stub_pnpm "$JSON_BROKEN"
if ( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$TMP/out2" ) > "$TMP/log2" 2>&1; then
  echo "TEST FAIL: unreadable package.json was silently accepted" >&2; exit 1
fi
echo "ok  unreadable package.json fails"

# ── case 3: missing license without an exception fails ─────────────────────
rm -rf "$TMP/node_modules"
mkpkg "nolic@1.0.0" "nolic" "nolic" "1.0.0" "-"
write_stub_pnpm "$JSON_NOLIC"
if ( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$TMP/out3" ) > "$TMP/log3" 2>&1; then
  echo "TEST FAIL: missing license text without exception passed" >&2; exit 1
fi
echo "ok  missing license text without exception fails"

# The reviewed worker-f declaration is exact-version only, and explicitly is
# not represented as a copy of an upstream license text.
rm -rf "$TMP/node_modules"
mkpkg "worker-f@0.1.20" "worker-f" "worker-f" "0.1.20" "-"
cat > "$TMP/expected-worker.json" <<'J'
{"MIT": [{"name": "worker-f", "versions": ["0.1.20"]}]}
J
write_stub_pnpm "$TMP/expected-worker.json"
( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$TMP/worker" ) > "$TMP/worker-log" 2>&1
grep -q -F 'NOT a copy of the' "$TMP/worker/texts/worker-f@0.1.20/EXCEPTION-NOTICE.md"
grep -q -F '32742a0f8a57f19968c73539a09ecb3606efa3f9' "$TMP/worker/texts/worker-f@0.1.20/EXCEPTION-NOTICE.md"
mkpkg "worker-f@0.1.21" "worker-f" "worker-f" "0.1.21" "-"
cat > "$TMP/expected-worker.json" <<'J'
{"MIT": [{"name": "worker-f", "versions": ["0.1.21"]}]}
J
if ( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$TMP/future-worker" ) > "$TMP/future-worker-log" 2>&1; then
  echo "TEST FAIL: unreviewed worker-f version passed without license text" >&2; exit 1
fi
echo "ok  reviewed worker-f declaration notice and unreviewed version refusal"

# The read-excel-file update brings a newly reviewed worker-f tarball.
rm -rf "$TMP/node_modules"
mkpkg "worker-f@0.1.24" "worker-f" "worker-f" "0.1.24" "-"
cat > "$TMP/expected-worker.json" <<'J'
{"MIT": [{"name": "worker-f", "versions": ["0.1.24"]}]}
J
write_stub_pnpm "$TMP/expected-worker.json"
( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$TMP/worker-new" ) > "$TMP/worker-new-log" 2>&1
grep -q -F 'NOT a copy of the' "$TMP/worker-new/texts/worker-f@0.1.24/EXCEPTION-NOTICE.md"
grep -q -F '60518db528d5b4cfdd8a5a70a631990bf8b623eb' "$TMP/worker-new/texts/worker-f@0.1.24/EXCEPTION-NOTICE.md"
mkpkg "worker-f@0.1.25" "worker-f" "worker-f" "0.1.25" "-"
cat > "$TMP/expected-worker.json" <<'J'
{"MIT": [{"name": "worker-f", "versions": ["0.1.25"]}]}
J
if ( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$TMP/future-worker-new" ) > "$TMP/future-worker-new-log" 2>&1; then
  echo "TEST FAIL: future worker-f version passed without license text" >&2; exit 1
fi
echo "ok  reviewed worker-f 0.1.24 declaration and future version refusal"

# Reviewed provider-utils versions remain exact-version scoped.
for version in 5.0.81 5.0.99; do
  rm -rf "$TMP/node_modules"
  mkpkg "@ai-sdk+provider-utils@$version" "@ai-sdk/provider-utils" "@ai-sdk/provider-utils" "$version" "-"
  printf '{"Apache-2.0": [{"name": "@ai-sdk/provider-utils", "versions": ["%s"]}]}\n' "$version" > "$TMP/expected-provider.json"
  write_stub_pnpm "$TMP/expected-provider.json"
  out="$TMP/provider-$version"
  ( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$out" ) > "$TMP/provider-log" 2>&1
  notice="$out/texts/@ai-sdk/provider-utils@$version/EXCEPTION-NOTICE.md"
  grep -q -F "provider-utils-$version.tgz" "$notice"
  grep -q -F 'NOT a copy of the' "$notice"
done
mkpkg "@ai-sdk+provider-utils@5.0.82" "@ai-sdk/provider-utils" "@ai-sdk/provider-utils" "5.0.82" "-"
cat > "$TMP/expected-provider.json" <<'J'
{"Apache-2.0": [{"name": "@ai-sdk/provider-utils", "versions": ["5.0.82"]}]}
J
if ( cd "$TMP" && PATH="$TMP/bin:$PATH" node "$GEN" "$TMP/future-provider" ) > "$TMP/future-provider-log" 2>&1; then
  echo "TEST FAIL: unreviewed provider-utils version passed without license text" >&2; exit 1
fi
echo "ok  reviewed provider-utils notice and unreviewed version refusal"

# ── case 4: real-repo sanity for the actually installed scoped deps ────────
if [ -d "$REPO_ROOT/node_modules/.pnpm" ] && command -v pnpm >/dev/null 2>&1; then
  OUT="$TMP/real"
  ( cd "$REPO_ROOT" && node "$GEN" "$OUT" ) > "$TMP/log4" 2>&1
  for want in "@radix-ui/" "@dicebear/" "@tanstack/"; do
    grep -q -F "\"name\": \"$want" "$OUT/npm-licenses.json" || {
      echo "TEST FAIL: real inventory missing $want* packages" >&2; exit 1; }
  done
  echo "ok  real repo inventory contains @radix-ui/@dicebear/@tanstack packages"
else
  echo "ok  real-repo inventory check skipped (no node_modules)"
fi

echo "gen-frontend-licenses-test: all regressions pass"
