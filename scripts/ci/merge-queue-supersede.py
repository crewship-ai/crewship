#!/usr/bin/env python3
"""Cancel workflow runs of merge-queue groups GitHub has already abandoned.

When an entry ahead in the queue fails, GitHub rebuilds every later entry as a
new group (a new `gh-readonly-queue/main/pr-<N>-<base>` ref) but leaves the old
group's runs executing. Each abandoned full CI run costs about 600
runner-minutes and holds runners the live groups are waiting for.

A run is cancelled only when all of these hold:
  * it is a merge_group run of this repository that has not completed;
  * its queue ref differs from the group that started this run, and its run id is lower (it was created earlier);
  * its queue ref no longer exists and its head has not landed on main.
Anything unexpected cancels nothing. The script never fails the caller.
"""
import json
import os
import re
import subprocess
import sys
import time
import urllib.parse

QUEUE_REF = re.compile(r'^(?:refs/heads/)?(gh-readonly-queue/main/pr-(\d+)-[0-9a-f]{40})$')
ACTIVE = {'queued', 'in_progress', 'waiting', 'pending', 'requested'}


def queue_branch(ref):
    match = QUEUE_REF.fullmatch(ref or '')
    return (match[1], match[2]) if match else (None, None)


def stale_runs(runs, repo, own_branch, own_run_id):
    """Candidate runs of older groups including PRs removed without requeueing. Ref existence is checked separately."""
    picked = []
    for run in runs:
        branch, _ = queue_branch(run.get('head_branch'))
        if (branch is None or branch == own_branch
                or run.get('event') != 'merge_group' or run.get('status') not in ACTIVE
                or (run.get('head_repository') or {}).get('full_name') != repo
                or type(run.get('id')) is not int or not 0 < run['id'] < own_run_id):
            continue
        picked.append(run)
    return picked


def gh(*args):
    return subprocess.run(['gh', 'api', *args], capture_output=True, text=True, timeout=30)


def ref_exists(repo, branch):
    result = gh(f'repos/{repo}/git/ref/heads/{urllib.parse.quote(branch)}')
    if result.returncode == 0:
        return True
    # Only an explicit 404 proves the group is gone; any other error keeps the run.
    return not result.stderr.strip().endswith('(HTTP 404)')


def abandoned(repo, branch, run):
    # Merging also removes the queue ref. Push CI can still need that run as
    # evidence, so require a positive comparison against main before each POST.
    sha = run.get('head_sha')
    if not re.fullmatch(r'[0-9a-f]{40}', sha or '') or ref_exists(repo, branch):
        return False
    result = gh(f'repos/{repo}/compare/main...{sha}?per_page=1')
    return result.returncode == 0 and json.loads(result.stdout).get('status') in ('ahead', 'diverged')


def main():
    repo = os.environ['REPO']
    own_branch, _ = queue_branch(os.environ.get('HEAD_REF'))
    own_run_id = int(os.environ['RUN_ID'])
    if own_branch is None:
        print('not a main merge-queue ref; nothing to do')
        return
    listed = gh(f'repos/{repo}/actions/runs?event=merge_group&per_page=100')
    if listed.returncode != 0:
        print(f'::warning::could not list merge-queue runs: {listed.stderr.strip()}')
        return
    runs = json.loads(listed.stdout).get('workflow_runs', [])
    pending = []
    for run in stale_runs(runs, repo, own_branch, own_run_id):
        branch, _ = queue_branch(run['head_branch'])
        if not abandoned(repo, branch, run):
            continue
        path = f'repos/{repo}/actions/runs/{run["id"]}'
        cancel = gh('--method', 'POST', path + '/cancel')
        if cancel.returncode:
            print(f'{path}: cancellation failed ({cancel.stderr.strip()})')
            continue
        print(f'{path}: cancellation requested for abandoned {branch}')
        if run.get('run_attempt'):
            pending.append((run, branch, path))

    # A 202 accepts the request. Jobs guarded by always() can still run.
    # Give all requests one shared grace period before bypassing those guards.
    if pending:
        time.sleep(30)
    for run, branch, path in pending:
        result = gh(path)
        if result.returncode:
            continue
        latest = json.loads(result.stdout)
        if (not stale_runs([latest], repo, own_branch, own_run_id)
                or any(latest.get(k) != run[k] for k in ('id', 'run_attempt', 'head_branch', 'head_sha'))
                or not abandoned(repo, branch, latest)):
            continue
        forced = gh('--method', 'POST', path + '/force-cancel')
        if forced.returncode:
            print(f'{path}: force-cancel failed ({forced.stderr.strip()})')
        else:
            print(f'{path}: force-cancel requested for abandoned {branch}')


if __name__ == '__main__':
    try:
        main()
    except Exception as error:  # advisory housekeeping: never block the queue
        print(f'::warning::merge-queue supersede skipped: {error}')
    sys.exit(0)
