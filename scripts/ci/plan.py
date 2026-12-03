#!/usr/bin/env python3
"""Conservative CI routing. Unknown inputs always require the full Go suite."""
import json
import os
import re
from pathlib import PurePosixPath
import subprocess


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


# A push to main lands exactly the commit a merge-queue group already built and
# judged with the full matrix (the queue fast-forwards main to it). Repeating
# the expensive lanes there cost about 414 runner-minutes per merge, including
# three macOS jobs, for no new evidence. The push keeps the PR-light lanes,
# which also refresh the main-branch caches every pull request restores.
# Without proof (no successful queue run of this exact commit, an API error, a
# direct push) the push plans the full matrix as before.
QUEUE_BRANCH = re.compile(r'gh-readonly-queue/main/pr-[0-9]+-[0-9a-f]{40}')


def queue_evidence(runs, sha, repo):
    """Id of a successful merge-queue CI run of exactly this commit, or None."""
    for run in runs:
        if (isinstance(run.get('id'), int) and run.get('event') == 'merge_group'
                and run.get('head_sha') == sha and run.get('status') == 'completed'
                and run.get('conclusion') == 'success' and run.get('path') == '.github/workflows/ci.yml'
                and (run.get('head_repository') or {}).get('full_name') == repo
                and QUEUE_BRANCH.fullmatch(run.get('head_branch') or '')):
            return run['id']
    return None


def queue_lookup(repo, sha):
    if not re.fullmatch(r'[0-9a-f]{40}', sha or '') or not re.fullmatch(r'[\w.-]+/[\w.-]+', repo or ''):
        return None
    try:
        out = subprocess.run(
            ['gh', 'api', f'repos/{repo}/actions/workflows/ci.yml/runs?head_sha={sha}&event=merge_group&per_page=20'],
            capture_output=True, text=True, timeout=30, check=True).stdout
        return queue_evidence(json.loads(out).get('workflow_runs', []), sha, repo)
    except (subprocess.SubprocessError, OSError, ValueError, AttributeError):
        return None


# Inputs that change what the Word and Sheet packages are built from, or how CI
# builds and judges them (#5315, #5362). `craft` means "rebuild the packages,
# do not trust the cache". The packages' browser gate itself (craft-packages)
# runs on every code change: the host, server and install code it drives is
# spread over the tree, so no path list can safely skip it.
CRAFT_PREFIXES = ('tools/craft-components/',)
CRAFT_FILES = {
    'scripts/build-craft-components.py', 'scripts/test_build_craft_components.py', 'scripts/build-mooring-runtime.py',
    'mooring/build-tools.json', 'scripts/check-craft-packages.sh', 'scripts/ci/craft-catalog-pins.sh',
    '.github/workflows/ci.yml',
    '.github/workflows/release.yml', 'scripts/ci/plan.py', 'scripts/ci/verdict.py',
}


def craft_changed(paths):
    return any(path in CRAFT_FILES or path.startswith(CRAFT_PREFIXES) for path in paths)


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
        return craft_changed(changed_paths(before, after))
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
    # Pushes, including docs-only commits, get complete evidence for publication
    # (the expensive lanes may come from the merge-queue run of the same commit).
    if base:
        paths = changed_paths(base, head)
        result = classify(paths)
        result['release'] = release_changed(paths)
        result['craft'] = craft_changed(paths)
    else:
        paths = ['unknown/full-suite']
        result = classify(paths)
        result['release'] = name == 'workflow_dispatch'
        # The package build costs 16-20 minutes, so a push is planned from its
        # own diff; every other suite of a push stays complete.
        result['craft'] = push_craft(name, event)
    labels = [label.get('name') for label in event.get('pull_request', {}).get('labels', [])]
    result['full'] = full_matrix(name, paths, labels)
    queue_run = None
    # Only the CI change plan step opts in; tests and other callers never query the API.
    if name == 'push' and os.environ.get('PLAN_QUEUE_EVIDENCE') == '1' and os.environ.get('GITHUB_REF') == 'refs/heads/main':
        queue_run = queue_lookup(os.environ.get('GITHUB_REPOSITORY'), os.environ.get('GITHUB_SHA'))
    if queue_run:
        result['full'] = False
    result['queue_run'] = str(queue_run or '')
    with open(os.environ['GITHUB_OUTPUT'], 'a') as out:
        for key, value in result.items():
            print(f'{key}={str(value).lower()}', file=out)
    print(json.dumps(result))


if __name__ == '__main__':
    main()
