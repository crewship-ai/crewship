#!/usr/bin/env bash
# Craft package gate: a Craft package may be pinned only when its editor
# works with the real host (tools/craft-components/README.md, "Browser gate").
#
#   scripts/ci/craft-package-gate.sh <crewship binary with embedded UI> <package dir> <output dir>
#
# <package dir> holds catalog.txt and the .craftpkg files of
# scripts/build-craft-components.py. A throwaway server (its own data directory,
# HOME and port, nothing shared) trusts exactly those pins, the packages are
# installed and turned on through the CLI, and playwright.craft-packages.config.ts
# runs under xvfb: open, edit, save, reopen for Word, CAD, FigCraft, Sheet and a converted legacy
# Sheet, plus opening and verifying the PDF sample, and a person and an agent editing one document
# (the agent's tools through a sidecar built from this checkout, without a model). Then playwright.demo-walk.config.ts
# opens every sample of the demo seed (CRAFT_GATE_ONLY=demo runs only that). Exit status is the test result. CRAFT_GATE_PORT picks the port (default 18480).
set -euo pipefail

case "${CRAFT_PACKAGE_SHARD:-}" in
  "") ;;
  editors|concurrency)
    [[ "${CRAFT_GATE_ONLY:-}" == packages ]] || { echo "Package shards require CRAFT_GATE_ONLY=packages" >&2; exit 2; }
    ;;
  *) echo "Unknown Craft package shard" >&2; exit 2 ;;
esac

binary="$(realpath "$1")"
packages="$(realpath "$2")"
mkdir -p "$3"
output="$(realpath "$3")"
port="${CRAFT_GATE_PORT:-18480}"
origin="http://127.0.0.1:$port"
root="$(cd "$(dirname "$0")/../.." && pwd)"

[ -x "$binary" ] || { echo "no server binary at $binary" >&2; exit 2; }
# Bind the later reopen to the exact metadata checked against the archives.
catalog_sha=""
if ! cmp -s "$packages/catalog.txt" "$root/tools/craft-components/catalog.txt"; then
  catalog_sha="$(shasum -a 256 "$packages/qualification.json" | cut -d ' ' -f1)"
  [[ "$catalog_sha" =~ ^[0-9a-f]{64}$ ]] || exit 2
fi
python3 "$root/scripts/build-craft-components.py" --verify-packages "$packages"
pins="$(tr -d '\n' < "$packages/catalog.txt")"
[[ "$pins" =~ ^[a-z]+=[A-Za-z0-9.+_-]+=[0-9a-f]{64}(,[a-z]+=[A-Za-z0-9.+_-]+=[0-9a-f]{64})*$ ]] || { echo "bad catalog: $pins" >&2; exit 2; }
apps=(word:wordcraft sheet:gridcraft cad:cadcraft fig:figcraft)
if [[ ",$pins," == *,pdfcraft=* ]]; then
  apps+=(pdf:pdfcraft)
fi
for app in "${apps[@]}"; do
  [ -f "$packages/crewship-craft-${app#*:}.craftpkg" ] || { echo "missing $app package" >&2; exit 2; }
done

retained_source="$root/tools/craft-components/retained-word-source.json"
retained_pin="$(jq -er .pin "$retained_source")"
retained_bundle="$(jq -er .editor_bundle "$retained_source")"
retained_archive=""
word_profile=()
# Only the editor tests perform the live Word upgrade.
# The separate foreign-file server starts on the new default. The main
# editor server still performs the full retained-to-current upgrade first.
if [[ "${CRAFT_PACKAGE_SHARD:-}:${CRAFT_EDITOR_PART:-}" != editors:foreign && ",$pins," != *",$retained_pin,"* && "${CRAFT_GATE_ONLY:-}" != demo && "${CRAFT_PACKAGE_SHARD:-}" != concurrency ]]; then
  : "${CRAFT_GATE_RETAINED_WORD_DIR:?a new Word package needs the signed retained Word release}"
  python3 "$root/scripts/ci/verify-retained-word.py" "$CRAFT_GATE_RETAINED_WORD_DIR"
  retained_archive="$(realpath "$CRAFT_GATE_RETAINED_WORD_DIR/crewship-craft-wordcraft.craftpkg")"
  # Word editing is open while the new default remains uninstalled.
  word_profile=(CREWSHIP_CRAFT_NATIVE_ENABLED=1 CREWSHIP_CRAFT_RETAINED_WORD_PIN="$retained_pin"
    CREWSHIP_CRAFT_RETAINED_WORD_ARCHIVE="$retained_archive")
fi

state="$(mktemp -d "${TMPDIR:-/tmp}/craft-gate.XXXXXX")"
server_pid=""
cleanup() {
  local result=$?
  if [ -n "$server_pid" ]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  # A 422 can be an engine validation failure or a rejected store write.
  # Only emit fixed fields and booleans. Keep raw logs and traces local.
  if [ "$result" -ne 0 ] && [ -f "$state/server.log" ]; then
    jq -Rc '
      fromjson? | select(type == "object" and .msg == "native Craft initialize failed")
      | (.known | strings | split(",")) as $known
      | {craft_initialize_failed: true, store: (.step == "store"),
         validation: ($known | index("validation") != null),
         invalid: ($known | index("invalid") != null),
         deadline: ($known | index("deadline") != null),
         preparing: ($known | index("preparing") != null)}
    ' "$state/server.log" 2>/dev/null | tail -5 >&2 || true
    # Which check left an agent's run without its document: the number only.
    jq -Rc '
      fromjson? | select(type == "object" and .msg == "craft chat run sheet call refused" and .stage == "binding")
      | {agent_document_refused_by_check: (.cause | strings | capture("chat run check (?<n>[0-9]{1,3})$").n | tonumber)}
    ' "$state/server.log" 2>/dev/null | tail -5 >&2 || true
  fi
  cp "$state/server.log" "$output/server.log" 2>/dev/null || true
  rm -rf "$state"
  # The host key opens every internal route. It and the tokens made from it
  # must not be in anything the gate leaves behind, traces included.
  if [ -n "$internal_token" ] && ! CRAFT_GATE_SECRET="$internal_token" python3 "$root/e2e/craft-packages/check-output-secrets.py" "$output"; then
    exit 1
  fi
  exit "$result"
}
internal_token=""
trap cleanup EXIT
mkdir -p "$state/home" "$state/data" "$state/logs"

# The agent's side of the shared editing tests: the crew sidecar of this commit.
# Without it those tests cannot run, so a missing Go or a failed build ends the gate.
if [[ "${CRAFT_GATE_ONLY:-}" != demo && "${CRAFT_PACKAGE_SHARD:-}" != concurrency && "${CRAFT_EDITOR_PART:-}" != foreign ]]; then
  command -v go >/dev/null || { echo "the gate builds crewship-sidecar and needs Go" >&2; exit 2; }
  started=$SECONDS
  (cd "$root" && CGO_ENABLED=0 go build -trimpath -o "$state/crewship-sidecar" ./cmd/crewship-sidecar)
  echo "crewship-sidecar built in $((SECONDS - started)) s"
  internal_token="$(openssl rand -hex 32)"
fi

# Every crewship process, server and CLI, starts without the caller's Crewship
# settings and credentials (no CREWSHIP_*, no token, key, secret or password
# variable) and with the throwaway HOME: it cannot reach another server, and
# the CLI profile written by `seed` never reaches the caller's account.
clean=()
while IFS= read -r name; do clean+=(-u "$name"); done < <(compgen -e | grep -E '^CREWSHIP_|TOKEN|SECRET|PASSWORD|API_KEY|^DATABASE_URL$|^NEXTAUTH_' || true)
run_crewship() { env "${clean[@]}" HOME="$state/home" CREWSHIP_HOME="$state/data" CREWSHIP_DATA_DIR="$state/data" "${cli_extra[@]}" "$binary" "$@"; }
cli_extra=()

# Reopen the same isolated store and CLI session when qualifying a candidate.
auth_secret="$(openssl rand -hex 32)"
encryption_key="$(openssl rand -hex 32)"
# Nothing here runs a container; a Mac without one running can still walk the demo.
start_flags=()
if [ "${CRAFT_GATE_ONLY:-}" = demo ]; then start_flags=(--no-docker); fi
# The document applications need a Linux server (their edit locks use its clock),
# so elsewhere the demo walk covers the Apps and the pages only.
if [ "${CRAFT_GATE_ONLY:-}" = demo ] && [ "$(uname -s)" != Linux ]; then
  echo "not Linux: walking Apps and pages, without documents" >&2
  apps=()
fi
start_server() {
  env "${clean[@]}" \
    HOME="$state/home" \
    CREWSHIP_HOME="$state/data" \
    CREWSHIP_DATA_DIR="$state/data" \
    CREWSHIP_STORAGE_BASE_PATH="$state/data" \
    CREWSHIP_LOG_PATH="$state/logs" \
    CREWSHIP_BOLT_PATH="$state/data/state.db" \
    DATABASE_URL="file:$state/data/crewship.db" \
    CREWSHIP_PORT="$port" \
    CREWSHIP_NEXTJS_URL="$origin" \
    CREWSHIP_SKIP_SIDECAR=1 \
    NEXTAUTH_SECRET="$auth_secret" \
    ENCRYPTION_KEY="$encryption_key" \
    ${internal_token:+CREWSHIP_INTERNAL_TOKEN="$internal_token"} \
    CREWSHIP_CRAFT_COMPONENT_PINS="$pins" \
    CREWSHIP_CRAFT_COMPONENTS_DIR="$state/data/craft-components" \
    "${word_profile[@]}" "$@" "$binary" start "${start_flags[@]}" >>"$state/server.log" 2>&1 &
  server_pid=$!
  for _ in $(seq 1 120); do
    kill -0 "$server_pid" 2>/dev/null || { tail -100 "$state/server.log" >&2; exit 1; }
    if curl --max-time 2 -sf -o /dev/null "$origin/healthz"; then
      if [[ -n "${DEMO_WALK_SHARD:-}${CRAFT_PACKAGE_SHARD:-}" ]]; then
        lsof -nP -a -p "$server_pid" -iTCP:"$port" -sTCP:LISTEN >/dev/null || {
          echo "Gate server does not own port $port" >&2
          exit 1
        }
      fi
      return 0
    fi
    sleep 1
  done
  tail -100 "$state/server.log" >&2
  exit 1
}
start_server

for attempt in 1 2 3; do
  run_crewship seed --offline-demo --server "$origin" >"$output/seed.log" 2>&1 && break
  [ "$attempt" = 3 ] && { tail -50 "$output/seed.log" >&2; exit 1; }
  sleep 5
done
workspace="$(run_crewship whoami --format json --server "$origin" | jq -r '.workspace.id')"
if [ -z "$workspace" ] || [ "$workspace" = null ]; then echo "no seeded workspace" >&2; exit 1; fi
cli_extra=(CREWSHIP_WORKSPACE="$workspace")
run_crewship admin ratelimits set http.api_per_min 1000 --server "$origin" >/dev/null
cli_extra=()

# The real install path: upload, verify against the pin, start without a restart.
for app in "${apps[@]}"; do
  if [ -n "$retained_archive" ] && [ "$app" = word:wordcraft ]; then continue; fi
  run_crewship admin instance applications install "${app%%:*}" --file "$packages/crewship-craft-${app#*:}.craftpkg" --server "$origin"
  if [ -z "$retained_archive" ]; then
    run_crewship admin instance applications enable "${app%%:*}" --server "$origin"
  fi
done
run_crewship admin instance applications --server "$origin" | tee "$output/applications.txt"

# Operator pins alone allow only a preview for a new workbook pair. Reopen
# the CLI-installed Sheet against the verified candidate manifest. Staging
# every app would also install Word before its retained-profile scenario.
if [ -n "$catalog_sha" ]; then
  kill "$server_pid"
  wait "$server_pid" || [[ $? == 143 ]]
  server_pid=""
  start_server CREWSHIP_CRAFT_CATALOG_DIR="$packages" \
    CREWSHIP_CRAFT_CATALOG_SHA256="$catalog_sha" CREWSHIP_CRAFT_CATALOG_APPS=gridcraft
fi

# The first seed ran before the applications were there, so it skipped their
# samples. This one adds them, as on a server that has the applications from
# the start; then the demo walk opens every sample as its owner and as a member.
demo_walk() {
  local kinds=app app
  local shard=()
  case "${DEMO_WALK_SHARD:-}" in
    "") ;;
    1/2|2/2) shard=("--shard=$DEMO_WALK_SHARD") ;;
    *) echo "invalid demo walk shard" >&2; return 2 ;;
  esac
  for app in "${apps[@]}"; do kinds+=",${app%%:*}"; done
  run_crewship seed --offline-demo --skip-issues --server "$origin" >"$output/seed-demo.log" 2>&1 || { tail -50 "$output/seed-demo.log" >&2; return 1; }
  grep -E '^  (showcase:|!)' "$output/seed-demo.log" || true
  if grep -E '^  ! .*(incomplete|not shared)' "$output/seed-demo.log" >/dev/null; then
    echo "a demo sample was not completed or not shared" >&2; return 1
  fi
  # Every sample in a minute or two is far more than one person asks for.
  cli_extra=(CREWSHIP_WORKSPACE="$workspace")
  run_crewship admin ratelimits set http.api_per_min 20000 --server "$origin" >/dev/null
  cli_extra=()
  DEMO_WALK_ORIGIN="$origin" DEMO_WALK_WORKSPACE="$workspace" DEMO_WALK_KINDS="$kinds" DEMO_WALK_OUTPUT="$output/demo-walk" \
  DEMO_WALK_EMAIL=demo@crewship.ai DEMO_WALK_PASSWORD=password123 \
    "${screen[@]}" pnpm exec playwright test --config=playwright.demo-walk.config.ts "${shard[@]}"
  if [ -n "${DEMO_WALK_SHARD:-}" ]; then
    echo "$kinds" > "$output/demo-walk/kinds.txt"
  fi
}

cd "$root"
screen=()
if command -v xvfb-run >/dev/null; then screen=(xvfb-run -a -s "-screen 0 1600x1200x24"); fi
if [ "${CRAFT_GATE_ONLY:-}" = demo ]; then
  demo_walk
  exit 0
fi
CRAFT_GATE_CATALOG="$packages/catalog.txt" CRAFT_GATE_ORIGIN="$origin" CRAFT_GATE_WORKSPACE="$workspace" CRAFT_GATE_LEGACY_DB="$state/data/crewship.db" \
CRAFT_GATE_RETAINED_WORD_BUNDLE="${retained_archive:+$retained_bundle}" \
CRAFT_GATE_NEW_WORD_PACKAGE="$packages/crewship-craft-wordcraft.craftpkg" \
CRAFT_GATE_EMAIL=demo@crewship.ai CRAFT_GATE_PASSWORD=password123 CRAFT_GATE_OUTPUT="$output" \
CRAFT_GATE_SIDECAR="$state/crewship-sidecar" CRAFT_GATE_INTERNAL_TOKEN="$internal_token" \
  "${screen[@]}" pnpm exec playwright test --config=playwright.craft-packages.config.ts
if [ "${CRAFT_GATE_ONLY:-}" = packages ]; then
  if [ -n "${CRAFT_PACKAGE_SHARD:-}" ] && [ -n "${GITHUB_OUTPUT:-}" ]; then
    CRAFT_GATE_CATALOG="$packages/catalog.txt" python3 scripts/ci/craft_browser_coverage.py packages "$output" "$CRAFT_PACKAGE_SHARD"
    echo "shard=$CRAFT_PACKAGE_SHARD" >> "$GITHUB_OUTPUT"
  fi
  exit 0
fi
# After the package tests: with a new Word package they are what installs it.
demo_walk
