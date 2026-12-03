#!/usr/bin/env python3
"""Cancel workflow runs of merge-queue groups GitHub has already abandoned.

When an entry ahead in the queue fails, GitHub rebuilds every later entry as a
new group (a new `gh-readonly-queue/main/pr-<N>-<base>` ref) but leaves the old
group's runs executing. Each abandoned full CI run costs about 600
runner-minutes and holds runners the live groups are waiting for.

A run is cancelled only when all of these hold:
  * it is a merge_group run of this repository that has not completed;
  * its queue ref names the same PR as the group that started this run, with a
    different base, and its run id is lower (it was created earlier);
  * its queue ref no longer exists, so GitHub has discarded that group.
Anything unexpected cancels nothing. The script never fails the caller.
"""
import json
import os
import re
import subprocess
import sys
import urllib.parse

QUEUE_REF = re.compile(r'^(?:refs/heads/)?(gh-readonly-queue/main/pr-(\d+)-[0-9a-f]{40})$')
ACTIVE = {'queued', 'in_progress', 'waiting', 'pending', 'requested'}


def queue_branch(ref):
    match = QUEUE_REF.fullmatch(ref or '')
    return (match[1], match[2]) if match else (None, None)


def stale_runs(runs, repo, own_branch, own_pr, own_run_id):
    """Candidate runs of older groups of the same PR. Ref existence is checked separately."""
    picked = []
    for run in runs:
        branch, pr = queue_branch(run.get('head_branch'))
        if (branch is None or pr != own_pr or branch == own_branch
                or run.get('event') != 'merge_group' or run.get('status') not in ACTIVE
                or (run.get('head_repository') or {}).get('full_name') != repo
                or not isinstance(run.get('id'), int) or run['id'] >= own_run_id):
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
    return 'HTTP 404' not in result.stderr


def main():
    repo = os.environ['REPO']
    own_branch, own_pr = queue_branch(os.environ.get('HEAD_REF'))
    own_run_id = int(os.environ['RUN_ID'])
    if own_branch is None:
        print('not a main merge-queue ref; nothing to do')
        return
    listed = gh(f'repos/{repo}/actions/runs?event=merge_group&per_page=100')
    if listed.returncode != 0:
        print(f'::warning::could not list merge-queue runs: {listed.stderr.strip()}')
        return
    runs = json.loads(listed.stdout).get('workflow_runs', [])
    gone = {}
    for run in stale_runs(runs, repo, own_branch, own_pr, own_run_id):
        branch = run['head_branch']
        if branch not in gone:
            gone[branch] = not ref_exists(repo, branch)
        if not gone[branch]:
            print(f'keep run {run["id"]} ({run.get("name")}): {branch} still exists')
            continue
        cancel = gh('--method', 'POST', f'repos/{repo}/actions/runs/{run["id"]}/cancel')
        state = 'cancelled' if cancel.returncode == 0 else f'not cancelled ({cancel.stderr.strip()})'
        print(f'run {run["id"]} ({run.get("name")}) of abandoned {branch}: {state}')


if __name__ == '__main__':
    try:
        main()
    except Exception as error:  # advisory housekeeping: never block the queue
        print(f'::warning::merge-queue supersede skipped: {error}')
    sys.exit(0)
