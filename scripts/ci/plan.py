#!/usr/bin/env python3
"""Conservative CI routing. Unknown inputs always require the full Go suite."""
import json
import os
import re
from pathlib import Path, PurePosixPath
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


# Inputs that change what the Craft packages are built from, or how CI
# builds and judges them (#5315, #5362). `craft` means "rebuild the packages,
# do not trust the cache". The packages' browser gate itself (craft-packages)
# runs on every code change: the host, server and install code it drives is
# spread over the tree, so no path list can safely skip it.
CI_WORKFLOW = '.github/workflows/ci.yml'
CRAFT_DIR = 'tools/craft-components/'
CRAFT_SOURCE = CRAFT_DIR + 'nightly-source.json'
CRAFT_RECIPE = {
    'scripts/build-craft-components.py', 'scripts/build-mooring-runtime.py',
    'mooring/build-tools.json', 'scripts/check-craft-packages.sh', 'scripts/ci/craft-catalog-pins.sh',
    '.github/workflows/release.yml',
}
CRAFT_FILES = CRAFT_RECIPE | {
    'scripts/test_build_craft_components.py', 'scripts/ci/verify-craft-source.py',
    'scripts/ci/plan.py', 'scripts/ci/verdict.py',
}


def craft_workflow_changed(base, head):
    """Ignore only bodies of known independent jobs. Keep all workflow defaults,
    job identities, the plan, binary, Craft gates and verdict in the comparison."""
    if not base or not head:
        return True
    try:
        import yaml
        from verdict import CODE, GO, PARITY
    except ImportError:
        return True

    independent = (GO | CODE | PARITY.keys()) - {'binary'}

    def controls(ref):
        source = subprocess.check_output(['git', 'show', f'{ref}:{CI_WORKFLOW}'])
        # Compare YAML nodes without converting scalars (including "on") to
        # Python booleans. Reject unexpected structure instead of guessing.
        workflow = yaml.compose(source, Loader=yaml.BaseLoader)
        if not isinstance(workflow, yaml.MappingNode):
            raise ValueError('missing workflow')
        jobs, = [v for k, v in workflow.value if k.value == 'jobs']
        if not isinstance(jobs, yaml.MappingNode):
            raise ValueError('missing jobs')
        names = tuple(k.value for k, _ in jobs.value)
        if len(set(names)) != len(names):
            raise ValueError('duplicate job')
        jobs.value = [(k, v) for k, v in jobs.value if k.value not in independent]
        return names, yaml.serialize(workflow)

    try:
        # Compare the same two trees as changed_paths, even on a stale PR.
        start = subprocess.check_output(['git', 'merge-base', base, head], text=True).strip()
        return controls(start) != controls(head)
    except (OSError, ValueError, TypeError, RecursionError, subprocess.CalledProcessError, yaml.YAMLError):
        return True


def craft_changed(paths, base=None, head=None):
    return (any(path in CRAFT_FILES or path.startswith(CRAFT_DIR) for path in paths)
            or CI_WORKFLOW in paths and craft_workflow_changed(base, head))


def craft_signed_source():
    """The release must match the actual tested checkout, including the base
    merged into a PR. Only the pointer to the release itself may differ."""
    try:
        source = json.loads(Path(CRAFT_SOURCE).read_text())
        if (not isinstance(source, dict) or not source.get('repository')
                or source['repository'] != os.environ.get('GITHUB_REPOSITORY')
                or not re.fullmatch('[0-9a-f]{40}', str(source.get('commit')))):
            return False
        return subprocess.run([
            'git', 'diff', '--quiet', source['commit'], 'HEAD', '--',
            CRAFT_DIR, f':(exclude){CRAFT_SOURCE}', *sorted(CRAFT_RECIPE),
        ]).returncode == 0
    except (OSError, ValueError, TypeError):
        return False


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
        # Only the expensive package rebuild is planned from a push's diff.
        result['craft'] = push_craft(name, event)
    result['craft_signed'] = result['code'] and not result['craft'] and craft_signed_source()
    labels = [label.get('name') for label in event.get('pull_request', {}).get('labels', [])]
    result['full'] = full_matrix(name, paths, labels)
    with open(os.environ['GITHUB_OUTPUT'], 'a') as out:
        for key, value in result.items():
            print(f'{key}={str(value).lower()}', file=out)
    print(json.dumps(result))


if __name__ == '__main__':
    main()
