#!/usr/bin/env bash
# acceptance-macos-sleep-lock.sh — an edit lock of Word or Sheet ends while the
# Mac sleeps (internal/mooring/owner_clock_darwin.go).
#
#   scripts/acceptance-macos-sleep-lock.sh                   rehearsal, the Mac stays awake
#   scripts/acceptance-macos-sleep-lock.sh --sleep-this-mac  PUTS THIS MAC TO SLEEP
#
# With --sleep-this-mac everything running on the computer stops until somebody
# wakes it, so use a Mac nobody works on. Let it sleep for at least two minutes,
# then wake it by hand. The check takes a lock of 45 seconds in a temporary
# database, sleeps, and after waking expects: the old holder cannot write or
# renew, a new holder can. Waking too early reports "inconclusive", not success.
# It needs no administrator rights and no running Crewship.
set -euo pipefail

mode=rehearse
case "${1:-}" in
  "") ;;
  --sleep-this-mac) mode=1 ;;
  *) sed -n '2,15p' "$0"; exit 2 ;;
esac
[ "$(uname -s)" = Darwin ] || { echo "This check needs macOS." >&2; exit 2; }
cd "$(dirname "$0")/.."

# Built first, so that nothing but the check itself runs around the sleep.
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
CGO_ENABLED=0 go test -tags manual_sleep -c -o "$dir/check" ./internal/mooring

if [ "$mode" = 1 ]; then
  echo "This Mac goes to sleep in 10 seconds. Ctrl+C stops it. Wake it after two minutes or more."
  sleep 10
fi
cd internal/mooring
out=$(CREWSHIP_SLEEP_THIS_MAC=$mode "$dir/check" -test.run '^TestDarwinEditLockEndsWhileTheMacSleeps$' -test.v -test.count=1 -test.timeout=0 2>&1) && status=0 || status=$?
echo "$out"
if [ "$status" != 0 ] || ! grep -q '^--- PASS: TestDarwinEditLockEndsWhileTheMacSleeps' <<<"$out"; then
  echo "FAILED"
  exit 1
fi
if [ "$mode" = 1 ]; then echo "PASSED across a real sleep"; else echo "REHEARSED only: the Mac did not sleep"; fi
