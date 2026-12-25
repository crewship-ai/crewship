#!/usr/bin/env python3
"""Fail closed on missing or non-successful jobs; permit only planned skips."""
import importlib.util
import json
import os
from pathlib import Path
import sys

from plan import verified_reuse

GO = {'cli-subprocess-race', 'go', 'go-test', 'go-race', 'go-race-backup', 'go-race-cli-shards', 'go-race-cli', 'go-race-api-template', 'go-race-api', 'go-race-api-shards', 'go-platforms', 'go-lint', 'go-shuffle', 'managed-environments'}
CODE = {'mooring-actual', 'mooring', 'image', 'binary', 'frontend', 'frontend-test', 'frontend-test-types', 'frontend-test-shards', 'harness-pr', 'cli-command-smoke', 'onboarding-default-boots', 'pages-apps', 'playwright-pr', 'onboarding-journey'}
# Word and Sheet packages and their browser gate (#5362): required with any code change.
CRAFT = {'craft-package', 'craft-compile', 'craft-join', 'craft-packages-build', 'craft-server', 'craft-packages', 'craft-concurrency', 'craft-demo'}
PARITY = {'go-parity': 'go_parity', 'frontend-parity': 'frontend_parity', 'docs-inventory': 'docs_inventory'}
ALWAYS = {'changes', 'merge-conflict-markers', 'shell'}
# Expensive lanes a pull request may skip (plan output full=false, #4752).
# Any other event must plan and pass them: a reduced plan fails closed there.
FULL = {'go-platforms', 'go-race', 'go-race-backup', 'go-race-cli-shards', 'go-race-cli', 'go-race-api-template', 'go-race-api-shards', 'go-race-api', 'cli-subprocess-race', 'go-shuffle', 'mooring-actual'}


def failures(needs, event=None):
    required = ALWAYS | GO | CODE | PARITY.keys() | {'release-rehearsal'} | CRAFT
    errors = [f'{name}: missing result' for name in sorted(required - needs.keys())]
    plan = needs.get('changes', {}).get('outputs', {})
    if any(plan.get(k) not in ('true', 'false') for k in ('code', 'go', 'release', 'craft', 'full', *PARITY.values())):
        errors.append('missing or invalid change plan')
    if plan.get('full') == 'false' and event != 'pull_request':
        errors.append(f'reduced matrix is only allowed on pull_request, not {event}')
    reused = verified_reuse(plan)
    for name in sorted(required & needs.keys()):
        expected = 'success'
        if (name in GO and plan.get('go') == 'false') or (name in CODE | CRAFT and plan.get('code') == 'false'):
            expected = 'skipped'
        if name in PARITY and plan.get(PARITY[name]) == 'false':
            expected = 'skipped'
        if name == 'release-rehearsal' and plan.get('release') == 'false':
            expected = 'skipped'
        if name in FULL and plan.get('full') == 'false':
            expected = 'skipped'
        if name in reused:
            expected = 'skipped'
        actual = needs[name].get('result')
        if actual != expected:
            errors.append(f'{name}: expected {expected}, got {actual}')
    if plan.get('code') == 'true':
        for job, output, expected in (
            ('craft-packages', 'shard', 'editors'),
            ('craft-concurrency', 'shard', 'concurrency'),
            ('craft-demo', 'first', '1/2'),
            ('craft-demo', 'second', '2/2'),
        ):
            if needs.get(job, {}).get('outputs', {}).get(output) != expected:
                errors.append(f'{job}: missing or wrong shard {expected}')
    return errors


def require_native_coverage(directory, expected_sha, run_id):
    if not expected_sha or not run_id:
        raise ValueError("missing native workflow identity")
    platforms = ("linux-arm64", "macos-arm64")
    paths = {(platform, index): directory / f"native-coverage-{platform}-{index}-{expected_sha}" / "platform-shard.json"
             for platform in platforms for index in range(3)}
    if set(directory.rglob("platform-shard.json")) != set(paths.values()):
        raise ValueError("need one receipt from each native worker")
    prefix = "github.com/crewship-ai/crewship/"
    cli, api = prefix + "cmd/crewship", prefix + "internal/api"

    def valid_packages(values):
        # Sorting a JSON object would silently treat its keys as passed packages.
        return isinstance(values, list) and bool(values) and all(
            isinstance(p, str) and p.startswith(prefix) and len(p) > len(prefix)
            and not any(c.isspace() for c in p) for p in values
        )

    for platform in platforms:
        parts = []
        shards = [json.loads(paths[platform, i].read_text()) for i in range(3)]
        inventory = shards[0]["inventory"]
        if (not valid_packages(inventory) or len(inventory) < 90 or len(set(inventory)) != len(inventory)
                or cli not in inventory or api not in inventory):
            raise ValueError(f"{platform}: invalid Go inventory")
        seen = []
        for index, shard in enumerate(shards):
            if (any(type(shard[key]) is not int for key in ("index", "count", "attempt"))
                    or shard["index"] != index or shard["count"] != 3 or shard["platform"] != platform
                    or shard["source_sha"] != expected_sha or shard["run_id"] != run_id
                    or not 1 <= shard["attempt"] <= int(os.environ["GITHUB_RUN_ATTEMPT"])):
                raise ValueError(f"{platform}: wrong native worker or workflow identity")
            selected = shard["selected"]
            if (shard["inventory"] != inventory or not valid_packages(selected)
                    or not valid_packages(shard["completed"]) or sorted(shard["completed"]) != sorted(selected)):
                raise ValueError(f"{platform}: inconsistent inventory or completion evidence")
            if shard["cli_build"] is not (cli in selected):
                raise ValueError(f"{platform}: unexpected CLI build receipt")
            if index in (0, 2):
                part = shard.get("api")
                if (not isinstance(part, dict) or part.get("platform") != platform
                        or part.get("attempt") != shard["attempt"]):
                    raise ValueError("missing or inconsistent native API part")
                parts.append(part)
            elif "api" in shard:
                raise ValueError("unexpected API part on native worker")
            seen.extend(selected)
        require_native_api_coverage(parts, expected_sha, run_id, api, platform)
        seen.append(api)
        if sorted(seen) != sorted(inventory):
            raise ValueError(f"{platform}: packages are missing or duplicated")
        print(f"{platform}: all {len(inventory)} packages covered exactly once")


def require_native_api_coverage(parts, expected_sha, run_id, api, platform):
    helper = shard_helpers()
    _, total = helper.validate_manifests(parts, 2, expected_sha, expected_package=api, run_id=run_id)
    names = [name for part in parts for name in part["selected"]]
    _, expected = helper.partition("\n".join(names), 2, adjacent=True, package=api)
    skipped = 0
    for index, part in enumerate(parts):
        skips = part["skipped"]
        if (any(type(part[key]) is not int for key in ("index", "count", "attempt", "inventory_count"))
                or type(part["seconds"]) not in (int, float) or part["index"] != index
                or part["selected"] != expected[index] or not isinstance(skips, list)
                or len(skips) != len(set(skips)) or not set(skips) < set(part["selected"])):
            raise ValueError("invalid native API assignment or outcomes")
        skipped += len(skips)
    slowest = max(part["seconds"] for part in parts)
    print(f"{platform} internal/api: {total} parents covered exactly once, {total - skipped} passed, "
          f"{skipped} skipped, slowest part {slowest:.3f}s (target <=1080s)")


def shard_helpers():
    path = Path(__file__).with_name('api-race-shard.py')
    spec = importlib.util.spec_from_file_location('race_shard', path)
    shard = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(shard)
    return shard


def require_database_coverage(directory, expected_sha, run_id):
    require_plain_coverage(directory, expected_sha, run_id, 'database', (0, 4, 5))


def require_plain_coverage(directory, expected_sha, run_id, package, workers):
    if not expected_sha or not run_id:
        raise ValueError('missing workflow identity')
    # One stable artifact per worker. A partial rerun replaces just its worker,
    # so successful peers can belong to an earlier attempt of this same run.
    paths = [directory / f'go-test-{worker}-{expected_sha}' / f'{package}/{package}-shard.json' for worker in workers]
    if set(directory.rglob(f'{package}-shard.json')) != set(paths):
        raise ValueError(f'expected {package} receipts from Go test workers {workers}')
    receipts = [json.loads(path.read_text()) for path in paths]
    skipped = 0
    for index, row in enumerate(receipts):
        if (any(type(row[key]) is not int for key in ('index', 'count', 'attempt', 'inventory_count'))
                or type(row['seconds']) not in (int, float)):
            raise ValueError(f'invalid {package} shard metadata')
        if row['index'] != index or not 1 <= row['attempt'] <= int(os.environ['GITHUB_RUN_ATTEMPT']):
            raise ValueError(f'wrong {package} shard or attempt')
        skips = row['skipped']
        if (not isinstance(row['selected'], list) or not isinstance(skips, list)
                or len(skips) != len(set(skips)) or not set(skips) < set(row['selected'])):
            raise ValueError(f'invalid {package} test outcomes')
        skipped += len(skips)
    shard = shard_helpers()
    path = shard.MODULE + '/internal/' + package
    _, total = shard.validate_manifests(receipts, len(workers), expected_sha,
                                        expected_package=path, run_id=run_id)
    # The inventory fingerprint sorts all names, so it cannot bind a test to its worker.
    inventory = '\n'.join(name for row in receipts for name in row['selected'])
    _, expected = shard.plain_partition(inventory, len(workers), path)
    if [row['selected'] for row in receipts] != expected:
        raise ValueError(f'wrong {package} test assignment')
    slowest = max(row['seconds'] for row in receipts)
    print(f'internal/{package}: {total} parents covered exactly once, {total - skipped} passed, '
          f'{skipped} skipped, slowest shard {slowest:.3f}s (target <=720s)')


def require_backup_coverage(directory, expected_sha, run_id):
    if not expected_sha or not run_id:
        raise ValueError('missing workflow identity')
    shard = shard_helpers()
    receipts = [json.loads(path.read_text()) for path in sorted(directory.rglob('api-race-shard.json'))]
    _, total = shard.validate_manifests(receipts, 2, expected_sha,
                                        expected_package=shard.BACKUP_PACKAGE, run_id=run_id)
    print(f'internal/backup: all {total} top-level tests covered exactly once')


if __name__ == '__main__':
    needs = json.loads(os.environ['CI_NEEDS'])
    errors = failures(needs, os.environ.get('GITHUB_EVENT_NAME'))
    if not errors:
        for job, directory, verify in (
            ('go-test', 'ci-database-tests', require_database_coverage),
            ('go-platforms', '.ci-native-platforms', require_native_coverage),
            ('go-race-backup', '.ci-backup-race', require_backup_coverage),
        ):
            if needs[job]['result'] != 'success':
                continue
            try:
                if job == 'go-test':
                    directory = Path(os.environ['RUNNER_TEMP']) / directory
                    require_plain_coverage(directory, os.environ['GITHUB_SHA'], os.environ['GITHUB_RUN_ID'],
                                           'api', range(6))
                verify(Path(directory), os.environ['GITHUB_SHA'], os.environ['GITHUB_RUN_ID'])
            except (KeyError, OSError, TypeError, ValueError) as error:
                errors.append(f'{job}: {error}')
    for error in errors:
        print(f'::error::{error}')
    sys.exit(bool(errors))
