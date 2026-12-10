#!/usr/bin/env python3
"""Trusted-main CI control review. PR contents are bounded data, never executed."""
import base64
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

ROOT = Path(__file__).resolve().parents[2]
MANIFEST = 'scripts/ci/required-inventory.json'
PROTECTED = ('.github/workflows/ci.yml', '.github/workflows/security.yml', '.github/workflows/codeql.yml',
             'scripts/ci/plan.py', 'scripts/ci/verdict.py')
WORKFLOWS = dict(zip(PROTECTED[:3], ('CI Result', 'Security Result', 'CodeQL Result')))
SELF = ('scripts/ci/inventory-guard.py', '.github/workflows/ci-inventory.yml', MANIFEST)
# Closed namespace: everything a required workflow can execute. Five files
# carry job inventories; every other file here is compared by Git blob hash,
# so editing, adding or deleting a helper is a control change too.
NAMESPACES = ('.github/', 'scripts/ci/')
SCRIPT_REF = re.compile(r'(?<![\w./-])(scripts/[A-Za-z0-9_./-]+)')
CONTEXT = 'CI Inventory Guard'
LIMIT = 256 * 1024
# The recursive tree is about 256 bytes per entry. 8 MiB covers the 30000
# entries candidate_tree accepts and GitHub's own 7 MB recursive-tree cap, so
# the guard refuses a truncated or oversized tree and never a merely larger
# repository (main's tree reached 5 MiB in December 2026).
TREE_LIMIT = 8 * 1024 * 1024
REPOSITORY = 'crewship-ai/crewship'
SHA = re.compile(r'[0-9a-f]{40}')


class Rejected(ValueError):
    pass


def text(raw):
    if len(raw) > LIMIT or b'\0' in raw:
        raise Rejected('control file exceeds limit or contains binary data')
    try:
        return raw.decode('utf-8')
    except UnicodeDecodeError:
        raise Rejected('control file is not UTF-8 text') from None


def read_control(root, path):
    file = root / path
    if any((root / Path(*Path(path).parts[:index])).is_symlink()
           for index in range(1, len(Path(path).parts) + 1)):
        raise Rejected('control path must not contain symlinks')
    if not file.is_file() or file.stat().st_size > LIMIT:
        raise Rejected('control file missing or exceeds limit: ' + path)
    with file.open('rb') as stream:
        raw = stream.read(LIMIT + 1)
    text(raw)
    return raw


def inventory(raw, expected_name):
    source = text(raw)
    blocks = re.findall(r'^  ([a-z][a-z0-9_-]*):\n(.*?)(?=^  [a-z][a-z0-9_-]*:\n|\Z)', source.split('jobs:\n', 1)[-1], re.M | re.S)
    jobs = [name for name, _ in blocks]
    if not jobs or len(jobs) != len(set(jobs)) or jobs.count('result') != 1:
        raise Rejected('missing or duplicate workflow jobs/result')
    result = dict(blocks)['result']
    if not re.search(r'^    name: ' + re.escape(expected_name) + r'\s*$', result, re.M):
        raise Rejected('aggregate check name changed or missing')
    match = re.search(r'^    needs: \[([^\]\n]+)\]\s*$', result, re.M)
    if not match:
        raise Rejected('aggregate needs must be an explicit one-line list')
    required = [value.strip() for value in match[1].split(',')]
    if len(required) != len(set(required)) or set(required) - set(jobs):
        raise Rejected('aggregate needs contains missing or duplicate jobs')
    return {'jobs': sorted(jobs), 'required_jobs': sorted(required)}


def manifest_data(raw):
    data = json.loads(text(raw))
    if (not isinstance(data, dict) or type(data.get('version')) is not int or data['version'] != 1
            or not isinstance(data.get('protected_files'), dict) or set(data['protected_files']) != set(PROTECTED)
            or not isinstance(data.get('workflows'), dict) or set(data['workflows']) != set(WORKFLOWS)):
        raise Rejected('inventory schema or protected path set is invalid')
    for digest in data['protected_files'].values():
        if not isinstance(digest, str) or not re.fullmatch(r'[0-9a-f]{64}', digest):
            raise Rejected('inventory control hash is invalid')
    for path, entry in data['workflows'].items():
        if not isinstance(entry, dict) or entry.get('context') != WORKFLOWS[path]:
            raise Rejected('inventory aggregate context is invalid')
        jobs = entry.get('required_jobs')
        if (not isinstance(jobs, list) or not jobs or len(jobs) > 100
                or any(not isinstance(job, str) or not re.fullmatch(r'[a-z][a-z0-9_-]*', job) for job in jobs)
                or jobs != sorted(set(jobs))):
            raise Rejected('inventory required job list is invalid')
    return data


def refreshed(snapshot):
    """Read candidate control files as data; never import or run candidate helpers."""
    hashes, workflows = {}, {}
    for path in PROTECTED:
        raw = snapshot[path]
        text(raw)
        hashes[path] = hashlib.sha256(raw).hexdigest()
        if path in WORKFLOWS:
            workflows[path] = {'context': WORKFLOWS[path], 'required_jobs': inventory(raw, WORKFLOWS[path])['required_jobs']}
    return {'version': 1, 'protected_files': hashes, 'workflows': workflows}


def candidate_manifest_errors(raw, snapshot):
    try:
        manifest = manifest_data(raw)
        current = refreshed(snapshot)
        return ['candidate inventory is stale; regenerate its protected hashes and job dependencies'] if manifest != current else []
    except (Rejected, ValueError, KeyError, TypeError):
        return ['candidate inventory is malformed or disagrees with candidate controls']


class API:
    # Shared by the whole run: the job has a five-minute limit.
    RETRIES = 3
    TRANSIENT = (429, 500, 502, 503, 504)
    # Leaves room in the job limit for the status that ends the run.
    TIME_BUDGET = 240

    def __init__(self, token, sleep=time.sleep, clock=time.monotonic):
        self.token = token
        self.calls = 0
        self.retries = 0
        self.sleep = sleep
        self.clock = clock
        self.deadline = clock() + self.TIME_BUDGET

    def __call__(self, endpoint, payload=None):
        self.calls += 1
        # Reads spend the budgets; statuses are bounded by execute() and must
        # still be able to end a run that used a budget up.
        status = '/statuses/' in endpoint
        if not endpoint.startswith('repos/') or (not status and (self.calls > 32 or self.clock() > self.deadline)):
            raise Rejected('API request budget or endpoint rejected')
        while True:
            try:
                return self.request(endpoint, payload)
            except Rejected:
                raise
            except urllib.error.HTTPError as error:
                if error.code not in self.TRANSIENT or self.spent():
                    raise Rejected('GitHub API request failed or returned invalid data') from None
            except (urllib.error.URLError, OSError, http.client.HTTPException):
                if self.spent():
                    raise Rejected('GitHub API request failed or returned invalid data') from None
            except ValueError:
                raise Rejected('GitHub API request failed or returned invalid data') from None
            self.retries += 1
            self.sleep(self.retries * 2)

    def spent(self):
        return self.retries >= self.RETRIES or self.clock() > self.deadline

    def request(self, endpoint, payload):
        body = json.dumps(payload).encode() if payload is not None else None
        request = urllib.request.Request('https://api.github.com/' + endpoint, data=body,
            headers={'Authorization': 'Bearer ' + self.token, 'Accept': 'application/vnd.github+json',
                     'X-GitHub-Api-Version': '2022-11-28', 'Content-Type': 'application/json'},
            method='POST' if payload is not None else 'GET')
        # Never follow a redirect with a privileged credential.
        class NoRedirect(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, *args):
                return None
        with urllib.request.build_opener(NoRedirect).open(request, timeout=20) as response:
            response_limit = TREE_LIMIT if '/git/trees/' in endpoint else LIMIT * 2
            raw = response.read(response_limit + 1)
            if len(raw) > response_limit:
                raise Rejected('API response exceeds limit')
            return json.loads(raw)


def candidate_tree(api, repo, sha, paths, namespace=None):
    # Contents can dereference symlinks: require original Git modes separately.
    data = api('repos/' + repo + '/git/trees/' + sha + '?recursive=1')
    if namespace is not None and isinstance(data, dict) and isinstance(data.get('tree'), list):
        namespace.extend(data['tree'])
    if (not isinstance(data, dict) or data.get('truncated') is not False
            or not isinstance(data.get('tree'), list) or len(data['tree']) > 30000):
        raise Rejected('candidate Git tree missing, truncated or exceeds entry limit')
    entries = {}
    for entry in data['tree']:
        if not isinstance(entry, dict):
            raise Rejected('invalid candidate Git tree entry')
        path = entry.get('path')
        if not isinstance(path, str):
            raise Rejected('invalid candidate Git tree path')
        if path not in paths:
            continue
        if (path in entries or entry.get('type') != 'blob'
                or entry.get('mode') not in ('100644', '100755')
                or not isinstance(entry.get('sha'), str) or not SHA.fullmatch(entry['sha'])
                or type(entry.get('size')) is not int or not 0 <= entry['size'] <= LIMIT):
            raise Rejected('candidate control must be a unique bounded regular Git blob: ' + path)
        entries[path] = entry
    if set(entries) != set(paths):
        raise Rejected('candidate Git tree is missing protected control paths')
    return entries


def in_namespace(path, referenced):
    return path.startswith(NAMESPACES) or path in referenced or any(path.startswith(r.rstrip('/') + '/') for r in referenced)


def referenced_scripts(root):
    refs = set()
    for workflow in (root / '.github' / 'workflows').glob('*.y*ml'):
        refs.update(m.rstrip('.') for m in SCRIPT_REF.findall(workflow.read_text(errors='replace')))
    return refs


def trusted_namespace(root, referenced):
    blobs = {}
    for top in ('.github', 'scripts'):
        for path in sorted((root / top).rglob('*')):
            rel = path.relative_to(root).as_posix()
            if not in_namespace(rel, referenced) or path.is_dir():
                continue
            if path.is_symlink() or not path.is_file():
                raise Rejected('trusted namespace entry must be a regular file: ' + rel)
            raw = path.read_bytes()
            blobs[rel] = hashlib.sha1(b'blob ' + str(len(raw)).encode() + b'\0' + raw).hexdigest()
    return blobs


def namespace_changes(tree, root):
    referenced = referenced_scripts(root)
    before = trusted_namespace(root, referenced)
    after = {}
    for entry in tree:
        path = entry.get('path') if isinstance(entry, dict) else None
        if not isinstance(path, str) or entry.get('type') == 'tree' or not in_namespace(path, referenced):
            continue
        if entry.get('type') != 'blob' or entry.get('mode') not in ('100644', '100755') or not SHA.fullmatch(str(entry.get('sha'))):
            raise Rejected('candidate namespace entry must be a regular Git blob: ' + path)
        after[path] = entry['sha']
    return sorted(p for p in set(before) | set(after) if before.get(p) != after.get(p))


def content(api, repo, path, sha, entry):
    data = api('repos/' + repo + '/contents/' + urllib.parse.quote(path, safe='/') + '?ref=' + sha)
    if (not isinstance(data, dict) or data.get('type') != 'file' or data.get('path') != path
            or data.get('encoding') != 'base64' or type(data.get('size')) is not int
            or not 0 <= data['size'] <= LIMIT):
        raise Rejected('missing, oversized or unsupported control file: ' + path)
    try:
        raw = base64.b64decode(''.join(data['content'].split()), validate=True)
    except (ValueError, KeyError, TypeError):
        raise Rejected('invalid content encoding: ' + path) from None
    blob_sha = hashlib.sha1(b'blob ' + str(len(raw)).encode() + b'\0' + raw).hexdigest()
    if (len(raw) != data['size'] or len(raw) != entry['size']
            or data.get('sha') != entry['sha'] or blob_sha != entry['sha']):
        raise Rejected('control file size or Git blob hash mismatch: ' + path)
    text(raw)
    return raw


def admin(api, repo, actor):
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9-]{0,38}', actor):
        raise Rejected('invalid dispatch actor')
    permissions = api('repos/' + repo + '/collaborators/' + actor + '/permission')
    if (permissions.get('permission') != 'admin' or
            permissions.get('user', {}).get('login', '').casefold() != actor.casefold()):
        raise Rejected('dispatch requires verified repository administrator permission')


def verify_pr(pr, repo, number, head):
    if (pr.get('state') != 'open' or pr.get('number') != number
            or pr.get('base', {}).get('ref') != 'main'
            or pr.get('base', {}).get('repo', {}).get('full_name') != repo
            or pr.get('head', {}).get('sha') != head):
        raise Rejected('PR repository, base, state or expected head changed')


def ancestor(api, repo, base, head):
    if base == head:
        return
    # Queue groups normally have one direct parent. Compare metadata repeats
    # the signed base commit twice and can exceed the unchanged response cap
    # even when its later page omits all patches and commits (#5310). The Git
    # Database identity/parent record proves that edge within the same cap.
    commit_endpoint = 'repos/' + repo + '/git/commits/' + head
    commit = api(commit_endpoint)
    parents = commit.get('parents') if isinstance(commit, dict) else None
    if (not isinstance(commit, dict) or commit.get('sha') != head
            or commit.get('url') != 'https://api.github.com/' + commit_endpoint
            or not isinstance(parents, list) or len(parents) > 32
            or any(not isinstance(parent, dict)
                   or not isinstance(parent.get('sha'), str)
                   or not SHA.fullmatch(parent['sha']) for parent in parents)):
        raise Rejected('queue commit ancestry metadata is missing or malformed')
    if any(parent['sha'] == base for parent in parents):
        return
    # Non-direct ancestry still requires the complete comparison proof below.
    # A later page omits the first page's changed-file patches; retain the
    # existing response/request budgets and use only exact comparison metadata.
    endpoint = 'repos/' + repo + '/compare/' + base + '...' + head
    data = api(endpoint + '?per_page=1&page=2')
    if not isinstance(data, dict):
        raise Rejected('queue ancestry metadata is missing or malformed')
    base_commit, merge_base = data.get('base_commit'), data.get('merge_base_commit')
    if (data.get('url') != 'https://api.github.com/' + endpoint
            or not isinstance(base_commit, dict) or base_commit.get('sha') != base
            or not isinstance(merge_base, dict) or merge_base.get('sha') != base
            or data.get('status') != 'ahead'
            or type(data.get('behind_by')) is not int or data['behind_by'] != 0
            or type(data.get('ahead_by')) is not int or data['ahead_by'] <= 0
            or type(data.get('total_commits')) is not int or data['total_commits'] != data['ahead_by']):
        raise Rejected('queue base and head must descend from the current trusted main')


def verify_queue(api, repo, ref, head, trusted, queue_base=None):
    if (not isinstance(ref, str) or not re.fullmatch(r'refs/heads/gh-readonly-queue/main/[A-Za-z0-9_.-]{1,200}', ref)
            or '..' in ref):
        raise Rejected('queue target must be an explicit generated main queue branch')
    if queue_base is not None:
        ancestor(api, repo, trusted, queue_base)
        ancestor(api, repo, queue_base, head)
    else:
        ancestor(api, repo, trusted, head)
    # Live identities are checked last, including immediately before publishing.
    queue = api('repos/' + repo + '/git/ref/' + urllib.parse.quote(ref.removeprefix('refs/'), safe='/'))
    main = api('repos/' + repo + '/git/ref/heads/main')
    if (queue.get('ref') != ref or queue.get('object', {}).get('type') != 'commit'
            or queue['object'].get('sha') != head or main.get('ref') != 'refs/heads/main'
            or main.get('object', {}).get('type') != 'commit' or main['object'].get('sha') != trusted):
        raise Rejected('queue head or current trusted main base changed')


def inspect(event, env, api, root=ROOT, on_target=None):
    repo = env.get('GITHUB_REPOSITORY')
    if repo != REPOSITORY or event.get('repository', {}).get('full_name') != repo:
        raise Rejected('unexpected repository')
    trusted = env.get('GUARD_TRUSTED_SHA', env.get('GITHUB_SHA', ''))
    if event['repository'].get('default_branch') != 'main' or not SHA.fullmatch(trusted):
        raise Rejected('trusted default-branch baseline is unavailable')
    kind = env.get('GITHUB_EVENT_NAME')
    approved, number, queue_ref, queue_base = False, None, None, None
    if kind == 'pull_request_target':
        number = event.get('number')
        head = event.get('pull_request', {}).get('head', {}).get('sha')
    elif kind == 'merge_group':
        group = event.get('merge_group', {})
        queue_base = group.get('base_sha')
        if (group.get('base_ref') != 'refs/heads/main'
                or not isinstance(queue_base, str) or not SHA.fullmatch(queue_base)):
            raise Rejected('merge group must identify its main queue base')
        head, queue_ref = group.get('head_sha'), group.get('head_ref')
    elif kind == 'workflow_dispatch':
        if env.get('GITHUB_REF') != 'refs/heads/main' or trusted != env.get('GITHUB_SHA'):
            raise Rejected('dispatch must run the trusted main workflow')
        inputs = event.get('inputs', {})
        head = inputs.get('expected_head_sha')
        queue_ref = inputs.get('queue_ref') or None
        raw_number = inputs.get('pr_number', '')
        if queue_ref:
            if raw_number or inputs.get('expected_base_sha') != trusted:
                raise Rejected('queue dispatch requires an exclusive queue target and exact main base')
        else:
            if not isinstance(raw_number, str) or not re.fullmatch(r'[1-9][0-9]{0,8}', raw_number):
                raise Rejected('dispatch requires an explicit PR number')
            number = int(raw_number)
    else:
        raise Rejected('unsupported inventory guard event')
    if not isinstance(head, str) or not SHA.fullmatch(head):
        raise Rejected('missing or invalid candidate head identity')
    if queue_ref is not None:
        verify_queue(api, repo, queue_ref, head, trusted, queue_base)
        head_repo = repo
    else:
        if type(number) is not int or number <= 0:
            raise Rejected('missing or invalid PR number')
        pr = api('repos/' + repo + '/pulls/' + str(number))
        verify_pr(pr, repo, number, head)
        head_repo = pr.get('head', {}).get('repo', {}).get('full_name', '')
        if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}', head_repo):
            raise Rejected('PR head repository unavailable')
    # Invalidate an old same-head green only after live target identity is proven.
    # Permission/approval validation follows pending; it still precedes approval.
    if on_target is not None:
        on_target(repo, head)
    if kind == 'workflow_dispatch':
        value = inputs.get('approve_control_changes')
        if type(value) not in (str, bool) or value not in ('true', 'false', True, False):
            raise Rejected('dispatch requires an explicit approval boolean')
        approved = value in ('true', True)
        for actor in set((env.get('GITHUB_ACTOR', ''), env.get('GITHUB_TRIGGERING_ACTOR', ''))):
            admin(api, repo, actor)
    manifest = manifest_data(read_control(root, MANIFEST))
    baseline, candidate, changed, snapshot = {}, {}, [], {}
    protected = manifest['protected_files']
    paths = sorted(set(protected) | set(SELF))
    whole = []
    tree = candidate_tree(api, head_repo, head, paths, whole)
    for path in paths:
        if path.startswith('/') or '..' in path.split('/'):
            raise Rejected('invalid trusted control path')
        before = read_control(root, path)
        text(before)
        if path in protected and hashlib.sha256(before).hexdigest() != protected[path]:
            raise Rejected('trusted baseline control hash mismatch: ' + path)
        after = content(api, head_repo, path, head, tree[path])
        snapshot[path] = after
        baseline[path] = {'sha256': hashlib.sha256(before).hexdigest()}
        candidate[path] = {'sha256': hashlib.sha256(after).hexdigest()}
        if before != after:
            changed.append(path)
        if path in manifest['workflows']:
            entry = manifest['workflows'][path]
            baseline[path].update(inventory(before, entry['context']))
            if baseline[path]['required_jobs'] != entry['required_jobs']:
                raise Rejected('trusted required job inventory disagrees with workflow')
            candidate[path].update(inventory(after, entry['context']))
            candidate[path]['removed_required_jobs'] = sorted(set(entry['required_jobs']) - set(candidate[path]['required_jobs']))
            candidate[path]['added_required_jobs'] = sorted(set(candidate[path]['required_jobs']) - set(entry['required_jobs']))
            candidate[path]['removed_jobs'] = sorted(set(baseline[path]['jobs']) - set(candidate[path]['jobs']))
            candidate[path]['added_jobs'] = sorted(set(candidate[path]['jobs']) - set(baseline[path]['jobs']))
    for path in namespace_changes(whole, root):
        if path not in changed:
            changed.append(path)
    candidate_errors = candidate_manifest_errors(snapshot[MANIFEST], snapshot)
    awaiting_approval = kind == 'merge_group' and bool(changed) and not approved and not candidate_errors
    return {'repository': repo, 'pr_number': number, 'head_sha': head,
            'queue_ref': queue_ref, 'queue_base_sha': queue_base, 'trusted_sha': trusted, 'diff_url': 'https://github.com/' + repo + '/compare/' + trusted + '...' + head, 'event': kind, 'actor': env.get('GITHUB_ACTOR'),
            'triggering_actor': env.get('GITHUB_TRIGGERING_ACTOR'), 'approval_requested': approved,
            'changed_control_files': changed, 'baseline': baseline, 'candidate': candidate,
            'candidate_inventory_errors': candidate_errors,
            'state': 'success' if not candidate_errors and (not changed or approved) else 'pending' if awaiting_approval else 'failure',
            'decision': 'candidate inventory must be refreshed before approval' if candidate_errors else 'explicit administrator exception' if changed and approved else 'unchanged controls' if not changed else 'control changes require a separate administrator dispatch'}


def execute(event, env, api, root=ROOT):
    output = Path('.ci-results/ci-inventory-report.json')
    output.unlink(missing_ok=True)  # A failed local retry must not reuse old success evidence.
    target = []
    def pending(repo, head):
        target[:] = [repo, head]
        api('repos/' + repo + '/statuses/' + head, {
            'state': 'pending', 'context': CONTEXT,
            'description': 'Trusted control inspection in progress; prior result invalidated',
            'target_url': 'https://github.com/' + repo + '/actions/runs/' + env['GITHUB_RUN_ID']})
    try:
        report = inspect(event, env, api, root, on_target=pending)
        # Recheck live candidate identity immediately before status publication.
        if report['queue_ref']:
            verify_queue(api, report['repository'], report['queue_ref'], report['head_sha'], report['trusted_sha'], report['queue_base_sha'])
        else:
            latest = api('repos/' + report['repository'] + '/pulls/' + str(report['pr_number']))
            verify_pr(latest, report['repository'], report['pr_number'], report['head_sha'])
        # The finished inspection is evidence whatever happens to the status:
        # GitHub can accept a write whose response never arrives.
        report['status_publication'] = 'unknown'
        output.parent.mkdir(parents=True, exist_ok=True)
        output.write_text(json.dumps(report, indent=2) + '\n')
        api('repos/' + report['repository'] + '/statuses/' + report['head_sha'], {
            'state': report['state'], 'context': CONTEXT,
            'description': report['decision'][:140],
            'target_url': 'https://github.com/' + report['repository'] + '/actions/runs/' + env['GITHUB_RUN_ID']})
        report['status_publication'] = 'confirmed'
        output.write_text(json.dumps(report, indent=2) + '\n')
        return report
    except BaseException:  # Includes the runner's interrupt when a run is cancelled.
        # A pending status nobody replaces holds a merge group until the queue
        # times out (#5035). The head is not rechecked first: that needs the API
        # that may have just failed, and failure on a stale head is harmless.
        # Dispatches stay pending: an actor refused here must not eject a group.
        if target and env.get('GITHUB_EVENT_NAME') != 'workflow_dispatch':
            try:
                api('repos/' + target[0] + '/statuses/' + target[1], {
                    'state': 'failure', 'context': CONTEXT,
                    'description': 'Trusted control inspection failed; rerun it or enqueue the PR again',
                    'target_url': 'https://github.com/' + target[0] + '/actions/runs/' + env['GITHUB_RUN_ID']})
            except Exception:
                print('CI inventory guard could not post its failure status', file=sys.stderr)
        raise


if __name__ == '__main__':
    try:
        if len(sys.argv) == 3 and sys.argv[1] == '--refresh-inventory':
            candidate_root = Path(sys.argv[2]).resolve()
            snapshot = {path: read_control(candidate_root, path) for path in PROTECTED}
            destination = candidate_root / MANIFEST
            if destination.is_symlink():
                raise Rejected('inventory destination must not be a symlink')
            destination.write_text(json.dumps(refreshed(snapshot), indent=2) + '\n')
            print('Candidate inventory refreshed from the fixed control files as data; no code executed')
            sys.exit(0)
        if len(sys.argv) != 1:
            raise Rejected('usage: inventory-guard.py [--refresh-inventory CANDIDATE_ROOT]')
        event = json.loads(Path(os.environ['GITHUB_EVENT_PATH']).read_text())
        report = execute(event, os.environ, API(os.environ['GITHUB_TOKEN']))
        print(report['decision'])
        # The required status stays pending; a valid approval wait is not a failed job.
        sys.exit(report['state'] not in ('success', 'pending'))
    except (Rejected, OSError, ValueError, KeyError, TypeError) as error:
        # No raw response, token or PR-controlled text is printed.
        print('CI inventory guard failed closed: ' + str(error), file=sys.stderr)
        sys.exit(1)
