#!/usr/bin/env bash
# acceptance-chat-recovery-throwaway.sh — host chat recovery across a server
# restart WITHOUT reseeding, on one disposable server with real Docker (#4824).
#
#   CREWSHIP_THROWAWAY_STATE=/protected/dir \
#   scripts/acceptance-chat-recovery-throwaway.sh --binary /path/to/crewship --evidence DIR [--name NAME]
#   scripts/acceptance-chat-recovery-throwaway.sh --check-standard-parks WORK_JSON
#
# Add --retry-only to the first form on a disposable Linux Docker host
# with CREWSHIP_TEST_CHAT_RETRY_DISPOSABLE=1. It runs only the saved-send
# replay probe, both while the original exec is live and after settlement.
# Use a fresh evidence directory for each run.
#
# The second form only evaluates phase S check (1) on a saved `work get -f json`
# of the standard turn (offline; used by throwaway-server-test.sh).
#
# The binary's directory must also hold crewship-sidecar (agent-executable).
# Every server comes from scripts/throwaway-server.sh. The run stops only the
# instance it created: an existing instance of the same name is refused and
# never touched. The default name is unique per run.
#
# What it proves, from server-side evidence (CLI JSON, the server's own retained
# capture spool, host-side process listing) rather than agent text:
#
#   1. lease expiry while the server is down: two host chat turns are live
#      when the server process stops; after `restart --down-seconds` (past the
#      60 s work lease, same data directory) each turn's attempt ends with
#      "lease expired in runtime phase ..." and the turn is parked in
#      needs_reconciliation.
#   2. no premature settlement: while any process of the turn's exec (leader,
#      descendants, their sessions) is alive in its crew container the turn
#      stays needs_reconciliation, and a second turn for the agent is refused
#      by work admission (no work item; server logs the 429 capacity refusal).
#      It settles only after the capture shows a confirmed end — a natural exit
#      ("exited"), or a forced end with the exact exec-bound whole-tree receipt
#      "tree-stopped <exec id>" ("execution_cancelled") — and the capture's
#      own completed_at precedes the work item's terminal_at. The host-side
#      "last seen alive" time is a cross-check and must exist.
#   3. capacity is released: once settled, nothing for the server is left in
#      starting, running or needs_reconciliation (the states that hold a
#      ServerTotal execution slot).
#   4. new work: the same agents accept a new chat turn afterwards; it is
#      admitted, its runtime starts, and it settles terminally.
#   S. standard restart (SIGTERM, start again immediately): nothing in the new
#      process heartbeats a turn the old process started (only the chat bridge
#      that launched it does), so the turn must be parked by lease expiry
#      about 60 s later, then pass the same confirmed-end and release checks.
#
# No model provider is configured: the property under test
# is the runtime lifecycle, not model output. Without a credential the Claude
# Code CLI keeps retrying for minutes and then exits 1 on its own; an agent
# timeout shorter than that makes the capture helper stop it at its deadline.
# Both ends are real, but neither run produces model text, so "completes" in
# (4) means "reaches a terminal state through the normal path". Each check
# whose precondition does not hold (for example the CLI exited before the
# server came back) FAILS instead of passing vacuously.
#
# Protected host capture is used only when every ancestor of the server's data
# directory is owned by root or the server user and not group/world-writable.
# The default throwaway state root under ~/.local/state is group-writable on
# crewship-dev, which silently selects the legacy transport; this script
# refuses such a root before starting anything.
set -euo pipefail

# Consume the one-process opt-in before launching any helpers.
retry_consent="${CREWSHIP_TEST_CHAT_RETRY_DISPOSABLE:-}"
unset CREWSHIP_TEST_CHAT_RETRY_DISPOSABLE

here="$(cd "$(dirname "$0")" && pwd)"
TW="${CHAT_RECOVERY_THROWAWAY_SCRIPT:-$here/throwaway-server.sh}"
# Unique per run (time, pid, random): two runs sharing a state root never pick
# the same instance name.
binary="" evidence="" name="cr-$(date -u +%H%M%S)-$$-$(od -An -N2 -tx1 /dev/urandom | tr -d ' \n')"
LEASE_DOWN="${CHAT_RECOVERY_DOWN_SECONDS:-75}"
DEADLINE_SECS="${CHAT_RECOVERY_DEADLINE_SECONDS:-150}"
LONG_SECS="${CHAT_RECOVERY_LONG_SECONDS:-900}"
SETTLE_WAIT="${CHAT_RECOVERY_SETTLE_WAIT:-600}"

# standard_parks_verdict WORK_JSON: phase S check (1). The standard turn must
# reach needs_reconciliation exactly once, and that park's reason must start
# with "lease expired". Counts events; the reason text itself may contain ";".
standard_parks_verdict() {
  python3 - "$1" <<'EVAL'
import json, sys
d = json.load(open(sys.argv[1]))
parks = [e for e in d.get("events") or [] if e.get("to_state") == "needs_reconciliation"]
reasons = " | ".join(repr(e.get("reason", "")) for e in parks) or "none"
if len(parks) != 1:
    print(f"FAIL [standard] (1) expected exactly one needs_reconciliation park, got {len(parks)}: {reasons}")
    sys.exit(1)
reason = parks[0].get("reason", "")
if not reason.startswith("lease expired"):
    print(f"FAIL [standard] (1) the one park is not a lease expiry: {reasons}")
    sys.exit(1)
print(f"PASS [standard] (1) parked exactly once, by lease expiry after the immediate restart (at {parks[0].get('at', '?')}): {reason}")
EVAL
}

if [[ "${1:-}" == --check-standard-parks ]]; then
  [[ $# -eq 2 && -f "$2" ]] || { echo "usage: $0 --check-standard-parks WORK_JSON" >&2; exit 2; }
  standard_parks_verdict "$2"
  exit
fi

retry_only=0
while (($#)); do
  case "$1" in
    --retry-only) retry_only=1; shift ;;
    --binary) binary="$2"; shift 2 ;;
    --evidence) evidence="$2"; shift 2 ;;
    --name) name="$2"; shift 2 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done
[[ -x "$binary" && -n "$evidence" ]] || { sed -n '4,7p' "$0" >&2; exit 2; }
binary="$(cd "$(dirname "$binary")" && pwd)/$(basename "$binary")"
STATE_ROOT="${CREWSHIP_THROWAWAY_STATE:-$HOME/.local/state/crewship-throwaway}"
export CREWSHIP_THROWAWAY_STATE="$STATE_ROOT"

umask 077
if ((retry_only)) && [[ -e "$evidence" ]]; then
  echo "retry probe requires a new evidence directory" >&2
  exit 2
fi
mkdir -p "$evidence"
chmod 700 "$evidence"
LOG="$evidence/scenario.log"
: >"$LOG"
fails=0
say() { printf '%s %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$LOG" >&2; }
pass() { say "PASS $*"; }
fail() { say "FAIL $*"; fails=$((fails + 1)); }
die() { say "ABORT $*"; exit 1; }

if ((retry_only)); then
  [[ -z "${CREWSHIP_TEST_DISPOSABLE_DOCKER+x}" ]] || die "unexpected general Docker opt-in for chat retry"
  [[ "$(uname -s)" == Linux && "$retry_consent" == 1 ]] || die "retry probe requires a disposable Linux Docker host"
fi

# --- preflight -------------------------------------------------------------
if ! command -v docker >/dev/null || ! docker info >/dev/null 2>&1; then die "docker unavailable"; fi
sidecar="$(dirname "$binary")/crewship-sidecar"
[[ -f "$sidecar" ]] || die "no crewship-sidecar next to $binary"
[[ "$(stat -c %a "$sidecar")" =~ [157]$ ]] || die "$sidecar is not executable by the agent uid (chmod 0755)"
mkdir -p "$STATE_ROOT"
python3 - "$STATE_ROOT" <<'PY' || die "state root $STATE_ROOT has a group/world-writable or foreign-owned ancestor: protected host capture would be disabled; set CREWSHIP_THROWAWAY_STATE to a private directory"
import os, stat, sys
path = os.path.realpath(sys.argv[1])
uid = os.geteuid()
while True:
    st = os.lstat(path)
    if st.st_uid not in (0, uid) or stat.S_ISLNK(st.st_mode):
        sys.exit(1)
    if st.st_mode & 0o022 and not (st.st_uid == 0 and st.st_mode & stat.S_ISVTX):
        sys.exit(1)
    if path == "/":
        break
    path = os.path.dirname(path)
PY

script_self="$here/$(basename "$0")"
{
  echo "binary: $binary"
  echo "binary_sha256: $(sha256sum "$binary" | cut -d' ' -f1)"
  echo "sidecar_sha256: $(sha256sum "$sidecar" | cut -d' ' -f1)"
  echo "binary_version: $("$binary" version 2>/dev/null | tr -s ' \n' ' ')"
  echo "probe_sha256: $(sha256sum "$here/chat_recovery_probe.py" | cut -d' ' -f1)"
  echo "scenario_sha256: $(sha256sum "$script_self" | cut -d' ' -f1)"
  echo "throwaway_script_sha256: $(sha256sum "$TW" | cut -d' ' -f1)"
  echo "scenario_head: $(git -C "$here" rev-parse HEAD 2>/dev/null || echo unknown)"
  if git -C "$here" diff --quiet HEAD -- "$script_self" "$TW" "$here/chat_recovery_probe.py" 2>/dev/null; then
    echo "scenario_scripts_match_head: yes"
  else
    echo "scenario_scripts_match_head: NO (uncommitted changes)"
  fi
  echo "started_at: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "instance_name: $name"
  echo "lease_down_seconds: $LEASE_DOWN deadline_seconds: $DEADLINE_SECS"
} >"$evidence/run-info.txt"

# --- throwaway lifecycle ---------------------------------------------------
# owned=1 only once `start` succeeded for a name that did not exist before this
# run. Teardown never stops an instance this run did not create.
owned=0
iid=""
teardown() {
  local rc=$?
  set +e
  if ((owned)); then
    say "teardown: stop $name"
    collect_server_log
    if "$TW" stop "$name" >>"$LOG" 2>&1; then
      if [[ -n "$iid" ]]; then
        if python3 "$here/chat_recovery_probe.py" cleanup "$iid" 2>/dev/null; then
          say "image references empty"
        else
          fail "image reference cleanup failed"
        fi
      fi
    else
      fail "teardown of $name FAILED; manifest kept for 'stop $name'"
    fi
    if ! "$TW" list >"$evidence/throwaway-list-after.txt" 2>&1; then
      fail "teardown: cannot verify throwaway list"
    elif [[ -e "$dir" ]] || grep -q "^$name " "$evidence/throwaway-list-after.txt"; then
      fail "teardown: $name still present"
    else
      say "teardown: $name no longer listed"
    fi
  else
    say "teardown: no instance owned by this run; nothing stopped"
  fi
  if ((rc == 0 && fails > 0)); then rc=1; fi
  say "result: $fails failed check(s), exit status $rc"
  exit "$rc"
}
trap teardown EXIT
trap 'exit 130' INT TERM

dir="$STATE_ROOT/$name"
collect_server_log() {
  # Lifecycle lines only; secrets never reach the evidence directory.
  [[ -f "$dir/server.log" ]] || return 0
  grep -E 'lease|retained|reconcil|exec (agent|finished)|agent exited|host chat|shutting down|server (start|listen)|dispatch: recovered|capture|stop|durable run record' "$dir/server.log" \
    | grep -viE 'token|secret|password|api_key|authorization' >"$evidence/server-lifecycle.log" || true
}

if [[ -e "$dir" ]]; then
  die "an instance named $name already exists in $STATE_ROOT; it is not this run's and will not be touched"
fi
say "starting throwaway $name under $STATE_ROOT"
nonce="$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
manifest_nonce() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("owner_nonce",""))' "$dir/manifest.json" 2>/dev/null || true; }
if ! "$TW" start "$name" --binary "$binary" --owner-nonce "$nonce" >>"$LOG" 2>"$evidence/start.err"; then
  cat "$evidence/start.err" >>"$LOG"
  # Ours only if the manifest carries the nonce this run passed to start: a
  # same-name instance another session claimed meanwhile carries a different one.
  if [[ "$(manifest_nonce)" == "$nonce" ]]; then owned=1; fi
  die "throwaway start failed"
fi
[[ "$(manifest_nonce)" == "$nonce" ]] || die "started instance $name does not carry this run's nonce; not touching it"
owned=1
port="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["port"])' "$dir/manifest.json")"
prefix="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["prefix"])' "$dir/manifest.json")"
export CREWSHIP_SERVER="http://127.0.0.1:$port" CREWSHIP_CONFIG="$dir/cli-config.yaml"
cs() { "$binary" "$@"; }

crew_of() { cs agent get "$1" -f json | python3 -c 'import json,sys; d=json.load(sys.stdin); c=d.get("crew") or {}; print(c.get("slug") or d.get("crew_slug") or "")'; }
container_of() { docker ps --filter "name=^/$prefix-team-$1-" --no-trunc --format '{{.ID}}'; }
work_json() { cs work get "$1" -f json; }
field() { python3 -c 'import json,sys; d=json.load(sys.stdin); print(eval(sys.argv[1], {}, {"d": d}))' "$1"; }
spool_of() { echo "$dir/data/run-output/$1"; }
now_ns() { date -u +%Y-%m-%dT%H:%M:%S.%NZ; }

# runtime_alive TAG RUN_ID CREW: 0 while any process of THIS run's exec is
# alive in the crew container — the exec leader (from the capture's
# identity.json exec id), its descendants, and anything left in a session one
# of them opened (orphans reparented to the container init keep their
# session). Return 1 only for a confirmed end. Inspection failures abort
# even when called as an if condition inside watch_turns.
runtime_alive() {
  local tag="$1" run="$2" crew="$3" c exec_id status
  c="$(container_of "$crew")" || die "[$tag] Docker container lookup failed"
  [[ "$c" =~ ^[0-9a-f]{64}$ ]] || die "[$tag] expected one crew container"
  exec_id="$(field 'd["exec_id"]' <"$(spool_of "$run")/identity.json")" || die "[$tag] missing exec identity"
  [[ "$exec_id" =~ ^[0-9a-f]{64}$ ]] || die "[$tag] invalid Docker exec ID"
  status="$(python3 "$here/chat_recovery_probe.py" runtime "$c" "$exec_id" "$evidence/.sids-$tag")" ||
    die "[$tag] Docker inspection failed"
  case "$status" in
    alive) now_ns >"$evidence/.alive-$tag" || die "cannot record live runtime" ;;
    ended) return 1 ;;
    *) die "[$tag] unknown inspection result" ;;
  esac
}

# start_turn AGENT TAG: send a chat turn in the background and print the work id
# once its runtime is confirmed.
start_turn() {
  local agent="$1" tag="$2" session="${3:-}" since rc
  local -a options=()
  if [[ -n "$session" ]]; then
    options=(--client-message-id "$4")
  else
    session="$(cs chat create "$agent" -f json 2>>"$LOG" | field 'd["id"]')" || return 1
  fi
  [[ -n "$session" ]] || return 1
  since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  # Publish the status atomically. The background client may still be
  # connected when the server restarts, so do not wait for it here.
  (
    rc=0
    cs run "$agent" "Recovery probe $tag: reply with one word." --no-stream --timeout "$LONG_SECS" \
      --chat "$session" "${options[@]}" || rc=$?
    echo "$rc" >"$evidence/$tag.exit.tmp"
    mv "$evidence/$tag.exit.tmp" "$evidence/$tag.exit"
  ) >/dev/null 2>&1 </dev/null &
  python3 "$here/chat_recovery_probe.py" start "$binary" "$agent" "$session" "$since" \
    "$evidence/$tag.exit" "$evidence/work-$tag-original.json"
}

run_id_of() { work_json "$1" | field 'd["domain_id"]'; }

# watch_turns TAG:ID:RUN:CREW...: poll every listed turn together until all
# are terminal. Fails any turn seen terminal while its runtime was alive.
watch_turns() {
  local end=$((SECONDS + SETTLE_WAIT)) spec tag id run crew state alive pending
  for spec in "$@"; do : >"$evidence/watch-${spec%%:*}.tsv"; done
  while ((SECONDS < end)); do
    pending=0
    for spec in "$@"; do
      IFS=: read -r tag id run crew <<<"$spec"
      [[ -f "$evidence/.done-$tag" ]] && continue
      state="$(work_json "$id" | field 'd["state"]')" || die "[$tag] cannot inspect work"
      if runtime_alive "$tag" "$run" "$crew"; then alive=1; else alive=0; fi
      printf '%s\t%s\t%s\n' "$(date -u +%H:%M:%S)" "$state" "$alive" >>"$evidence/watch-$tag.tsv"
      [[ "$state" != needs_reconciliation ]] || : >"$evidence/.park-$tag"
      case "$state" in
        succeeded|failed|cancelled|expired)
          if ((alive)); then fail "[$tag] settled ($state) while its runtime was still alive"; fi
          : >"$evidence/.done-$tag" ;;
        *) pending=1 ;;
      esac
    done
    ((pending)) || return 0
    sleep 3
  done
  for spec in "$@"; do
    tag="${spec%%:*}"
    [[ -f "$evidence/.done-$tag" ]] || fail "[$tag] not settled within ${SETTLE_WAIT}s"
  done
  return 1
}

record_spool() { # tag run_id: names, receipts and the terminal record only, never output data
  local s; s="$(spool_of "$2")"
  {
    echo "# spool $s"; ls -l "$s" "$s/output" 2>&1 || true
    echo "# checkpoint"; cat "$s/output/checkpoint.json" 2>&1 || true; echo
    echo "# identity"; cat "$s/identity.json" 2>&1 || true; echo
    echo "# stop-requested"; cat "$s/stop-requested" 2>&1 || true; echo
    echo "# stop-confirmed"; cat "$s/stop-confirmed" 2>&1 || true; echo
    echo "# terminal record"; capture_record "$2" || true
  } >"$evidence/spool-$1.txt"
}

# capture_record RUN_ID prints the capture's terminal "exit" record as JSON.
capture_record() {
  python3 - "$(spool_of "$1")/output/events.jsonl" <<'PY'
import json, sys
found = None
def walk(v):
    global found
    if isinstance(v, dict):
        if v.get("kind") == "exit":
            found = {k: v.get(k) for k in ("sequence", "kind", "exit_code", "reason", "completed_at")}
        for x in v.values():
            walk(x)
for line in open(sys.argv[1]):
    try:
        walk(json.loads(line))
    except ValueError:
        pass
if found is None:
    sys.exit(1)
print(json.dumps(found))
PY
}

ts_le() { # A B: 0 when timestamp A <= B (RFC3339, any fraction)
  python3 - "$1" "$2" <<'PY'
import sys
from datetime import datetime
def t(s):
    s = s.rstrip("Z")
    if "." in s:
        a, b = s.split(".", 1); s = a + "." + b[:6]
    return datetime.fromisoformat(s)
sys.exit(0 if t(sys.argv[1]) <= t(sys.argv[2]) else 1)
PY
}

# assert_settled TAG ID RUN_ID EXPECT_REASON
assert_settled() {
  local tag="$1" id="$2" run="$3" expect="$4" detail terminal last_alive record reason completed
  work_json "$id" >"$evidence/work-$tag-final.json"
  detail="$(field 'd["state"]+" | "+d.get("state_reason","")' <"$evidence/work-$tag-final.json")"
  terminal="$(field 'd.get("terminal_at") or ""' <"$evidence/work-$tag-final.json")"
  record_spool "$tag" "$run"
  record="$(capture_record "$run" 2>/dev/null || true)"
  reason="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d["reason"], d["exit_code"])' "$record" 2>/dev/null || true)"
  completed="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["completed_at"])' "$record" 2>/dev/null || true)"
  last_alive="$(cat "$evidence/.alive-$tag" 2>/dev/null || true)"
  say "[$tag] final: $detail; terminal_at=$terminal; capture=$reason completed_at=$completed; runtime last seen alive=$last_alive"
  if [[ "$reason" == "$expect "* ]]; then pass "[$tag] capture recorded a confirmed end: $reason"; else fail "[$tag] capture reason '$reason', want '$expect'"; fi
  if [[ "$expect" == execution_cancelled ]]; then
    local exec_id
    exec_id="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["exec_id"])' "$(spool_of "$run")/identity.json" 2>/dev/null || true)"
    if [[ -n "$exec_id" ]] && python3 -c 'import sys; sys.exit(0 if open(sys.argv[1]).read() == "tree-stopped " + sys.argv[2] + "\n" else 1)' "$(spool_of "$run")/stop-confirmed" "$exec_id" 2>/dev/null; then
      pass "[$tag] stop receipt is exactly 'tree-stopped <launched exec id>'"
    else
      fail "[$tag] no exact stop receipt for the launched exec"
    fi
  fi
  # Server-side ordering: the capture's own end record precedes settlement.
  if [[ -n "$completed" && -n "$terminal" ]] && ts_le "$completed" "$terminal"; then
    pass "[$tag] server records: runtime end completed_at=$completed <= terminal_at=$terminal"
  else
    fail "[$tag] runtime end completed_at='$completed' not before terminal_at='$terminal'"
  fi
  # Host-side cross-check; its precondition is that the runtime was seen alive.
  if [[ -z "$last_alive" ]]; then
    fail "[$tag] precondition: the runtime was never observed alive"
  elif [[ -n "$terminal" ]] && ts_le "$last_alive" "$terminal"; then
    pass "[$tag] host cross-check: last seen alive $last_alive <= terminal_at $terminal"
  else
    fail "[$tag] terminal_at $terminal precedes last-seen-alive $last_alive"
  fi
}

slot_holders() { # prints the number of slot-holding work items server-wide
  local n=0 s
  for s in starting running needs_reconciliation; do
    n=$((n + $(cs work list --state "$s" -f json | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("items") or []))')))
  done
  echo "$n"
}

# Compare the CLI receipt to the actual user turn, not to another retry.
retry_message_id() {
  cs chat "$1" -f json | python3 -c '
import json, sys
users = [m for m in json.load(sys.stdin) if m["role"] == "user"]
if len(users) != 1 or users[0]["content"] != "Recovery probe retry: reply with one word." or not users[0]["id"]:
    sys.exit("expected precisely the original user turn")
print(users[0]["id"])'
}

# Only emit fixed phase names, durations and exit codes to the job log.
retry_step() {
  local phase_name="$1" started=$SECONDS rc=0
  shift
  say "phase=$phase_name begin"
  if [[ "$1" == cs ]]; then
    shift
    python3 "$here/chat_recovery_probe.py" cli "$binary" "$@" || rc=$?
  elif [[ "$1" == python3 ]]; then
    "$@" || rc=$?
  else
    "$@" 2>/dev/null || rc=$?
  fi
  say "phase=$phase_name exit=$rc elapsed=$((SECONDS-started))s"
  return "$rc"
}

# The CLI prints the duplicate receipt on stderr.
retry_send() { timeout 30s "$binary" run "$@" 2>&1; }

if ((retry_only)); then
  # Offline demo skips the CLI provision loop but creating its crews still
  # triggers server builds (including the demo's apt/npm postCreate). Use
  # the stock onboarding config and just one required adapter instead.
  unset CREWSHIP_TOKEN CREWSHIP_PROFILE CREWSHIP_WORKSPACE
  crew="chat-retry"
  agent="retry-agent"
  iid="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["instance_id"] or "")' "$dir/manifest.json")"
  [[ -n "$iid" ]] || die "missing installation identity"
  retry_step bootstrap python3 "$here/chat_recovery_probe.py" bootstrap "$dir"
  retry_step crew-create cs crew create --name "Chat retry" --slug "$crew" -f json >/dev/null
  retry_step agent-create cs agent create --name "Retry agent" --slug "$agent" --crew "$crew" \
    --cli-adapter CLAUDE_CODE --llm-provider ANTHROPIC --llm-model claude-haiku-5-5 \
    --timeout "$DEADLINE_SECS" -f json >/dev/null
  [[ "$(retry_step crew-lookup crew_of "$agent")" == "$crew" ]] || die "unexpected crew"
  # Like fence-restart, require a running container before sending. A cold
  # send can be parked for provisioning without creating any work item.
  retry_step crew-start cs crew start "$crew" --timeout 8m -f json >"$evidence/crew-start.json"
  ready="$(field 'd["container_id"] if d["status"] == "running" else ""' <"$evidence/crew-start.json")"
  [[ -n "$ready" && "$(container_of "$crew")" == "$ready" ]] || die "crew runtime not ready"
  retry_step adapter-image python3 "$here/chat_recovery_probe.py" image "$dir" "$crew" <"$evidence/crew-start.json"
  chat="$(retry_step chat-create cs chat create "$agent" -f json | field 'd["id"]')"
  [[ -n "$chat" ]] || die "missing chat"
  send=(--chat "$chat" --client-message-id "retry-$nonce")
  since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  work="$(start_turn "$agent" retry "$chat" "retry-$nonce")" || die "runtime never confirmed"
  original="$evidence/work-retry-original.json"
  run="$(python3 "$here/chat_recovery_probe.py" work "$work" "$chat" "" <"$original")"
  message="$(retry_message_id "$chat")"
  runtime_alive retry "$run" "$crew" || die "original Docker exec not live before restart"
  retry_step restart "$TW" restart "$name" >/dev/null
  if [[ -s "$evidence/retry.exit" ]]; then
    say "phase=sender-after-restart cli_exit=$(<"$evidence/retry.exit")"
  fi
  for phase in live settled; do
    if [[ "$phase" == live ]]; then
      runtime_alive retry "$run" "$crew" || die "original Docker exec did not survive restart"
    else
      watch_turns "retry:$work:$run:$crew" || die "original work did not settle"
      [[ "$(slot_holders)" == 0 ]] || die "execution slot still held"
    fi
    retry_step "$phase-retry" retry_send "$agent" "Recovery probe retry: reply with one word." --no-stream "${send[@]}" \
      >"$evidence/retry-$phase.txt"
    grep -Fq "this message was sent earlier (message $message); nothing ran again." "$evidence/retry-$phase.txt" || die "missing original receipt"
    if [[ "$phase" == live ]]; then
      runtime_alive retry "$run" "$crew" || die "exec ended before live retry completed"
    fi
    [[ "$(retry_message_id "$chat")" == "$message" ]] || die "user turn changed"
    cs chat queue list "$chat" -f json | python3 -c '
import json, sys
q = json.load(sys.stdin)
if q["chat_id"] != sys.argv[1] or q["items"] or q["credential_waits"]:
    sys.exit("unexpected queue after retry")' "$chat"
    cs work list --agent "$agent" --since "$since" -f json | python3 -c '
import json, sys
page = json.load(sys.stdin)
rows = [(w["id"], w["attempt_count"]) for w in page["items"] if w["session_id"] == sys.argv[2]]
if page.get("next_cursor") or rows != [(sys.argv[1], 1)]:
    sys.exit("expected only the original work item and attempt")' "$work" "$chat"
    verified="$(work_json "$work" | python3 "$here/chat_recovery_probe.py" work "$work" "$chat" "$original")" ||
      die "$phase retry changed the original work identity"
    pass "$phase retry: chat=$chat message=$message work=$work run=$verified"
  done
  exit 0
fi

say "seeding offline demo (no provider credential)"
cs seed --server "$CREWSHIP_SERVER" --offline-demo --skip-issues --setup-token-file "$dir/data/bootstrap-token" >"$evidence/seed.txt" 2>&1 || die "seed failed (see seed.txt)"
grep -viE 'password|token' "$evidence/seed.txt" >"$evidence/seed.redacted.txt" || true
rm -f "$evidence/seed.txt"

# --- phase A: lease expiry while the server is down ------------------------
A_DEADLINE=riley A_NATURAL=casey B_STANDARD=jamie
cs agent update "$A_DEADLINE" --timeout "$DEADLINE_SECS" >>"$LOG" 2>&1 || die "agent update $A_DEADLINE"
cs agent update "$A_NATURAL" --timeout "$LONG_SECS" >>"$LOG" 2>&1 || die "agent update $A_NATURAL"
cs agent update "$B_STANDARD" --timeout "$LONG_SECS" >>"$LOG" 2>&1 || die "agent update $B_STANDARD"
crew_deadline="$(crew_of "$A_DEADLINE")" crew_natural="$(crew_of "$A_NATURAL")" crew_standard="$(crew_of "$B_STANDARD")"
[[ "$crew_deadline" != "$crew_natural" && "$crew_natural" != "$crew_standard" && "$crew_deadline" != "$crew_standard" ]] \
  || die "scenario agents must be in three different crews ($crew_deadline/$crew_natural/$crew_standard)"

say "phase A: starting turns (deadline=$A_DEADLINE/${DEADLINE_SECS}s, natural=$A_NATURAL)"
id_dl="$(start_turn "$A_DEADLINE" lease-deadline)" || die "lease-deadline turn never confirmed its runtime"
id_nat="$(start_turn "$A_NATURAL" lease-natural)" || die "lease-natural turn never confirmed its runtime"
run_dl="$(run_id_of "$id_dl")" run_nat="$(run_id_of "$id_nat")"
say "lease-deadline work=$id_dl run=$run_dl; lease-natural work=$id_nat run=$run_nat"
for pair in "lease-deadline:$run_dl" "lease-natural:$run_nat"; do
  if [[ -f "$(spool_of "${pair#*:}")/identity.json" ]]; then pass "[${pair%%:*}] protected host capture owns the execution"; else die "[${pair%%:*}] no protected capture spool: legacy transport in use"; fi
done
runtime_alive lease-deadline "$run_dl" "$crew_deadline" || fail "[lease-deadline] runtime not observed alive before the restart"
runtime_alive lease-natural "$run_nat" "$crew_natural" || fail "[lease-natural] runtime not observed alive before the restart"
work_json "$id_dl" >"$evidence/work-lease-deadline-before.json"
work_json "$id_nat" >"$evidence/work-lease-natural-before.json"
say "slot-holding work items before restart: $(slot_holders)"

say "restart: SIGTERM, down ${LEASE_DOWN}s, same data dir (no reseed)"
"$TW" restart "$name" --down-seconds "$LEASE_DOWN" >>"$LOG" 2>&1 || die "restart failed"
python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print("restarts", d.get("restarts"), "restarted_at", d.get("restarted_at"), "instance_id", d.get("instance_id"))' "$dir/manifest.json" | tee -a "$LOG" >"$evidence/restart-1.txt"

for spec in "lease-deadline:$id_dl:$run_dl:$crew_deadline" "lease-natural:$id_nat:$run_nat:$crew_natural"; do
  IFS=: read -r tag id run crew <<<"$spec"
  parked=0
  for _ in $(seq 1 60); do
    if [[ "$(work_json "$id" | field 'd["state"]')" == needs_reconciliation ]]; then parked=1; break; fi
    sleep 2
  done
  work_json "$id" >"$evidence/work-$tag-parked.json"
  end_reason="$(field '(d.get("attempts") or [{}])[-1].get("end_reason","")' <"$evidence/work-$tag-parked.json")"
  if ((parked)) && [[ "$end_reason" == "lease expired in runtime phase"* ]]; then
    pass "[$tag] (1) lease expired across the restart: $end_reason"
  else
    fail "[$tag] (1) not parked by lease expiry (end_reason='$end_reason')"
  fi
  if runtime_alive "$tag" "$run" "$crew"; then
    pass "[$tag] (2) this exec's runtime still alive after restart; turn is needs_reconciliation, not settled"
  else
    fail "[$tag] (2) precondition: runtime already gone when the server came back"
  fi
done

# While parked with a live runtime, a second turn for the agent must be refused
# by work admission: no work item is created, and the server records the
# capacity refusal. (The chat client only sees the generic "failed to start a
# durable run"; that wording is #4881.)
probe_at="$(now_ns)"
cs run "$A_NATURAL" "Recovery probe: second turn while parked." --no-stream --timeout 60 >"$evidence/run-second-while-parked.txt" 2>&1 || true
sleep 2
created_second="$(cs work list --agent "$A_NATURAL" --since "${probe_at%%.*}Z" -f json | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("items") or []))')"
python3 - "$dir/server.log" "$probe_at" >"$evidence/second-turn-refusal.log" <<'PY' || true
import json, sys
from datetime import datetime
def t(s):
    s = s.rstrip("Z")
    if "." in s:
        a, b = s.split(".", 1); s = a + "." + b[:6]
    return datetime.fromisoformat(s)
since = t(sys.argv[2])
for line in open(sys.argv[1], errors="replace"):
    try:
        d = json.loads(line)
    except ValueError:
        continue
    if d.get("msg") == "failed to create durable run record" and t(d.get("time", "1970-01-01T00:00:00")) >= since:
        print(json.dumps({"time": d.get("time"), "msg": d.get("msg"), "error": d.get("error")}))
PY
nat_state="$(work_json "$id_nat" | field 'd["state"]')"
if [[ "$created_second" == 0 ]] && grep -q '429' "$evidence/second-turn-refusal.log" && grep -q 'capacity unavailable' "$evidence/second-turn-refusal.log" \
   && [[ "$nat_state" == needs_reconciliation ]] && runtime_alive lease-natural "$run_nat" "$crew_natural"; then
  pass "[lease-natural] (2) second turn refused by admission while the parked runtime runs: no work item created; server: $(head -1 "$evidence/second-turn-refusal.log")"
else
  fail "[lease-natural] (2) second turn: $created_second work item(s) created, refusal record '$(head -1 "$evidence/second-turn-refusal.log")', parked state $nat_state"
fi

watch_turns "lease-deadline:$id_dl:$run_dl:$crew_deadline" "lease-natural:$id_nat:$run_nat:$crew_natural" || true
assert_settled lease-deadline "$id_dl" "$run_dl" execution_cancelled
assert_settled lease-natural "$id_nat" "$run_nat" exited

slots="$(slot_holders)"
cs work list --open -f json >"$evidence/work-open-after-phase-a.json"
if [[ "$slots" == 0 ]]; then pass "(3) after phase A no work item holds an execution slot"; else fail "(3) $slots slot-holding item(s) remain after phase A"; fi

# --- phase S: standard restart (SIGTERM, start again at once) --------------
say "phase S: standard restart with a live turn on $B_STANDARD"
id_std="$(start_turn "$B_STANDARD" standard)" || die "standard turn never confirmed its runtime"
run_std="$(run_id_of "$id_std")"
if [[ -f "$(spool_of "$run_std")/identity.json" ]]; then pass "[standard] protected host capture owns the execution"; else die "[standard] legacy transport in use"; fi
runtime_alive standard "$run_std" "$crew_standard" || fail "[standard] runtime not observed alive before the restart"
"$TW" restart "$name" >>"$LOG" 2>&1 || die "standard restart failed"
python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print("restarts", d.get("restarts"), "restarted_at", d.get("restarted_at"))' "$dir/manifest.json" >"$evidence/restart-2.txt"
work_json "$id_std" >"$evidence/work-standard-after-restart.json"
std_state="$(field 'd["state"]' <"$evidence/work-standard-after-restart.json")"
if runtime_alive standard "$run_std" "$crew_standard"; then
  pass "[standard] this exec's runtime alive after restart; state $std_state"
else
  fail "[standard] precondition: runtime gone right after restart (state $std_state)"
fi
watch_turns "standard:$id_std:$run_std:$crew_standard" || true
assert_settled standard "$id_std" "$run_std" exited
if verdict="$(standard_parks_verdict "$evidence/work-standard-final.json")"; then
  pass "${verdict#PASS }"
else
  fail "${verdict#FAIL }"
fi
slots="$(slot_holders)"
if [[ "$slots" == 0 ]]; then pass "(3) after the standard restart no work item holds an execution slot"; else fail "(3) $slots slot-holding item(s) remain after the standard restart"; fi

# --- phase C: the server accepts and settles new work ----------------------
say "phase C: new turns on the recovered agents"
for agent in "$A_DEADLINE" "$A_NATURAL"; do
  if [[ "$agent" == "$A_DEADLINE" ]]; then crew="$crew_deadline"; else crew="$crew_natural"; fi
  cs agent update "$agent" --timeout "$DEADLINE_SECS" >>"$LOG" 2>&1 || true
  if id_new="$(start_turn "$agent" "new-$agent")"; then
    pass "(4) $agent admitted a new turn after recovery and its runtime started (work $id_new)"
    run_new="$(run_id_of "$id_new")"
    watch_turns "new-$agent:$id_new:$run_new:$crew" || true
    work_json "$id_new" >"$evidence/work-new-$agent-final.json"
    st="$(field 'd["state"]+" | "+d.get("state_reason","")' <"$evidence/work-new-$agent-final.json")"
    if [[ "$st" == succeeded* || "$st" == failed* ]]; then pass "(4) $agent new turn settled: $st"; else fail "(4) $agent new turn ended $st"; fi
    # A protected-capture turn ended by its deadline is handed over through
    # "protected host capture awaiting retained result" by design; only a
    # lease-expiry park would mean the recovered server lost the turn again.
    # Bound to the designed case: the handover park may come only once the
    # turn's own deadline (claim time + DEADLINE_SECS) has passed, and the turn
    # must then carry a confirmed forced end (exact receipt, ordering).
    parks="$(field '"; ".join(e["reason"] for e in d["events"] if e["to_state"] == "needs_reconciliation")' <"$evidence/work-new-$agent-final.json")"
    claimed_at="$(field '[e["at"] for e in d["events"] if e["to_state"] == "starting"][-1]' <"$evidence/work-new-$agent-final.json")"
    park_at="$(field '([e["at"] for e in d["events"] if e["to_state"] == "needs_reconciliation"] or [""])[-1]' <"$evidence/work-new-$agent-final.json")"
    earliest="$(python3 -c 'import sys; from datetime import datetime, timedelta; s=sys.argv[1].rstrip("Z"); a,b=(s.split(".",1)+["0"])[:2]; t=datetime.fromisoformat(a+"."+b[:6])+timedelta(seconds=int(sys.argv[2])); print(t.isoformat()+"Z")' "$claimed_at" "$DEADLINE_SECS")"
    if [[ "$parks" == "protected host capture awaiting retained result" ]] && ts_le "$earliest" "$park_at"; then
      pass "(4) $agent new turn: deadline handover at $park_at, not before claim+${DEADLINE_SECS}s ($earliest)"
    else
      fail "(4) $agent new turn parked '${parks:-never}' at '${park_at}', want the retained handover no earlier than $earliest"
    fi
    assert_settled "new-$agent" "$id_new" "$run_new" execution_cancelled
  else
    fail "(4) $agent did not admit a new turn after recovery"
  fi
done
slots="$(slot_holders)"
cs work list -f json >"$evidence/work-all-final.json"
if [[ "$slots" == 0 ]]; then pass "(3) at the end no work item holds an execution slot"; else fail "(3) $slots slot-holding item(s) remain at the end"; fi
rm -f "$evidence"/.park-* "$evidence"/.alive-* "$evidence"/.done-* "$evidence"/.sids-*
