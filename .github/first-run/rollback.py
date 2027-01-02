#!/usr/bin/env python3
"""Upgrade an installed release package, go back by the documented steps, and upgrade again.
Every line that matters starts with RESULT. The script fails when one of them is FAIL."""
import glob, hashlib, json, os, re, subprocess, sys, time
KIND, BASE, DATA = os.environ['RUNTIME_KIND'], 'http://127.0.0.1:8080', '/var/lib/crewship'
OLD, NEW = glob.glob('old/*.deb')[0], glob.glob('pkg/*.deb')[0]
T0, BAD = time.time(), []
def log(*a): print('%6.1f' % (time.time() - T0), *a, flush=True)
def result(name, ok, detail=''):
    log('RESULT', KIND, name, {True: 'PASS', False: 'FAIL', None: 'INFO'}[ok], detail)
    if ok is False: BAD.append(name)
def sh(c, t=300):
    r = subprocess.run(c, shell=True, capture_output=True, text=True, timeout=t); return r.returncode, (r.stdout + r.stderr).strip()
def cli(*a, t=300, inp=None, js=False):
    try: r = subprocess.run(['crewship', '--server', BASE, '--no-color'] + (['-f', 'json'] if js else []) + list(a), capture_output=True, text=True, timeout=t, input=inp)
    except subprocess.TimeoutExpired: return 'TIMEOUT', ''
    return r.returncode, r.stdout if js and r.returncode == 0 else r.stdout + r.stderr
def must(*a, **k):
    rc, out = cli(*a, **k); log('cli', ' '.join(a)[:100], '->', rc, out.strip()[-200:].replace('\n', ' | '))
    if rc: raise SystemExit('setup failed')
    return out
def js(*a):
    rc, out = cli(*a, js=True)
    try: return json.loads(out)
    except Exception: return {'rc': rc, 'out': out[-400:]}
def ready(t=120):
    end, s = time.time() + t, time.time()
    while time.time() < end:
        if sh('curl -s -o /dev/null -w "%{http_code}" -m 2 ' + BASE + '/healthz')[1] == '200': return round(time.time() - s, 1)
        time.sleep(1)
def journal(n=25): return sh('sudo journalctl -u crewship --no-pager -o cat -n %d | cut -c1-400' % n)[1]
def ask(chat, word, t=420):
    s = time.time(); rc, out = cli('run', 'one', '--chat', chat, '--no-stream', '-q', '-p', 'SAY<<%s>>' % word, t=t)
    if 'environment setup failed' in out:
        print('SETUP FAILURE', out[-3000:]); print(sh("sudo journalctl -u crewship --no-pager -o cat | grep -iE 'setup|provision|install|version|opencode' | tail -60 | cut -c1-1200")[1])
        for c in sh('sudo %s ps -aq' % ('podman' if 'podman' in os.environ.get('RUNTIME_KIND', '') else 'docker'))[1].split():
            print(c, sh("sudo %s exec %s sh -lc 'command -v opencode; opencode --version; npm ls -g --depth=0' 2>&1 | tail -15" % ('podman' if 'podman' in os.environ.get('RUNTIME_KIND', '') else 'docker', c))[1])
    return rc == 0 and word in out, '%.0fs rc=%s %r' % (time.time() - s, rc, out[-250:])
DUMP = r'''
import sqlite3,json,sys
c=sqlite3.connect('/tmp/dbcopy/db'); c.text_factory=lambda b:b.decode('utf8','replace'); out={}
for (t,) in c.execute("select name from sqlite_master where type='table' and name not like 'sqlite_%' and name not like '%_fts%'").fetchall():
    cols=[r[1] for r in c.execute('pragma table_info("%s")'%t)]
    out[t]={'cols':cols,'rows':[[repr(v)[:4000] for v in r] for r in c.execute('select * from "%s"'%t)]}
print(json.dumps({'check':c.execute('pragma integrity_check').fetchone()[0],'tables':out}))
'''
def dump():
    open('/tmp/dump.py', 'w').write(DUMP)
    sh('sudo rm -rf /tmp/dbcopy; mkdir /tmp/dbcopy'); db = sh("sudo find %s -maxdepth 1 -name '*.db' -size +100k | head -1" % DATA)[1]
    for x in ('', '-wal'): sh('sudo test -e %s%s && sudo cp %s%s /tmp/dbcopy/db%s; sudo chown -R $(id -un) /tmp/dbcopy' % (db, x, db, x, x))
    rc, out = sh('python3 -I /tmp/dump.py'); d = json.loads(out); result('database integrity', d['check'] == 'ok', d['check'][:200]); return d['tables']
CORE = 'workspaces users workspace_members crews crew_members agents agent_credentials credentials chats conversation_messages chat_attachments attachments missions mission_comments mission_tasks issue_executions assignments'.split()
VOLATILE = re.compile(r'^(updated_at|last_|status$|.*_seen|heartbeat|version$|synced|checked)')
COUNTERS = {('users', 'authority_revision'), ('workspaces', 'authority_revision')}
def counters(d): return {(t, r[d[t]['cols'].index('id')]): int(r[d[t]['cols'].index(c)]) for t, c in COUNTERS for r in d[t]['rows']}
def lost(base, now):
    """Rows of the first database that the second one does not hold unchanged, by table."""
    out = {}
    for t, b in base.items():
        if t not in now: out[t] = 'table is gone'; continue
        keep = [c for c in b['cols'] if c in now[t]['cols'] and not VOLATILE.search(c) and (t, c) not in COUNTERS]
        pick = lambda d: {json.dumps([r[d['cols'].index(c)] for c in keep]) for r in d['rows']}
        miss = pick(b) - pick(now[t])
        if miss: out[t] = '%d of %d, e.g. %s' % (len(miss), len(b['rows']), sorted(miss)[0][:200])
    return out
def columns(base, now):
    """Names of the columns that changed, by table; no values."""
    out = {}
    for t in CORE:
        if t not in base or t not in now or 'id' not in base[t]['cols']: continue
        b, n = base[t], now[t]; i, k = b['cols'].index('id'), n['cols'].index('id'); rows = {r[k]: r for r in n['rows']}
        for r0 in b['rows']:
            r1 = rows.get(r0[i])
            if r1 is None: out.setdefault(t, set()).add('ROW MISSING'); continue
            for c in b['cols']:
                if c in n['cols'] and not VOLATILE.search(c) and r0[b['cols'].index(c)] != r1[n['cols'].index(c)]:
                    x, y = r0[b['cols'].index(c)], r1[n['cols'].index(c)]; out.setdefault(t, set()).add(c + (' %s->%s' % (x, y) if x.isdigit() and y.isdigit() else ''))
    return {t: sorted(v) for t, v in out.items()}
def compare(name, base):
    now = dump(); d = lost(base, now); core = {t: v for t, v in d.items() if t in CORE}
    cols = columns(base, now); short = {c.split(' ')[0] for c in cols.get('missions', [])}
    # The issue that was at work during the upgrade is closed by it. Only that one row, and only these columns, may differ.
    settled = name in ('upgrade', 'return') and set(core) == {'missions'} and core['missions'].startswith('1 of ') and 'Long job' in core['missions'] and short <= {'aggregate_revision', 'revision', 'chat_origin_id', 'completed_at'}
    result(name + ': records from before are unchanged', not core or settled, ('only the interrupted issue was closed: %s' % sorted(short)) if settled else core or '%d core rows' % sum(len(base[t]['rows']) for t in CORE if t in base)); log('changed columns', cols); was, is_ = counters(base), counters(now); result(name + ': permission counters never go down', all(is_.get(k, -1) >= v for k, v in was.items())); log('other tables that differ', {t: v[:90] for t, v in d.items() if t not in CORE}); return now
def files():
    rc, out = sh("sudo find %s -type f -size -200k -print0 | sudo xargs -0 grep -l 'MARK-ATTACHMENT\\|MARK-CREWFILE' 2>/dev/null | grep -vE '\\.db|\\.bak|-wal' | sort | xargs -r sudo sha256sum" % DATA); return out
def seen(name, chat, issue, extra=False):
    a = json.dumps([js('crew', 'list'), js('agent', 'list'), js('chat', chat), js('chat', 'attachments', 'list', chat), js('issue', 'get', issue), js('issue', 'comments', issue)])
    want = ['First', 'HELLO-BEFORE', 'note.txt', 'Paint the boat', 'COMMENT-BEFORE']; miss = [w for w in want if w not in a]
    result(name + ': crew, chat, file, issue and comment are shown', not miss, 'missing %s' % miss if miss else '')
    if extra is not None:
        b = a + json.dumps(js('issue', 'list')); result(name + ': later issue is ' + ('there' if extra else 'gone'), ('Made after the upgrade' in b) == extra); result(name + ': later chat text is there', None if not extra else 'HELLO-AFTER' in b, str('HELLO-AFTER' in b))
    rc, out = cli('crew', 'files', 'get', 'first', 'shared/plan.txt'); result(name + ': crew file', 'MARK-CREWFILE' in out, '' if 'MARK-CREWFILE' in out else repr(out[-200:]))
def started(word, since=0):
    n = []
    for l in open('/tmp/model.log'):
        try: e = json.loads(l)
        except ValueError: continue
        if word in e.get('user', '') and e.get('results') == 0 and e['t'] >= since: n.append(e['t'])
    return n
def marks():
    rc, out = cli('crew', 'files', 'get', 'first', 'shared/longjob.txt'); return out.count('LONGJOB-START') if rc == 0 else 0
def runs(slug):
    d = js('routine', 'runs', slug); d = d if isinstance(d, list) else next((v for v in d.values() if isinstance(v, list)), [])
    return sorted({x.get('run_id') for x in d if x.get('run_id')})
def held():
    d = js('work', 'list', '--open'); d = d if isinstance(d, list) else next((v for v in d.values() if isinstance(v, list)), [])
    return [(x.get('id'), x.get('state')) for x in d]
def plans():
    d = js('routine', 'schedules', 'list'); d = d if isinstance(d, list) else next((v for v in d.values() if isinstance(v, list)), [])
    return {x.get('name'): [x.get('enabled'), x.get('next_run_at')] for x in d}
def routine(name, word, cron):
    open('/tmp/%s.json' % name, 'w').write(json.dumps({'dsl_version': '1.0', 'name': name, 'description': 'probe', 'steps': [{'id': 'say', 'type': 'agent_run', 'agent_slug': 'one', 'prompt': 'SAY<<%s>>' % word}]}))
    must('routine', 'save', '--name', name, '--author-crew', 'first', '--definition', '/tmp/%s.json' % name, '--trigger-manual')
    must('routine', 'schedules', 'create', '--slug', name, '--name', name, '--cron', cron)
def install(deb, flags=''):
    s = time.time(); rc, out = sh('sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends %s ./%s' % (flags, deb), 600)
    log('apt', flags, os.path.basename(deb), 'rc', rc, '%.0fs' % (time.time() - s), out[-300:].replace('\n', ' | ')); return rc
def version(): return sh('crewship version | head -1')[1]
def migrations(d): return {json.dumps(r) for r in d.get('_migrations', {'rows': []})['rows']}
AS = 'sudo -u crewship CREWSHIP_DATA_DIR=/var/lib/crewship '
def go_back(name):
    """The documented steps, word for word."""
    rc, out = sh('sudo systemctl stop crewship'); log('stop', rc, out)
    rc, out = sh(AS + 'crewship db restore-snapshot --list --local'); log('snapshots', rc, out[-1500:])
    snap = [l for l in out.splitlines() if 'before the last upgrade' in l]; names = re.findall(r'\S+\.bak\b', out.split('from before the last upgrade')[0])[-1:]; log('chosen', names[:3])
    f = names[0].strip('"\',:()') if names else ''; rc, out = sh(AS + 'crewship db restore-snapshot %s --local --yes' % f, 600)
    if rc and '--composio-key-revoked' in out:
        result(name + ': the restore asks for a further confirmation', None, out[-500:]); rc, out = sh(AS + 'crewship db restore-snapshot %s --local --yes --composio-key-revoked' % f, 600)
    result(name + ': snapshot restored', rc == 0, 'rc=%s %s' % (rc, out[-1500:]))
    if rc: return False
    result(name + ': older package installed', install(OLD, '--allow-downgrades') == 0)
    result(name + ': service stays stopped until started', sh('systemctl is-active crewship')[1] != 'active')
    rc, out = sh('sudo systemctl start crewship'); r = ready(); result(name + ': older version runs', r is not None, 'ready after %ss, %s' % (r, version()))
    if r is None: log(journal(40))
    return r is not None

log('packages', OLD, NEW, '|', version()); r = ready()
if r is None: print(journal(40)); raise SystemExit('the release did not start')
sh('mkdir -p ~/.crewship'); pw = os.urandom(12).hex() + 'Aa1!'
sh('sudo install -m 0600 -o $(id -un) "$(sudo find %s -maxdepth 2 -name bootstrap-token | head -1)" /tmp/setup-code' % DATA)
rc, out = cli('init', '--setup-token-file', '/tmp/setup-code', '--email', 'admin@example.com', '--name', 'First Admin', '--password-stdin', inp=pw + '\n', js=True)
if rc: raise SystemExit('init failed rc=%s' % rc)
os.environ['CREWSHIP_WORKSPACE'] = json.loads(out)['workspace_id']
if cli('login', '--email', 'admin@example.com', '--password-stdin', inp=pw + '\n')[0]: raise SystemExit('login failed')
must('crew', 'create', '--name', 'First', '--slug', 'first', '--memory-mb', '8192', '--allow-private-endpoints')
must('credential', 'create', '--name', 'models', '--provider', 'OLLAMA', '--type', 'ENDPOINT_URL', '--value', 'http://%s:11500/v1' % os.environ.get('MODEL_HOST', 'host.docker.internal'))
must('agent', 'create', '--crew', 'first', '--name', 'One', '--slug', 'one', '--cli-adapter', 'OPENCODE', '--llm-model', 'ollama/scripted', '--tool-profile', 'FULL', '--memory')
must('agent', 'create', '--crew', 'first', '--name', 'Lead', '--slug', 'boss', '--role', 'LEAD', '--cli-adapter', 'OPENCODE', '--llm-model', 'ollama/scripted', '--tool-profile', 'FULL', '--memory')
d = js('chat', 'create', 'one'); chat = d.get('id') or d.get('chat_id')
result('release: agent replies', *ask(chat, 'HELLO-BEFORE'))
open('/tmp/note.txt', 'w').write('MARK-ATTACHMENT one\n'); open('/tmp/plan.txt', 'w').write('MARK-CREWFILE one\n')
must('chat', 'attach', chat, '/tmp/note.txt'); must('crew', 'files', 'save', 'first', 'shared/plan.txt', '--file', '/tmp/plan.txt')
d = js('issue', 'create', '--crew', 'first', '--delegate', 'one', '--title', 'Paint the boat', '--description', 'SAY<<PAINTED>>', '--status', 'TODO'); issue = d.get('identifier'); log('issue', issue, str(d)[:200])
if not issue: raise SystemExit('no issue')
must('issue', 'comment', issue, 'COMMENT-BEFORE'); log('start', cli('issue', 'start', issue))
for _ in range(60):
    st = js('issue', 'get', issue).get('status')
    if st in ('REVIEW', 'DONE', 'FAILED', 'BACKLOG'): break
    time.sleep(3)
log('issue status', st); time.sleep(8)
routine('plan-active', 'TICK-ACTIVE', '* * * * *'); routine('plan-paused', 'TICK-PAUSED', '* * * * *')
d = js('routine', 'schedules', 'list'); d = d if isinstance(d, list) else next((v for v in d.values() if isinstance(v, list)), [])
for x in d:
    if x.get('name') == 'plan-paused': must('routine', 'schedules', 'disable', x['id'])
paused_at = time.time() + 2; log('plans', plans())
NEW_SETTLES = os.environ.get('NEW_SETTLES') == '1'
MODE = os.environ.get('SCENARIO', 'full'); NAP = '300' if MODE == 'proc-ends' else '1500'
def agents():
    return sh('ps -eo pid,etimes,args | grep "[o]pencode.exe run" | cut -c1-60')[1].strip()
d = js('issue', 'create', '--crew', 'first', '--delegate', 'one', '--title', 'Long job', '--description', 'RUN<<echo LONGJOB-START | tee -a /crew/shared/longjob.txt; sleep %s; echo ENDED>>' % NAP, '--status', 'TODO'); long_issue = d.get('identifier')
if not long_issue: raise SystemExit('no long issue')
seen('release', chat, issue, None); base = dump(); before_files = files(); log('files', before_files.replace('\n', ' | ')); log('rows', {t: len(base[t]['rows']) for t in CORE if t in base})

if MODE in ('stop-chat', 'stop-crew-chat'):
    import threading; threading.Thread(target=lambda: log('chat run ended', cli('run', 'one', '--chat', chat, '--no-stream', '-q', '-p', 'RUN<<echo LONGJOB-START | tee -a /crew/shared/longjob.txt; sleep 1500>>', t=1400)), daemon=True).start()
else: log('long start', cli('issue', 'start', long_issue))
for _ in range(60):
    if marks(): break
    time.sleep(2)
result('release: a task works when the snapshot is taken', marks() == 1, '%d starts, issue %s' % (marks(), js('issue', 'get', long_issue).get('status')))
def helpers(when): log('internal-run-capture', when, '|', sh("ps -eo pid,uid,etimes,args | grep internal-run-capture | grep -v grep | cut -c1-220")[1] or 'none')
def diagnose(when):
    helpers(when)
    # Names, sizes, times and the end of the run's record; no texts of the agent and no secrets.
    log('DIAGNOSIS', when); work = [w[0] for w in held()]
    for w in work:
        rc, out = cli('work', 'get', w, js=True); print('work get', w, rc, out[:2500])
    rc, dirs = sh("sudo find /var/lib/crewship -name identity.json -printf '%T@ %h\\n' | sort -n | tail -3 | cut -d' ' -f2-")
    for d in dirs.split():
        run = os.path.basename(d); print('run directory', d)
        print(sh("sudo find %s -printf '%%P %%s bytes %%TY-%%Tm-%%TdT%%TH:%%TM:%%TS %%m %%u\\n' | sort" % d)[1])
        keep = ('complete', 'reason', 'exit_code', 'exited', 'signal', 'stream_bytes', 'stopped', 'at', 'started_at', 'ended_at', 'finished_at', 'version', 'sequence', 'offset', 'bytes', 'state', 'status', 'pid', 'exec_id')
        def shape(v, k=''):
            if isinstance(v, dict): return {a: shape(b, a) for a, b in v.items()}
            if isinstance(v, list): return 'list of %d' % len(v)
            return v if k.lower() in keep or isinstance(v, (bool, int)) or v is None else '%s, %d characters' % (type(v).__name__, len(str(v)))
        for f in sh("sudo find %s -name '*.json' -size -200k" % d)[1].split():
            try: print(f[len(d) + 1:], json.dumps(shape(json.loads(sh('sudo cat ' + f)[1])))[:1500])
            except Exception as e: print(f, 'not read:', type(e).__name__)
        print('by name', sh("sudo find /var/lib/crewship -path '*%s*' -printf '%%p %%s %%TT\\n'" % run)[1][:3000])
        for f in ('stop-requested', 'stop-confirmed'): print(f, '->', sh("sudo head -c 400 %s/%s" % (d, f))[1])
        idn = sh("sudo cat %s/identity.json" % d)[1]; print('identity', re.findall(r'"(?:exec_id|type|kind|provider|runtime)": *"[^"]{1,80}"', idn))
        for f in sh("sudo find %s -name events.jsonl" % d)[1].split():
            try: print(f[len(d) + 1:], 'last event', json.dumps(shape(json.loads(sh("sudo tail -n 1 " + f)[1])))[:900])
            except Exception as e: print(f, 'last event not read:', type(e).__name__)
        ids = sh("sudo cat %s/identity.json" % d)[1]; ex = re.search(r'"exec_id": *"([0-9a-f]{12,64})"', ids); ex = ex and ex.group(1)
        sock = next((s for s in ('/run/podman/podman.sock', '/var/run/docker.sock') if sh('sudo test -S ' + s)[0] == 0), '')
        rc, out = sh("sudo curl -s -m 5 --unix-socket %s http://d/v1.41/exec/%s/json" % (sock, ex))
        try: e = json.loads(out); print('exec by the API', sock, {k: e.get(k) for k in ('Running', 'ExitCode', 'Pid', 'message')})
        except Exception: print('exec by the API not read', rc, out[:200])
        raw = open('/tmp/state.copy', 'rb').read() if sh('sudo cp /var/lib/crewship/state.db /tmp/state.copy && sudo chmod 644 /tmp/state.copy')[0] == 0 else b''
        seen = set(); dec = json.JSONDecoder()
        for m in re.finditer(re.escape(('"id":"%s"' % run).encode()), raw):
            for s in [x.start() + max(0, m.start() - 9000) for x in re.finditer(rb'\{"', raw[max(0, m.start() - 9000):m.start() + 1])]:
                try: r, _ = dec.raw_decode(raw[s:s + 60000].decode('utf8', 'replace'))
                except Exception: continue
                if not isinstance(r, dict) or r.get('id') != run: continue
                o = r.get('output') or {}; q = r.get('stop_request'); line = json.dumps({'last_activity': r.get('last_activity'), 'status': r.get('status'), 'stop_origin': r.get('stop_origin'), 'stop_journal_pending': r.get('stop_journal_pending'), 'stop_request': q and {k: v for k, v in q.items() if k in ('origin', 'requested_at', 'at', 'state')}, 'output': {k: o.get(k) for k in ('version', 'acknowledged', 'unprojected')}, 'retained_result': bool(o.get('retained_result')), 'output_keys': sorted(o)})
                if line not in seen: seen.add(line); print('run record (also older copies of it):', line)
                break
        look = open(os.path.join(os.path.dirname(os.path.abspath(__file__)), 'look.sh')).read().replace('RUNMARK', run); open('/tmp/look.sh', 'w').write(look)
        for c in sh("sudo podman ps --format '{{.Names}}'")[1].split():
            print('look of the server in', c, '->', sh("""sudo timeout 20 podman exec --user 1001:1001 %s sh -c "$(cat /tmp/look.sh)"; echo "exit $?" """ % c)[1][-700:])
            t1 = time.time(); sh("""sudo timeout 20 podman exec --user 1001:1001 %s sh -c "$(cat /tmp/look.sh)" """ % c); print('it took %.2f s, the server allows 1.5 s' % (time.time() - t1))
            print('ps in the crew container', sh("sudo podman exec %s ps -eo pid,ppid,uid,stat,args | cut -c1-170" % c)[1][:2500]); print('profile of process 1', sh("sudo podman exec %s cat /proc/1/attr/current" % c)[1][:200])
            open('/tmp/procs.sh', 'w').write('for p in /proc/[0-9]*; do [ -r "$p/environ" ] && head -c1 "$p/environ" > /dev/null 2>&1 && e=readable || e=closed; echo "$(cat "$p/stat" 2>&1) | environment $e"; done')
            print('processes', sh('sudo timeout 20 podman exec --user 1001:1001 %s sh -c "$(cat /tmp/procs.sh)"' % c)[1][:3500])
    print('helpers on the host', sh("ps -eo pid,ppid,user,etime,stat,args | grep -E 'crewship|conmon' | grep -v grep | cut -c1-170")[1])
    print('server log since the end', sh("sudo journalctl -u crewship --no-pager -o cat --since '-6min' | grep -vE 'GET /|POST /' | tail -25 | cut -c1-500")[1])
def wait_free(limit):
    s = time.time()
    while True:
        ok, out = ask(chat, 'HELLO-FREE')
        if ok or time.time() - s > limit: return ok, 'after %.0fs %s' % (time.time() - s, '' if ok else out)
        time.sleep(15)
if MODE != 'full':
    t0 = time.time(); before = held(); log('open work before', before)
    if MODE == 'restart-old': rc, out = sh('sudo systemctl restart crewship'); result('restart of the same release', rc == 0, out[-200:])
    else: result('upgrade: package installed', install(NEW) == 0)
    r = ready(300); result('service runs', r is not None, version()); log('open work after', held()); log('old agent process after:', agents() or 'none')
    if MODE == 'proc-ends':
        helpers('right after the upgrade'); up = time.time()
        while agents() and time.time() - up < 420: time.sleep(3)
        gone = time.time(); log('the old agent process ended after', round(gone - up), 's', agents() or 'none'); diagnose('at once'); ok, out = wait_free(240); result('proc-ends: the agent is free by itself once its process has ended', ok, '%.0fs after the end, %s' % (time.time() - gone, out))
        diagnose('after the wait')
    elif MODE in ('restart-old', 'upgrade-wait'):
        result(MODE + ': the agent is free again by itself', *wait_free(360))
        for _ in range(10):
            time.sleep(30); st = js('issue', 'get', long_issue).get('status'); log('after the agent is free: issue', st, 'open work', held())
            if st != 'IN_PROGRESS' and not held(): break
        result(MODE + ': the unfinished issue and its work are settled within 5 minutes', st != 'IN_PROGRESS' and not held(), '%s %s' % (st, held()))
        log('what a person sees:', json.dumps(js('issue', 'comments', long_issue))[-700:], '| runs', cli('issue', 'runs', long_issue)[1][-600:], '| inbox', cli('inbox', 'list')[1][-600:])
    else:
        time.sleep(75); ok, out = ask(chat, 'HELLO-CHECK'); result(MODE + ': the agent is held before the remedy', None, 'held' if not ok else 'NOT held: this run proves nothing about the remedy')
        for w, state in held():
            d = js('work', 'get', w); i = d.get('item') or d.get('work') or d; log('work get', state, json.dumps(d)[-1500:])
            if MODE == 'resolve' and state == 'needs_reconciliation': log('work resolve', cli('work', 'resolve', w, '--generation', str(i.get('generation')), '--state', 'failed', '--runtime-stopped', '--reason', 'test: the command has ended'))
        if MODE == 'stop-chat': log('chat stop', cli('chat', 'stop', chat)); time.sleep(10); log('agent process after chat stop:', agents() or 'none')
        if MODE == 'stop-issue': log('issue stop', cli('issue', 'stop', long_issue))
        if MODE == 'host-restart':
            rc, names = sh("sudo podman ps --format '{{.Names}}' | grep crewship-team"); log('containers', names.strip())
            for n in names.split(): log('podman stop/start', n, sh('sudo podman stop -t 10 ' + n + ' && sudo podman start ' + n)[0])
            log('agent process after podman stop/start:', agents() or 'none'); ok, out = wait_free(120); result('host-restart: free after podman stop/start alone', ok, out)
            if not ok: log('service restart', sh('sudo systemctl restart crewship')[0]); ready()
        if MODE in ('like-reboot', 'reboot-resolve'):
            log('service stop', sh('sudo systemctl stop crewship')[0]); log('podman stop all', sh('sudo podman stop -a -t 10')[0]); log('agent process:', agents() or 'none'); log('service start', sh('sudo systemctl start crewship')[0]); ready()
        if MODE in ('stop-crew-resolve', 'reboot-resolve'):
            log('doctor', cli('doctor')[1][-1500:])
            if MODE == 'stop-crew-resolve':
                rc, out = cli('crew', 'stop', 'first'); result('crew stop says it succeeded', rc == 0, out[-200:]); time.sleep(5)
            log('agent process before work resolve:', agents() or 'none')
            for w, state in held():
                log('work get as a person reads it', cli('work', 'get', w)[1][:900])
                d = js('work', 'get', w); i = d.get('item') or d.get('work') or d
                log('work resolve, the process is gone', cli('work', 'resolve', w, '--generation', str(i.get('generation')), '--state', 'failed', '--runtime-stopped', '--reason', 'the crew container was stopped'))
            log('crew start', cli('crew', 'start', 'first'))
        if MODE in ('stop-crew', 'stop-crew-chat'):
            log('crew stop', cli('crew', 'stop', 'first')); rc, out = sh('ps -eo pid,etimes,args | grep "[o]pencode.exe run" | cut -c1-120'); log('agent process after crew stop:', out or 'none'); time.sleep(45); log('open work', held()); log('crew start', cli('crew', 'start', 'first'))
        result(MODE + ': the agent is free after it', *wait_free(180))
    if MODE in ('stop-crew', 'proc-ends', 'like-reboot', 'upgrade-wait') and NEW_SETTLES:
        # The interrupted issue: Failed, one comment, no open work, and the command is not started again.
        end = time.time() + 240
        while time.time() < end and (js('issue', 'get', long_issue).get('status') != 'FAILED' or held()): time.sleep(5)
        time.sleep(70)  # a second comment or start would come with the next pass
        st = js('issue', 'get', long_issue).get('status'); c = js('issue', 'comments', long_issue)
        c = c if isinstance(c, list) else next((v for v in c.values() if isinstance(v, list)), [])
        result(MODE + ': the interrupted issue is Failed', st == 'FAILED', st)
        result(MODE + ': it has exactly one comment', len(c) == 1, '%d: %s' % (len(c), json.dumps(c)[:900]))
        result(MODE + ': no work stays open', not held(), held())
        result(MODE + ': the command was started once', marks() == 1, marks())
        log('runs of the issue', cli('issue', 'runs', long_issue)[1][-700:])
    log('agent process at the end:', agents() or 'none'); seen('the end', chat, issue, None); log('open work at the end', held(), 'starts', marks(), 'issue', js('issue', 'get', long_issue).get('status')); rc, out = sh('ps -eo pid,etimes,args | grep "[s]leep 1500"'); log('the command still runs on the host:', out or 'no')
    print(sh("sudo journalctl -u crewship --no-pager -o cat | grep -iE 'reconcil|unclosed|recover|orphan|lost|stop' | tail -40 | cut -c1-500")[1]); log('FAILED', BAD) if BAD else log('ALL PASSED'); sys.exit(bool(BAD))
result('upgrade: package installed', install(NEW) == 0); r = ready(300); result('upgrade: service runs', r is not None, 'ready after %ss, %s' % (r, version()))
if r is None: print(journal(60)); sys.exit(1)
now = compare('upgrade', base); added = sorted(migrations(now) - migrations(base)); result('upgrade: migrations added', None, [a[:80] for a in added])
seen('upgrade', chat, issue, None); result('upgrade: agent replies in the old chat', *ask(chat, 'HELLO-AFTER'))
rc, out = cli('run', 'one', '--chat', chat, '--no-stream', '-q', '-p', 'RUN<<echo HELLO-TOOL>>', t=420); result('upgrade: a tool call in the old chat', rc == 0 and 'HELLO-TOOL' in out, out[-120:])
d = js('chat', 'create', 'one'); new_chat = d.get('id') or d.get('chat_id'); result('upgrade: agent replies in a new chat', *ask(new_chat, 'HELLO-NEWCHAT'))
time.sleep(65); log('upgrade: long job', marks(), 'starts, issue', js('issue', 'get', long_issue).get('status')); log('upgrade: open work', held()); rc, out = ask(chat, 'HELLO-MINUTE'); result('upgrade: the agent is free within two minutes', rc, out) if rc else log('upgrade: still held', out); log('upgrade: plans', plans(), 'active ticks', len(started('TICK-ACTIVE')), 'paused ticks', len(started('TICK-PAUSED', paused_at)))
if not rc:
    log('issue stop', cli('issue', 'stop', long_issue)); time.sleep(20); ok, out = ask(chat, 'HELLO-STOPPED'); result('upgrade: issue stop frees the agent', ok, out)
    for w, state in ([] if ok else held()):
        d = js('work', 'get', w); g = d.get('generation') or (d.get('item') or d.get('work') or {}).get('generation'); log('work get', state, json.dumps(d)[-900:])
        log('work resolve', cli('work', 'resolve', w, '--generation', str(g), '--state', 'failed', '--runtime-stopped', '--reason', 'test: the command has ended'))
    if not ok: result('upgrade: work resolve frees the agent', *ask(chat, 'HELLO-RESOLVED'))
log(js('issue', 'create', '--crew', 'first', '--delegate', 'one', '--title', 'Made after the upgrade', '--description', 'SAY<<LATER>>', '--status', 'TODO').get('identifier')); seen('upgrade with later work', chat, issue, True); time.sleep(5)

if not go_back('return'): log('the service was left stopped'); print(journal(20)); sys.exit(1)
back = time.time(); marks0 = marks(); runs0 = runs('plan-active'); compare('return', base); seen('return', chat, issue, False)
rc, out = cli('chat', chat); result('return: messages of the newer version are readable', rc == 0 and all(w in out for w in ('HELLO-BEFORE', 'HELLO-AFTER', 'HELLO-TOOL')), 'rc=%s %s' % (rc, out[-900:]))
rc, out = cli('chat', new_chat); result('return: chat made by the newer version', None, 'rc=%s %s' % (rc, out[-300:]))
log('return: plans', plans()); log('return: holds', cli('admin', 'instance', 'holds', 'list')[1][-600:])
time.sleep(135); n = {w: len(started(w, back)) for w in ('TICK-ACTIVE', 'TICK-PAUSED')}; n['LONGJOB'] = marks() - marks0; n['runs'] = len(set(runs('plan-active')) - set(runs0))
result('return: nothing starts by itself', not any(n.values()), str(n)); d = js('issue', 'get', long_issue); result('return: the unfinished issue is marked failed', d.get('status') == 'FAILED', str(d.get('status')))
log('return: its comments', json.dumps(js('issue', 'comments', long_issue))[-500:])
resumed = time.time(); log('resume', cli('admin', 'instance', 'holds', 'resume', 'routines')); time.sleep(150); tick = started('TICK-ACTIVE', resumed); new = sorted(set(runs('plan-active')) - set(runs0)); log('after resuming: runs', new, 'model calls at', [round(x - resumed, 1) for x in tick])
result('return: after resuming, the active plan runs once a minute', 1 <= len(new) <= 3, '%d runs, %d model calls' % (len(new), len(tick))); result('return: the paused plan stays paused', not started('TICK-PAUSED', paused_at), str(plans()))
for x in ('plan-active',):
    for y in (lambda d: d if isinstance(d, list) else next((v for v in d.values() if isinstance(v, list)), []))(js('routine', 'schedules', 'list')):
        if y.get('name') == x: log('disable', cli('routine', 'schedules', 'disable', y['id'])); result('return: files are the same', files() == before_files, files()[:600]); result('return: agent replies in the old chat', *ask(chat, 'HELLO-RETURN')); base2 = dump()

result('second upgrade: package installed', install(NEW) == 0); r = ready(300); result('second upgrade: service runs', r is not None, 'ready after %ss, %s' % (r, version()))
compare('second upgrade', base2); seen('second upgrade', chat, issue, None); log('agent processes before the question:', agents() or 'none')
second = ask(chat, 'HELLO-SECOND', 180); result('second upgrade: agent replies', *second)
if not second[0]:
    # A process that outlived the upgrades keeps the container occupied, and the new version waits for it.
    log('agent processes while it is silent:', agents() or 'none')
    log('crew stop', cli('crew', 'stop', 'first')); time.sleep(40); log('crew start', cli('crew', 'start', 'first')); time.sleep(5)
    log('agent processes after the restart of the crew:', agents() or 'none')
    result('second upgrade: agent replies after crew stop and start', *ask(chat, 'HELLO-RESTARTED', 180))
base3 = dump()

# The mistake: the older package without the restore. It must refuse, and the newer package must get everything back.
rc = install(OLD, '--allow-downgrades'); r = ready(45); result('older package without a restore: refuses to run', r is None, 'apt rc=%s ready=%s' % (rc, r)); log(journal(12))
install(NEW); sh('sudo systemctl reset-failed crewship; sudo systemctl start crewship'); r = ready(120); result('newer package again: service runs', r is not None, 'ready after %ss' % r)
compare('newer package again', base3); result('newer package again: agent replies', *ask(chat, 'HELLO-LAST'))
log('FAILED', BAD) if BAD else log('ALL PASSED'); sys.exit(bool(BAD))
