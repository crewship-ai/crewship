#!/usr/bin/env python3
"""Check a committed revision in a disposable local clone. GitHub remains authoritative."""
import argparse
import json
from concurrent.futures import ThreadPoolExecutor
from contextlib import chdir
import os
from pathlib import Path
import re
import runpy
import shlex
import signal
import subprocess
import sys
import tempfile
import time

sys.dont_write_bytecode = True
import plan

ROOT = Path(__file__).resolve().parents[2]
OPENAPI = 'internal/api/openapi.gen.json'
GO_TEST_SECONDS = 120


# Keep the exceptions exact. New Shell checks run locally by default.
LINUX_SCRIPTS = {
    'scripts/demo-test.sh': 'The local ShellCheck 0.12 reports SC2337 on the existing demo pipeline.',
    'scripts/dev-sh-test.sh': 'The staleness fixtures need GNU touch relative dates.',
    'scripts/go-toolchain-pin-test.sh': 'The pin mismatch fixture uses GNU sed -i.',
    'scripts/onboarding-gate-test.sh': 'The pull_request pipeline fails under macOS pipefail.',
    'scripts/test-harness-integrity.sh': 'The local ShellCheck 0.12 reports SC2337 on existing harness pipelines.',
    'scripts/throwaway-server-test.sh': 'The server harness needs setsid and Linux /proc process data.',
    'scripts/test-harness-lib-test.sh': 'The private success receipt fixture fails on macOS.',
}


def run_shell(checks, scripts, platform):
    for args in scripts:
        reason = LINUX_SCRIPTS.get(args[1])
        if platform != 'linux' and reason:
            checks.record(args[1], 'CI', detail=reason)
        else:
            checks.command(args[1], args)


def output(*args, **kwargs):
    return subprocess.check_output(args, text=True, **kwargs).strip()


def revision(ref):
    return output('git', 'rev-parse', '--verify', '--end-of-options', ref + '^{commit}')


# These steps have local equivalents in preflight(). Match the actual
# commands, not just a step title, so new commands cannot silently disappear.
LOCAL_LINES = {
    "go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.7 -shellcheck='' -pyflakes=''",
    "python3 -m unittest discover -s scripts/ci -p 'test_*.py'",
    'go run ./scripts/agents-invariants',
    'go test ./scripts/host-paths -count=1',
    'if [[ -n "$BASE_SHA" ]]; then',
    'git fetch --no-tags --depth=1 origin "$BASE_SHA"',
    'go run ./scripts/host-paths -base "$BASE_SHA"',
    'else', 'go run ./scripts/host-paths', 'fi',
    'set -euo pipefail',
}


def shell_commands(workflow, deferred=None):
    """Run simple local scripts only. Account for other steps without evaluating YAML as shell."""
    import yaml
    steps = yaml.safe_load(workflow)['jobs']['shell']['steps']
    commands = []
    for index, step in enumerate(steps, 1):
        action = step.get('uses', '').split('@')[0]
        if action in ('actions/checkout', 'actions/setup-go'):
            continue  # The disposable checkout and the local Go toolchain replace these.
        reason = 'GitHub action' if action else None
        for line in step.get('run', '').splitlines():
            line = line.strip()
            if not line or line.startswith('#') or line in LOCAL_LINES:
                continue
            if line.startswith('python3 scripts/ci/prime-go-modules.py '):
                reason = 'GitHub runner module cache setup'
                continue
            if not re.match(r'^(bash|python3)\s+scripts/', line):
                reason = 'GitHub CODEOWNERS API' if 'codeowners/errors' in step['run'] else 'unmapped Shell command'
                continue
            args = shlex.split(line, comments=True)
            if len(args) != 2 or not re.fullmatch(r'scripts/[\w/-]+\.(sh|py)', args[1]) or '..' in args[1]:
                raise ValueError('review changed Shell invocation: ' + line)
            commands.append(args)
        if reason and deferred is not None:
            deferred.append((step.get('name') or action or f'Shell step {index}', reason))
    if not commands:
        raise ValueError('no local scripts in Shell')
    return commands


def shell_inventory(checks, workflow):
    deferred = []
    commands = shell_commands(workflow, deferred)
    for name, reason in deferred:
        checks.record(name, 'CI', detail=reason)
    budget = ['bash', 'scripts/skip-budget.sh']
    if commands.count(budget) != 1:
        raise ValueError('expected one Shell skip-budget check')
    # Show a broken skip ratchet before slower harness tests start.
    commands.remove(budget)
    return [budget, *commands]


def changelog_guard(base):
    """Run the local guard against the detached head in the disposable clone."""
    import yaml
    path = Path('.github/workflows/changelog-guard.yml')
    # Never execute a different workflow supplied by --head.
    workflow = (ROOT / path).read_bytes()
    if workflow != path.read_bytes():
        raise ValueError('Changelog Guard differs from the local workflow. Run preflight from the selected revision.')
    steps = yaml.safe_load(workflow)['jobs']['guard']['steps']
    guard, = [step['run'] for step in steps if step.get('name') == 'Check for a changelog entry']
    if not guard.strip() or '${{' in guard:
        raise ValueError('Review the Changelog Guard step before running it locally.')
    # The workflow compares origin/$BASE_REF...HEAD. No PR metadata exists
    # locally, so neither the bot exemption nor a skip label is assumed.
    ref = 'preflight-' + base
    subprocess.run(['git', 'update-ref', 'refs/remotes/origin/' + ref, base], check=True)
    env = dict(os.environ, BASE_REF=ref, PR_ACTOR='local', HAS_SKIP_LABEL='false')
    result = subprocess.run(['bash', '-c', guard], env=env, text=True,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    if result.returncode:
        raise ValueError(result.stdout.strip() or f'Changelog Guard exited {result.returncode}')


def inventory():
    guard = runpy.run_path('scripts/ci/inventory-guard.py')
    errors = guard['candidate_manifest_errors'](
        Path(guard['MANIFEST']).read_bytes(), {p: Path(p).read_bytes() for p in guard['PROTECTED']})
    if errors:
        raise ValueError('; '.join(errors))


def packages(paths, graph, module):
    """One reverse edge only, including imports from internal and external tests."""
    changed = {str(Path(p).parent) for p in paths if p.endswith('.go')}
    imports = {module if p == '.' else module + '/' + p for p in changed}
    direct = {p for p, deps in graph.items() if imports.intersection(deps)}
    return changed.intersection(graph), direct - changed


def go_graph(target):
    # List explicit tracked directories, excluding nested modules and fixtures.
    files = output('git', 'ls-files', '-z', '--', '*.go', '*/go.mod').split('\0')
    nested = [str(Path(p).parent) + '/' for p in files if p.endswith('/go.mod')]
    dirs = sorted({'./' + str(Path(p).parent) for p in files if p.endswith('.go')
                   and not p.startswith(tuple(nested))
                   and not any(s in ('vendor', 'testdata') or s.startswith(('.', '_'))
                               for s in Path(p).parts)})
    template = ('{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}'
                '{{.ImportPath}} {{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}{{end}}')
    rows = output('go', 'list', '-e', '-f', template, *dirs, env=target)
    module = output('go', 'list', '-m', '-f', '{{.Path}}')
    graph = {}
    for line in rows.splitlines():
        if line.strip():
            name, *deps = line.split()
            graph[name.removeprefix(module + '/')] = set(deps)
    if not graph:
        raise ValueError('empty Go inventory')
    return module, graph


class LinuxDockerRequired(Exception):
    pass


def docker_mount_unavailable(output):
    # The provider's #1706 diagnostic requires an existing host file. Match
    # the failing ownership mount in that same fixture, not arbitrary binds.
    root = re.escape(os.path.join(tempfile.gettempdir(), 'crewship-resilience-'))
    match = re.search(r'bind source path does not exist: (' + root + r'[0-9]+)/res-001$', output, re.M)
    return bool(match and 'mandatory bind source is unreachable from the daemon (#1706)' in output
                and f'daemon cannot see the host path {match[1]}/.runtime/crewship-sidecar. '
                    'It exists on this machine' in output)


def go_failure(log, code):
    # Read twice to retain only failed tests and their subtests in memory.
    log.seek(0)
    failures = set()
    for line in log:
        event = json.loads(line)
        if event['Action'] in ('fail', 'build-fail'):
            failures.add((event.get('Package', event.get('ImportPath')), event.get('Test', '').split('/')[0]))
    log.seek(0)
    lines = []
    for line in log:
        event = json.loads(line)
        key = (event.get('Package', event.get('ImportPath')), event.get('Test', '').split('/')[0])
        if key in failures or event['Action'] == 'build-output':
            lines.append(event.get('Output', ''))
    output = ''.join(lines)
    package = 'github.com/crewship-ai/crewship/internal/provider/docker'
    if (sys.platform == 'darwin' and code == 1
            and failures == {(package, ''), (package, 'TestResilienceNetworkRecreate')}
            and docker_mount_unavailable(output)):
        raise LinuxDockerRequired(output)
    raise ValueError(output or f'go test exited {code}')


def go_test_order(changed, direct):
    # Finish smaller packages before the large suites in each priority class.
    large = {'internal/api', 'cmd/crewship', 'internal/orchestrator'}
    def priority(package):
        return package in large, package
    return sorted(changed, key=priority) + sorted(direct - changed, key=priority)


class GoBudgetExpired(Exception):
    pass


def run_go_package(package, deadline):
    args = ['go', 'test', '-json', '-p', '1', '-count=1', './' + package]
    print('+', shlex.join(args), flush=True)
    # A timed-out Go driver cannot clean up its own compiler and test binaries.
    with tempfile.TemporaryDirectory() as work, tempfile.TemporaryFile() as log:
        with subprocess.Popen(args, stdout=log, start_new_session=True,
                              env=dict(os.environ, GOTMPDIR=str(Path(work).resolve()))) as proc:
            try:
                code = proc.wait(timeout=max(0, deadline - time.monotonic()))
            except subprocess.TimeoutExpired:
                # Kill the whole group, including test helpers that ignore TERM.
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
                # A killed writer can leave one partial JSON event. Preserve
                # any real failure emitted before the time limit.
                log.seek(0)
                failed = False
                while line := log.readline():
                    if not line.endswith(b'\n'):
                        log.truncate(log.tell() - len(line))
                        break
                    if json.loads(line)['Action'] in ('fail', 'build-fail'):
                        failed = True
                if failed:
                    try:
                        go_failure(log, 1)
                    except ValueError as failure:
                        raise GoBudgetExpired from failure
                raise GoBudgetExpired from None
            if code:
                go_failure(log, code)


class Checks:
    def __init__(self):
        self.rows = []

    def record(self, name, status, elapsed=0, detail=''):
        self.rows.append((name, status, elapsed))
        if detail:
            print(f'[{status}] {name}: {detail}', flush=True)

    def go_tests(self, packages):
        deadline = time.monotonic() + GO_TEST_SECONDS
        for package in packages:
            name = 'Go test ./' + package
            if time.monotonic() >= deadline:
                self.record(name, 'CI', detail=f'Not started within {GO_TEST_SECONDS}s.')
                continue
            self.check(name, lambda: run_go_package(package, deadline))

    def check(self, name, task):
        start = time.monotonic()
        try:
            task()
        except GoBudgetExpired as e:
            self.record(name, 'CI', time.monotonic() - start, f'Interrupted at the {GO_TEST_SECONDS}s Go test limit.')
            if e.__cause__:
                self.record(name + ' (before interruption)', 'FAIL', detail=str(e.__cause__))
        except LinuxDockerRequired as e:
            self.record('Go packages (TestResilienceNetworkRecreate)', 'CI', time.monotonic() - start, str(e))
        except (FileNotFoundError, ModuleNotFoundError) as e:
            self.record(name, 'CI', time.monotonic() - start, str(e))
        except Exception as e:
            self.record(name, 'FAIL', time.monotonic() - start, str(e))
        else:
            self.record(name, 'PASS', time.monotonic() - start)

    def command(self, name, args, env=None, silent=False):
        def run():
            print('+', shlex.join(args), flush=True)
            with tempfile.TemporaryFile() as log:
                result = subprocess.run(args, env=env, stdout=log, stderr=subprocess.STDOUT)
                if result.returncode or (silent and log.tell()):
                    log.seek(0)
                    lines = log.read().decode(errors='replace').splitlines()
                    failed = [s for s in lines[:-20] if s.startswith(('--- FAIL', 'FAIL:', 'ERROR:', '✗'))]
                    raise ValueError('\n'.join(failed + lines[-20:]) or f'exit {result.returncode}')
        self.check(name, run)

    def summary(self):
        print(f"\n{'Check':52} Result   Seconds")
        for name, status, seconds in self.rows:
            print(f'{name:52} {status:6} {seconds:8.1f}')
        print('CI = unavailable locally. Required GitHub checks still apply.')
        return 1 if any(s == 'FAIL' for _, s, _ in self.rows) else 2 if any(s == 'CI' for _, s, _ in self.rows) else 0


def repository_contracts(checks, paths):
    """Check committed inputs before generators or the broader Go selection run."""
    if any(p == OPENAPI or p.startswith(('docs/', 'scripts/docs-inventory/', 'cmd/crewship/', 'internal/cli/'))
           or re.fullmatch(r'internal/api/router(?:_[^/]+)?[.]go', p) for p in paths):
        args = ['go', 'test', './scripts/docs-inventory', '-count=1']
        probe = Path('scripts/docs-inventory/fast_contracts_test.go')
        if probe.exists():
            checks.command('Documentation contracts', args)
        else:
            # A pinned preflight can also check heads predating this test.
            # Supply only the missing test, leaving the checkout untouched.
            with tempfile.TemporaryDirectory() as tmp:
                overlay = Path(tmp) / 'probe.json'
                overlay.write_text(json.dumps({'Replace': {str(probe.absolute()): str(ROOT / probe)}}))
                checks.command('Documentation contracts', [*args, '-overlay', str(overlay)])

    # Both guards parse production source files themselves. Running each file
    # directly avoids linking the entire CLI or API test binary.
    sources = [p for p in paths if p.endswith('.go') and not p.endswith('_test.go')]
    tags = 'cmd/crewship/cli_yaml_tag_guard_test.go'
    if tags in paths or any(Path(p).parent == Path('cmd/crewship') for p in sources):
        checks.command('CLI JSON/YAML tags', ['go', 'test', './' + tags, '-count=1'])
    audit = 'internal/api/audit_logs_writer_guard_test.go'
    if audit in paths or any(p.startswith(('internal/', 'cmd/')) for p in sources):
        checks.command('Audit log writers', ['go', 'test', './' + audit, '-count=1'])


def go_lint(checks, base):
    # The disposable clone may have a different origin/main. Use the resolved
    # comparison commit even when the caller supplied a local branch.
    for name in ('lint-tsformat', 'lint-migrations'):
        checks.command(name, ['go', 'run', './scripts/' + name, base])
    checks.command('docker-api-surface', ['go', 'run', './scripts/docker-api-surface'])


def go_checks(checks, paths):
    if set(paths) & {'go.mod', 'go.sum'}:
        checks.record('Module-wide dependency changes', 'CI')
    if not any(p.endswith('.go') for p in paths):
        return
    host = output('go', 'env', 'GOOS')
    targets = {}
    for system in dict.fromkeys((host, 'linux', 'windows')):
        env = dict(os.environ, GOOS=system)
        if system != host:
            env.update(GOARCH='amd64', CGO_ENABLED='0')
        module, graph = go_graph(env)
        changed, direct = packages(paths, graph, module)
        targets[system] = changed
        if system == host:
            selected = go_test_order(changed, direct)
            print('Changed:', *sorted(changed), '\nDirect importers:', *sorted(direct), flush=True)
            if selected:
                checks.go_tests(selected)
        if changed:
            checks.command('vet ' + system, ['go', 'vet', *('./' + p for p in sorted(changed))], env)
    for pkg in sorted(set.union(*targets.values()) - targets[host]):
        checks.record('Go tests ' + pkg, 'CI', detail='not buildable on ' + host)


def vitest(checks, paths):
    files = [p for p in paths if p.endswith(('.ts', '.tsx', '.js', '.jsx')) and not p.startswith('e2e/')]
    if not files:
        return
    if not (ROOT / 'node_modules/.bin/vitest').is_file():
        checks.record('Vitest', 'CI', detail='install the pinned pnpm dependencies first')
        return
    # Give Vite a private cache and config-loader directory. Only installed
    # dependency entries are linked, never the caller's node_modules directory.
    Path('node_modules').mkdir()
    for entry in (ROOT / 'node_modules').iterdir():
        if entry.name == '.bin' or not entry.name.startswith('.'):
            (Path('node_modules') / entry.name).symlink_to(entry, target_is_directory=entry.is_dir())
    tests = [p for p in files if re.search(r'\.(test|spec)\.[jt]sx?$', p) and Path(p).is_file()]
    if tests:
        checks.command('Vitest changed tests', ['pnpm', 'exec', 'vitest', 'run', '--no-cache', *tests])
    sources = [p for p in files if p not in tests and Path(p).is_file()]
    if sources:
        checks.command('Vitest related', ['pnpm', 'exec', 'vitest', 'related', '--run', '--no-cache', *sources])
    if len(files) != len(tests) + len(sources):
        checks.record('Vitest deleted inputs', 'CI')


def preflight(checks, paths, base):
    checks.check('Changelog Guard', lambda: changelog_guard(base))
    repository_contracts(checks, paths)
    routing = plan.classify(paths)
    scripts = []
    checks.check('Shell inventory', lambda: scripts.extend(shell_inventory(checks, Path('.github/workflows/ci.yml').read_text())))
    fmt = ['./' + p for p in paths if p.endswith('.go') and Path(p).is_file()]
    with ThreadPoolExecutor(max_workers=3) as pool:
        pool.submit(checks.check, 'Required inventory', inventory)
        pool.submit(checks.command, 'actionlint', ['actionlint', '-shellcheck=', '-pyflakes='])
        if fmt:
            pool.submit(checks.command, 'gofmt', ['gofmt', '-l', *fmt], silent=True)
    run_shell(checks, scripts, sys.platform)
    if sys.platform != 'linux':
        checks.record('Mooring compiler inventory', 'CI', detail='The Go fixtures require the linux build tag.')
        checks.record('Native atime header', 'CI', detail='The C fixture requires Linux mount flags.')
    # Evidence tests reject symlink ancestors. macOS exposes /private/var via /var.
    env = dict(os.environ, TMPDIR=str(Path(tempfile.gettempdir()).resolve()))
    checks.command('CI Python tests', [sys.executable, '-m', 'unittest', 'discover',
                                       '-s', 'scripts/ci', '-p', 'test_*.py'], env)
    checks.command('Repository invariants', ['go', 'run', './scripts/agents-invariants'])
    checks.command('Host paths tests', ['go', 'test', './scripts/host-paths', '-count=1'])
    checks.command('Host paths', ['go', 'run', './scripts/host-paths', '-base', base])
    if routing['go']:
        go_lint(checks, base)
        checks.check('Go selection', lambda: go_checks(checks, paths))
    checks.command('OpenAPI', ['go', 'run', './cmd/gen-openapi'])
    checks.command('OpenAPI diff', ['git', 'diff', '--exit-code', 'HEAD', '--', OPENAPI])
    checks.record('Full documentation inventory (-strict)', 'CI', detail='Requires the built CLI command manifest.')
    if routing['code']:
        checks.check('Vitest selection', lambda: vitest(checks, paths))


class PreflightParser(argparse.ArgumentParser):
    def error(self, message):
        # Exit 2 is reserved for a completed run with CI-only checks.
        self.print_usage(sys.stderr)
        self.exit(1, f'{self.prog}: error: {message}\n')


def main():
    parser = PreflightParser(description=__doc__)
    parser.add_argument('base', nargs='?', default='origin/main')
    parser.add_argument('--head', default='HEAD')
    args = parser.parse_args()
    checks = Checks()
    os.environ['PYTHONDONTWRITEBYTECODE'] = '1'
    with chdir(ROOT):
        if output('git', 'status', '--porcelain'):
            parser.error('commit changes first; preflight checks committed files only')
        base, head = revision(args.base), revision(args.head)
        paths = plan.changed_paths(base, head)
        print(f'{base}...{head}: {len(paths)} changed files', flush=True)
        with tempfile.TemporaryDirectory(prefix='crewship-preflight-') as tmp:
            subprocess.run(['git', 'clone', '-q', '--shared', '--no-checkout', str(ROOT), tmp], check=True)
            with chdir(tmp):
                subprocess.run(['git', 'checkout', '-q', '--detach', head], check=True)
                preflight(checks, paths, base)
    return checks.summary()


if __name__ == '__main__':
    sys.exit(main())
