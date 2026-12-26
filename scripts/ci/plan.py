#!/usr/bin/env python3
"""Conservative CI routing. Unknown inputs always require the full Go suite."""
import json
import os
import re
from pathlib import PurePosixPath
import subprocess
import sys


# Keep the allowlist inside the inventory-protected change plan. Each block maps
# workflow job IDs to every concrete job required in the same queue attempt.
BLOCKS = {
    'ui': {
        'frontend-test-types': ['Frontend test types and artifact security'],
        'frontend-test-shards': [f'Frontend Test (partition {i})' for i in range(1, 5)],
        'frontend-test': ['Frontend Test'],
        'mooring-actual': ['Mooring ALL actual native SQL and HTTP/WS cases'],
    },
    'go': {
        'go-race': [f'Go Race (shard {i})' for i in range(3)],
        'managed-environments': ['Managed environment Docker conformance'],
        'cli-subprocess-race': ['CLI subprocess race boundaries'],
    },
}
WORKFLOWS = {'ci.yml': 'CI Result', 'codeql.yml': 'CodeQL Result',
             'security.yml': 'Security Result', 'ci-inventory.yml': 'inventory'}


def api(path):
    return json.loads(subprocess.check_output(['gh', 'api', path], timeout=10))


def complete_page(response, key):
    rows = response[key]
    if not isinstance(rows, list) or response['total_count'] != len(rows):
        raise ValueError('incomplete ' + key)
    return rows


def successful(row):
    return row['status'] == 'completed' and row['conclusion'] == 'success'


def queue_evidence(repo, sha, get):
    if not re.fullmatch('[0-9a-f]{40}', sha):
        raise ValueError('invalid SHA')
    root = f'repos/{repo}'
    branch = None
    attempts = {}
    for workflow, result in WORKFLOWS.items():
        path = f'{root}/actions/workflows/{workflow}/runs?event=merge_group&head_sha={sha}&per_page=100'
        runs = complete_page(get(path), 'workflow_runs')
        run = max(runs, key=lambda r: (r['id'], r['run_attempt']))
        number, attempt = run['id'], run['run_attempt']
        if (type(number) is not int or number < 1 or type(attempt) is not int or attempt < 1
                or run['repository']['full_name'] != repo or run['head_repository']['full_name'] != repo
                or run['path'] != '.github/workflows/' + workflow or run['event'] != 'merge_group'
                or run['head_sha'] != sha or not successful(run)
                or not run['head_branch'].startswith('gh-readonly-queue/main/')
                or (branch is not None and run['head_branch'] != branch)):
            raise ValueError('unverified run for ' + workflow)
        branch = run['head_branch']
        attempts[workflow] = f'{number}/{attempt}'
        path = f'{root}/actions/runs/{number}/attempts/{attempt}/jobs?per_page=100'
        jobs = complete_page(get(path), 'jobs')
        passed = set()
        seen = set()
        for job in jobs:
            name = job['name']
            if (job['run_id'] != number or job['run_attempt'] != attempt or job['head_sha'] != sha
                    or name in seen):
                raise ValueError('ambiguous jobs for ' + workflow)
            seen.add(name)
            if successful(job):
                passed.add(name)
        if result not in passed:
            raise ValueError('unverified ' + result)
        if workflow == 'ci.yml':
            ci = passed
        if workflow == 'ci-inventory.yml':
            inventory_id = number

    # Status history is newest first. A manual approval has a different run
    # and cannot stand in for the queue's own inventory inspection.
    statuses = get(f'{root}/commits/{sha}/statuses?per_page=100')
    guard = next(s for s in statuses if s['context'] == 'CI Inventory Guard')
    if (guard['state'] != 'success' or guard['creator']['id'] != 41898282
            or guard['creator']['login'] != 'github-actions[bot]'
            or guard['description'] != 'unchanged controls'
            or guard['target_url'] != f'https://github.com/{repo}/actions/runs/{inventory_id}'):
        raise ValueError('unverified inventory status')

    proof = ','.join(f'{key}={value}' for key, value in attempts.items())
    return {block: proof for block, lanes in BLOCKS.items()
            if all(name in ci for names in lanes.values() for name in names)}


def main_push():
    return os.environ.get('GITHUB_EVENT_NAME') == 'push' and os.environ.get('GITHUB_REF') == 'refs/heads/main'


def plan_reuse():
    try:
        evidence = queue_evidence(os.environ['GITHUB_REPOSITORY'], os.environ['GITHUB_SHA'], api)
    except (OSError, subprocess.SubprocessError, KeyError, TypeError, ValueError, StopIteration, AttributeError) as exc:
        # Never let an unavailable API prevent normal push coverage.
        print(f'Queue evidence unavailable ({type(exc).__name__}). Running all push jobs.')
        return
    with open(os.environ['GITHUB_OUTPUT'], 'a') as out:
        for block, proof in evidence.items():
            print(f'reuse_{block}={proof}', file=out)
    with open(os.environ['GITHUB_STEP_SUMMARY'], 'a') as summary:
        print('### Merge queue evidence for', os.environ['GITHUB_SHA'], file=summary)
        for block, lanes in BLOCKS.items():
            if block in evidence:
                print(f'- {block} run/attempt {evidence[block]}', file=summary)
                for names in lanes.values():
                    print('  - ' + ', '.join(names), file=summary)
            else:
                print(f'- {block} runs on push', file=summary)


def verified_reuse(plan):
    requested = {key: plan['reuse_' + key] for key in BLOCKS if plan.get('reuse_' + key)}
    if not requested:
        return set()
    if not main_push() or any(plan.get(k) != 'true' for k in ('full', 'code', 'go')):
        raise ValueError('unexpected queue reuse')
    # A rerun may have invalidated the proof after planning. Fail CI Result
    # rather than accepting a skipped job or substituting a different run.
    current = queue_evidence(os.environ['GITHUB_REPOSITORY'], os.environ['GITHUB_SHA'], api)
    if any(current.get(key) != proof for key, proof in requested.items()):
        raise ValueError('queue evidence changed during push')
    return {job for key in requested for job in BLOCKS[key]}


def release_changed(paths):
    return any(path in {'Dockerfile', '.goreleaser.yml', 'go.mod', 'go.sum', 'package.json', 'pnpm-lock.yaml'}
               or path.startswith(('packaging/', 'scripts/ci/', '.github/workflows/', '.github/actions/')) for path in paths)


# Docs may contain executable/build inputs. Only prose and display assets are
# safe to skip; an unknown extension under docs/ is still an unknown input.
DOC_EXTENSIONS = {'.md', '.mdx', '.txt', '.svg', '.png', '.jpg', '.jpeg', '.gif', '.webp', '.avif', '.ico'}
DOC_ROOT_FILES = {'README.md', 'CHANGELOG.md', 'LICENSE', 'CONTRIBUTING.md', 'AGENTS.md', 'CODEX.md'}
GO_DOC_TESTS = {
    'docs/configuration/providers.mdx': 'cmd/crewship/cmd_start_provider_order_test.go',
    'docs/configuration/artifacts.mdx': 'internal/config/docs_artifacts_example_test.go',
    'docs/api-reference/openapi.mdx': 'scripts/docs-inventory/main_test.go',
    'docs/guides/migrations.mdx': 'internal/pipeline/waitpoint_migration_guide_test.go',
    'docs/guides/docker-socket-proxy.mdx': 'scripts/docker-api-surface/main_test.go',
}
FRONTEND_DOC_TESTS = {
    'docs/api-reference/websocket.mdx': 'hooks/__tests__/realtime-allowlist-docs-parity.test.ts',
    'docs/guides/chat-telemetry.mdx': 'lib/__tests__/telemetry-call-sites.test.ts',
}
GO_PARITY_INPUTS = {
    *GO_DOC_TESTS,
    'lib/crew-icons.ts', 'lib/colors.ts', 'lib/notification-categories.ts',
    'components/features/admin/backups/backups-model.ts',
}
FRONTEND_PARITY_INPUTS = set(FRONTEND_DOC_TESTS)


# Expensive lanes (verdict.FULL: macOS/arm64, race, shuffle, all actual
# Mooring cases) run in the merge queue and on main, not twice per PR (#4752).
# A pull request still runs them when it changes CI control, dependency or
# release inputs, or carries this label when its run is created (labels
# added later need a new push: re-runs reuse the original event payload).
FULL_CI_LABEL = 'full-ci'


def full_matrix(event_name, paths, labels):
    if event_name != 'pull_request':
        return True
    return release_changed(paths) or FULL_CI_LABEL in labels


# Changes to the Craft recipe or its build controls force a rebuild even on
# an exact cache hit. CI Result only reads the results after both Craft jobs.
# Changes to its verdict still require the full matrix. Every code change
# exercises the host, installation and browser checks (#5315, #5362).
CRAFT_PREFIXES = ('tools/craft-components/',)
CRAFT_FILES = {
    'scripts/build-craft-components.py', 'scripts/test_build_craft_components.py', 'scripts/build-mooring-runtime.py',
    'mooring/build-tools.json', 'scripts/check-craft-packages.sh', 'scripts/ci/craft-catalog-pins.sh',
    '.github/workflows/release.yml', 'scripts/ci/plan.py',
}
CI_WORKFLOW = '.github/workflows/ci.yml'
# Only these independent job bodies may change without invalidating Craft.
# Keep new jobs, shared inputs, job names and the whole Craft dependency chain.
CRAFT_INDEPENDENT_JOBS = {'go-lint', 'managed-environments', 'playwright-pr'}


def craft_workflow_changed(base, head):
    if not base or not head:
        return True
    try:
        import yaml
    except ImportError:
        return True

    def controls(ref):
        source = subprocess.check_output(['git', 'show', f'{ref}:{CI_WORKFLOW}']).decode()
        # An anchor in an otherwise unrelated job can supply Craft settings.
        if any(isinstance(t, (yaml.AnchorToken, yaml.AliasToken)) for t in yaml.scan(source)):
            raise ValueError('shared YAML nodes')
        workflow = yaml.compose(source, Loader=yaml.BaseLoader)
        if not isinstance(workflow, yaml.MappingNode):
            raise ValueError('missing workflow')
        jobs, = [v for k, v in workflow.value if k.value == 'jobs']
        if not isinstance(jobs, yaml.MappingNode):
            raise ValueError('missing jobs')
        # Slice the original text so scalar coercion or YAML reformatting
        # can never hide a change to the protected parts.
        seen = set()
        for key, body in reversed(jobs.value):
            if not isinstance(key, yaml.ScalarNode) or key.value in seen or not isinstance(body, yaml.MappingNode):
                raise ValueError('ambiguous job')
            seen.add(key.value)
            if key.value in CRAFT_INDEPENDENT_JOBS:
                source = source[:body.start_mark.index] + source[body.end_mark.index:]
        return source

    try:
        # Match the three-dot diff in changed_paths, including stale PRs.
        start, = subprocess.check_output(['git', 'merge-base', '--all', base, head], text=True).splitlines()
        return controls(start) != controls(head)
    except (OSError, ValueError, RecursionError, subprocess.CalledProcessError, yaml.YAMLError):
        return True


def craft_changed(paths, base=None, head=None):
    # Match the package cache key. A guide edit must not force a cache hit to rebuild.
    return (any(path in CRAFT_FILES or
                (path.startswith(CRAFT_PREFIXES) and path != 'tools/craft-components/README.md')
                for path in paths)
            or CI_WORKFLOW in paths and craft_workflow_changed(base, head))


def push_craft(name, event):
    """Whether a run without a pull request or merge group diff needs the
    Craft packages. Only a push with a computable before/after diff can rule
    them out; a new branch, a forced push, a dispatch or an unreadable diff
    cannot."""
    before, after = event.get('before'), event.get('after')
    if (name != 'push' or event.get('forced') or not isinstance(before, str) or not isinstance(after, str)
            or not re.fullmatch(r'[0-9a-f]{40}', before) or not re.fullmatch(r'[0-9a-f]{40}', after)
            or set(before) == {'0'}):
        return True
    try:
        return craft_changed(changed_paths(before, after), before, after)
    except (subprocess.CalledProcessError, OSError):
        return True


def changed_paths(base, head):
    # Rename detection can hide a deleted runtime input behind its new docs
    # path. Emit both paths so routing retains the source-side requirements.
    return [p for p in subprocess.check_output([
        'git', 'diff', '--no-renames', '--name-only', '-z', f'{base}...{head}',
    ]).decode().split('\0') if p]


def classify(paths):
    code = go = False
    for path in paths:
        if (path.startswith('docs/') and PurePosixPath(path).suffix.lower() in DOC_EXTENSIONS) or path in DOC_ROOT_FILES:
            continue
        # Release-note fragments (#4751) are CHANGELOG.md prose split per PR.
        if PurePosixPath(path).parent == PurePosixPath('changelog.d') and path.endswith('.md'):
            continue
        code = True
        if path.startswith(('app/', 'components/', 'hooks/', 'lib/', 'stores/', 'public/', 'e2e/')) or path in {'next.config.ts', 'tsconfig.json', 'vitest.config.ts', 'postcss.config.mjs', 'eslint.config.mjs'}:
            continue
        # Markdown outside documentation can be embedded runtime data/skills.
        # Dependency, workflow, Docker, scripts and unrecognised paths run all.
        go = True
    return {
        'code': code, 'go': go,
        # Full suites already execute these tests. Dedicated lanes restore
        # cross-language evidence only when the full owning suite is skipped.
        'go_parity': not go and bool(set(paths) & GO_PARITY_INPUTS),
        'frontend_parity': not code and bool(set(paths) & FRONTEND_PARITY_INPUTS),
        'docs_inventory': not go and any(
            (path.startswith('docs/') and PurePosixPath(path).suffix.lower() in {'.md', '.mdx'})
            or path == 'CONTRIBUTING.md' for path in paths),
    }


def main():
    event = json.load(open(os.environ['GITHUB_EVENT_PATH']))
    name = os.environ['GITHUB_EVENT_NAME']
    if name == 'pull_request':
        base, head = event['pull_request']['base']['sha'], event['pull_request']['head']['sha']
    elif name == 'merge_group':
        base, head = event['merge_group']['base_sha'], event['merge_group']['head_sha']
    else:
        base = head = None
    # Pushes, including docs-only commits, get complete evidence for publication.
    if base:
        paths = changed_paths(base, head)
        result = classify(paths)
        result['release'] = release_changed(paths)
        result['craft'] = craft_changed(paths, base, head)
    else:
        paths = ['unknown/full-suite']
        result = classify(paths)
        result['release'] = name == 'workflow_dispatch'
        # Use the push diff only for Craft cache reuse. Keep every other suite complete.
        result['craft'] = push_craft(name, event)
    labels = [label.get('name') for label in event.get('pull_request', {}).get('labels', [])]
    result['full'] = full_matrix(name, paths, labels)
    with open(os.environ['GITHUB_OUTPUT'], 'a') as out:
        for key, value in result.items():
            print(f'{key}={str(value).lower()}', file=out)
    print(json.dumps(result))


if __name__ == '__main__':
    if sys.argv[1:] == ['--plan-reuse']:
        if main_push():
            plan_reuse()
    else:
        main()
