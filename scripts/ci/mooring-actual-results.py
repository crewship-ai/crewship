#!/usr/bin/env python3
"""Fail closed when an explicitly selected actual Go test did not execute.

Consumes go test -json output after the test process exits. Package success,
cached output, zero matches and skipped integration tests are not evidence of
actual execution. The caller must also preserve the go process exit status.
"""

import argparse
import json
import re
from pathlib import Path


QUIET = "TestMooringHTTPActualLateRenewalReopensQuietRecipients"
STAGES = frozenset("""
    gate-watch.reopen transition.binding transition.close-obsolete transition.retire transition.reconnect
    transition.open-id transition.join-id transition.join-encode transition.prepare-open transition.send-open
    control.delivery control.output control.owner-acquire control.owner-renew control.ticket control.unknown
    host.close management.decode management.frame management.joined-capture management.joined-complete
    management.joined-queue management.mutation-queue management.next-control management.output-envelope
    management.output-queue management.panic mutation.panic mutation.status mutation.submit mutation.unknown
    output.frame output.joined-complete output.joined-continuation output.panic reader.child-id-reuse
    reader.control-budget reader.read reader.reply-correlation reader.validate runtime.done runtime.failure
""".split())


def quiet_diagnostic(output, fields):
    """Keep only closed categories and bounded numbers. Never echo Go output."""
    if not isinstance(output, str) or len(output) > 1024:
        return
    match = re.fullmatch(r"(?:mooring_[a-z0-9_]+|runtime_[a-z0-9_]+|rpc_prepare_rust_linux|migrateddb_evidence)_test\.go:([0-9]{1,6}): (.+)", output.strip())
    if not match:
        return
    fields["line"] = match[1]
    text = match[2]
    phase = re.fullmatch(r"phase (bootstrap|joined|SDK-originals-generated|original-groups-sent|peer-disconnected|receive-failed|socket-receipts-captured) elapsed=[0-9.hmsµ]+", text)
    if phase:
        fields["phase"] = phase[1]
    if text.startswith("first host failure stage=") or text.startswith("runtime error="):
        stage = text.rpartition(" stage=")[2]
        if stage in STAGES:
            fields["host" if text.startswith("first ") else "runtime"] = stage
    receipt = re.fullmatch(r"actual receipt/peer original-(own|peer)-request updates=([0-9]{1,5}) submitsAccepted=([0-9]{1,5}): (.+)", text)
    if receipt:
        reason = "eof" if receipt[4] == "EOF" else "timeout" if receipt[4].endswith("i/o timeout") else "other"
        fields.update(recipient=receipt[1], updates=receipt[2], accepted=receipt[3], reason=reason)


def verify(lines, package, expected):
    if not expected or len(expected) != len(set(expected)):
        raise ValueError("expected tests must be nonempty and unique")
    runs = {name: 0 for name in expected}
    passes = {name: 0 for name in expected}
    package_passes = 0
    diagnostics = {name: {} for name in expected}
    for line in lines:
        event = json.loads(line)
        if not isinstance(event, dict) or event.get("Package") != package:
            raise ValueError("unexpected Go event package")
        action = event.get("Action")
        name = event.get("Test")
        top = name.split("/", 1)[0] if name else None
        diagnostic = diagnostics.get(top)
        if action == "output" and diagnostic is not None:
            quiet_diagnostic(event.get("Output"), diagnostic)
        if action == "fail" and diagnostic:
            detail = " ".join(f"{key}={value}" for key, value in diagnostic.items())
            raise ValueError(f"non-execution or failure: {top}: fail ({detail})")
        if action in {"fail", "skip"}:
            raise ValueError(f"non-execution or failure: {name or package}: {action}")
        if not name:
            if action == "pass":
                package_passes += 1
            if event.get("Cached"):
                raise ValueError("cached integration result")
            continue
        if top not in runs:
            raise ValueError(f"unexpected test: {name}")
        if name == top and action == "run":
            runs[top] += 1
        if name == top and action == "pass":
            passes[top] += 1
    if package_passes != 1:
        raise ValueError("missing or duplicate package completion")
    if any(runs[name] != 1 or passes[name] != 1 for name in expected):
        raise ValueError("missing, duplicated or incomplete actual test execution")
    return {"package": package, "executed": sorted(expected), "skipped": 0}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--package", required=True)
    parser.add_argument("--test", action="append", required=True)
    parser.add_argument("events", type=Path)
    args = parser.parse_args()
    try:
        with args.events.open(encoding="utf-8") as events:
            result = verify(events, args.package, args.test)
    except (OSError, ValueError, TypeError) as error:
        parser.exit(1, f"actual test qualification failed: {error}\n")
    print(json.dumps(result, sort_keys=True))


if __name__ == "__main__":
    main()
