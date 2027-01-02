#!/usr/bin/env python3
"""First run from the installed package, as the default service account."""
import json, os, re, subprocess, sys, threading, time
KIND = os.environ.get('LABEL') or ' '.join(filter(None, (os.environ['RUNTIME_KIND'], os.environ.get('ACCOUNT'), os.environ.get('REAL_MODEL')))); BASE = 'http://127.0.0.1:8080'
ENGINE = 'sudo docker' if os.environ['RUNTIME_KIND'] == 'docker' else 'sudo podman'; LEGACY = os.environ.get('EXPECT') == 'legacy'
T0 = time.time(); LOCK = threading.Lock()
def log(*a):
    with LOCK: print('%6.1f' % (time.time() - T0), *a, flush=True)
def result(name, ok, detail=''): log('RESULT', KIND, name, {True: 'PASS', False: 'FAIL', None: 'INFO'}[ok], detail)
def sh(c, t=120):
    try: r = subprocess.run(c, shell=True, capture_output=True, text=True, timeout=t); return (r.stdout + r.stderr).strip()
    except subprocess.TimeoutExpired: return 'TIMEOUT'
def cli(*a, t=600, inp=None, js=True):
    try: r = subprocess.run(['crewship', '--server', BASE, '--no-color'] + (['-f', 'json'] if js else []) + list(a), capture_output=True, text=True, timeout=t, input=inp)
    except subprocess.TimeoutExpired as e: return 'TIMEOUT', str(e.stdout or '')
    return r.returncode, (r.stdout if js and r.returncode == 0 else r.stdout + r.stderr)
def must(*a, **k):
    rc, out = cli(*a, js=False, **k); log('cli', ' '.join(a)[:110], '->', rc, out.strip()[-160:].replace('\n', ' | '))
    if rc: raise SystemExit('setup failed')
    return out
def js(*a):
    rc, out = cli(*a)
    try: return json.loads(out)
    except Exception: return {'rc': rc, 'out': out[-300:]}
def new_chat(agent): d = js('chat', 'create', agent); return d.get('id') or d.get('chat_id')
def send(agent, chat, text, t=600): return cli('run', agent, '--chat', chat, '--no-stream', '-q', '-p', text, t=t, js=False)
def turns(chat):
    """The raw response, because `crewship chat` reads 10 MB at most."""
    d = js('api', 'request', 'GET', '/api/v1/chats/%s/messages' % chat, '--query', 'limit=500', '--max-response-bytes', '300000000', '--timeout', '120s')
    if not isinstance(d.get('messages'), list): d = js('api', 'request', 'GET', '/api/v1/chats/%s/messages?limit=500' % chat)
    return d['messages'] if isinstance(d.get('messages'), list) else []
def alive(mark): return sh("pgrep -fc '^sleep %s$'" % mark) not in ('0', '')
def wait(f, t, step=.5):
    end = time.time() + t; s = time.time()
    while time.time() < end:
        if f(): return round(time.time() - s, 1)
        time.sleep(step)
    return None
def ready(t=90): return wait(lambda: sh('curl -s -o /dev/null -w "%{http_code}" -m 2 ' + BASE + '/healthz') == '200', t)
def last_run(chat):
    d = js('run', 'list'); d = d if isinstance(d, list) else []
    return next((x for x in d if x.get('chat_id') == chat), {})
def bg(f, *a): t = threading.Thread(target=f, args=a); t.start(); return t
seen = {}
def sampler():
    while True:
        for line in sh("sudo find /var/lib/crewship/run-output -mindepth 1 -maxdepth 1 -printf '%f %u\\n'", 10).splitlines():
            if line not in seen: seen[line] = round(time.time() - T0, 1)
        time.sleep(.5)
def captured(chat):
    """Proof of protected capture: the run's own directory in the service account's spool."""
    rid = str(last_run(chat).get('id')); hit = [k for k in seen if k.startswith(rid)]
    rec = sh("sudo strings -n 8 /var/lib/crewship/state.db | grep -F '%s' | grep -oE '\"output\":\\{\"[^}]{0,200}' | tail -1" % rid)
    return bool(hit), 'run=%s spool=%s record=%s' % (rid, hit, rec[:220])
def record(chat, name='protected capture used'):
    good, d = captured(chat); result('older path, no protected record' if LEGACY else name, good != LEGACY, d)
def inside(c): return sh("%s exec $(%s ps -q | head -1) sh -c '%s'" % (ENGINE, ENGINE, c), 30)
def beats(f): n = inside('wc -l < /tmp/' + f); return int(n) if n.isdigit() else -1
def agents(): return sh("pgrep -fa opencode | cut -c1-90 | head -12")
HELD_PROBE = """for f in /tmp/crewship-direct-*.pid; do [ -f "$f" ] || continue; read -r pid stamp < "$f"; echo "file $f pid=$pid stamp=$stamp stat=$(cat /proc/$pid/stat 2>&1 | cut -c1-60)"; e=$(LC_ALL=C /bin/kill -0 -- "-$pid" 2>&1); echo "  group of the run rc=$? $e"; e=$(LC_ALL=C /bin/kill -0 "-$pid" 2>&1); echo "  without -- rc=$? $e"; done
e=$(LC_ALL=C /bin/kill -0 $$ 2>&1); echo "self rc=$? $e"; g=$(awk '{print $5}' /proc/$$/stat); e=$(LC_ALL=C /bin/kill -0 -- "-$g" 2>&1); echo "own group $g rc=$? $e"; e=$(LC_ALL=C /bin/kill -0 "-$g" 2>&1); echo "own group without -- rc=$? $e"; id -u; cat /proc/self/attr/current"""
def probe(chat):
    """What the liveness check can see while a run is still held."""
    rid = str(last_run(chat).get('id')); log('probe: run', rid, json.dumps(last_run(chat))[:500])
    item = re.search(r'work item (\w+)', send('one', chat, 'SAY<<PROBE>>', t=60)[1]); log('probe: work item', json.dumps(js('work', 'get', item.group(1)))[:1500] if item else 'not named')
    for u in ('', '--user 0 '):
        for line in sh(ENGINE + ' exec ' + u + '$(' + ENGINE + " ps -q | head -1) sh -c '" + HELD_PROBE.replace("'", "'\\''") + "'", 30).splitlines(): log('probe', u or 'agent', '|', line[:230])
    log('probe: execs', sh(ENGINE + ' inspect $(' + ENGINE + " ps -q | head -1) --format '{{.ExecIDs}} {{.AppArmorProfile}}'")[:600])
def safe(f):
    try: f()
    except BaseException as e: result(f.__name__, False, 'test error: %r' % e)

def setup():
    sh('mkdir -p ~/.crewship')
    pw = os.urandom(12).hex() + 'Aa1!'
    sh('sudo install -m 0600 -o $(id -un) "$(sudo find /var/lib/crewship -maxdepth 2 -name bootstrap-token | head -1)" /tmp/setup-code')
    rc, out = cli('init', '--setup-token-file', '/tmp/setup-code', '--email', 'admin@example.com', '--name', 'First Admin', '--password-stdin', inp=pw + '\n')
    log('init rc', rc, re.sub(r'(crew|cs)[A-Za-z]*_[A-Za-z0-9_\-]{8,}', '***', out)[-300:].replace('\n', ' | ') if rc else 'ok')
    if rc: raise SystemExit('init failed')
    os.environ['CREWSHIP_WORKSPACE'] = json.loads(out)['workspace_id']
    rc, out = cli('login', '--email', 'admin@example.com', '--password-stdin', inp=pw + '\n', js=False); log('login rc', rc)
    if rc: raise SystemExit('login failed')
    must('crew', 'create', '--name', 'First', '--slug', 'first', '--allow-private-endpoints')
    host = os.environ.get('MODEL_HOST', 'host.docker.internal')
    must('credential', 'create', '--name', 'models', '--provider', 'OLLAMA', '--type', 'ENDPOINT_URL', '--value', 'http://%s:11500/v1' % host)
    real = os.environ.get('REAL_MODEL')
    for slug, model, extra in [('one', 'scripted', []), ('two', 'scripted', ['--role', 'LEAD']), ('brief', 'scripted', ['--timeout', '60'])] + ([('real', real, ['--timeout', '1500'])] if real else []):
        must('agent', 'create', '--crew', 'first', '--name', slug.title(), '--slug', slug, '--cli-adapter', 'OPENCODE', '--llm-model', 'ollama/' + model, '--tool-profile', 'FULL', '--memory', *extra)

def first_reply():
    c = new_chat('one'); s = time.time(); rc, out = send('one', c, 'SAY<<HELLO-1>>'); ok = rc == 0 and 'HELLO-1' in out
    result('scripted first reply', ok, 'rc=%s %.0fs %r' % (rc, time.time() - s, out[-400:]))
    record(c)
    rc, out = send('one', c, 'RUN<<id -u; echo tool-$((6*7))>>'); result('scripted shell tool', 'tool-42' in out, repr(out[-200:]))
    return ok
def real_reply():
    c = new_chat('real'); s = time.time(); rc, out = send('real', c, 'Reply with exactly one word: READY', t=900)
    result('real model reply', rc == 0 and 'READY' in out.upper(), 'rc=%s %.0fs %r' % (rc, time.time() - s, out[-300:])); log(*captured(c))
    s = time.time(); rc, out = send('real', c, 'Use the shell tool to run this command and tell me its output: expr 1234 \\* 77', t=900)
    result('real model shell tool', '95018' in out, 'rc=%s %.0fs %r' % (rc, time.time() - s, out[-400:]))
    parts = cli('chat', c, '--parts', js=False)[1]; log('real parts', parts[-900:].replace('\n', ' | '))
def real_tools():
    c = new_chat('real'); s = time.time(); rc, out = send('real', c, 'Call the create_issue tool with request_key "real-1" and title "Written by a real model". Then reply DONE.', t=1500)
    result('real model tool: create issue', 'Written by a real model' in json.dumps(js('issue', 'list')), 'rc=%s %.0fs %r' % (rc, time.time() - s, out[-400:]))
def restart_in_work():
    c = new_chat('one'); box = []
    t = bg(lambda: box.append(send('one', c, 'RUN<<echo x | tee -a /tmp/count-r; sleep 41; echo RESTART-$(wc -l < /tmp/count-r)>>')))
    if wait(lambda: alive(41), 60) is None: result('restart during work', False, 'work never started'); t.join(); return
    time.sleep(3); rid = last_run(c).get('id'); log('record before restart', *captured(c))
    s = time.time(); sh('sudo systemctl restart crewship', 120); log('restart took %.1f' % (time.time() - s), 'ready after', ready(), 'work still alive', alive(41))
    over = wait(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None), 120, 1); text = wait(lambda: any(m['role'] != 'user' and m['content'] for m in turns(c)), 60, 1)
    result('restart: run over and message shown', over is not None and text is not None, 'run over after %ss from ready, message %ss later' % (over, text)); time.sleep(45); t.join()
    if over is None: probe(c)
    replies = [m['content'][:300] for m in turns(c) if m['role'] != 'user']; r = last_run(c)
    told = len(replies) == 1 and ('RESTART-1' in replies[0] or 'ended before' in replies[0] or 'restart' in replies[0].lower())
    result('restart during work: one true message, run over', told and r.get('status') != 'RUNNING', 'run=%s status=%s replies=%r' % (rid, r.get('status'), replies))
    rc, out = send('one', c, 'SAY<<AFTER-RESTART>>'); result('chat free after restart', 'AFTER-RESTART' in out, repr(out[-200:]))
    rc, out = send('one', c, 'RUN<<echo NEXT-$((40+2))>>'); result('next message works after restart', 'NEXT-42' in out, repr(out[-160:]))
def exec_answers():
    if not os.environ.get('RUNTIME_KIND', '').startswith('podman'): return
    c = new_chat('two'); t = bg(lambda: send('two', c, 'RUN<<sleep 33; echo ANSWERS>>')); wait(lambda: alive(33), 60); time.sleep(2)
    log('service processes', sh("systemctl status crewship --no-pager -n 0 | tail -12", 20))
    log('exec inspect while working', sh("""C=$(sudo podman ps -q | head -1); for e in $(sudo podman inspect $C --format '{{range .ExecIDs}}{{.}} {{end}}'); do sudo curl -sS -m 8 -o /dev/null -w "$e %{http_code} %{time_total}s\\n" --unix-socket /run/podman/podman.sock http://d/v1.41/exec/$e/json 2>&1; done; sudo curl -sS -m 8 -o /dev/null -w "container %{http_code} %{time_total}s\\n" --unix-socket /run/podman/podman.sock http://d/v1.41/containers/$C/json 2>&1""", 90))
    t.join()
PROBE = """C=$(sudo podman ps -q | head -1); for e in $(sudo podman inspect $C --format '{{range .ExecIDs}}{{.}} {{end}}'); do sudo curl -sS -m 4 -o /dev/null -w "$e %{http_code} %{time_total}s\\n" --unix-socket /run/podman/podman.sock http://d/v1.41/exec/$e/json 2>&1; done; ps -eo pid,ppid,stat,wchan:22,etime,args | grep -E 'sleep 30[0-9]|run-stop|podman .*(kill|exec)|conmon.*exec|runc' | grep -v grep | cut -c1-190"""
INSIDE = r"""for p in /proc/[0-9]*; do [ "$(tr '\0' ' ' < $p/cmdline 2>/dev/null)" = "sleep $1 " ] && n=${p#/proc/}; done
[ -n "$n" ] || { echo "target not found"; exit 9; }
set -- $(cat /proc/$n/stat); start=${22}
echo "target $n label $(cat /proc/$n/attr/current) | self $(cat /proc/self/attr/current)"
if [ "$MODE" = term ]; then kill -TERM $n; echo "kill rc=$?"; else /usr/local/bin/crewship-sidecar run-stop-process --pid $n --starttime $start; echo "helper rc=$?"; fi"""
def podman_stop():
    if not os.environ.get('RUNTIME_KIND', '').startswith('podman'): return
    log('versions', sh('. /etc/os-release; echo $PRETTY_NAME; podman --version; crun --version | head -1'))
    c = new_chat('one'); t = bg(lambda: send('one', c, 'RUN<<sleep 301; echo NEVER>>')); wait(lambda: alive(301), 60); time.sleep(2)
    C = sh('sudo podman ps -q | head -1').strip(); open('/tmp/inside.sh', 'w').write(INSIDE); sh('sudo podman cp /tmp/inside.sh %s:/tmp/inside.sh' % C)
    for mode, n in (('term', 777), ('helper', 778)):
        sh('sudo podman exec -d -u 1001:1001 %s sleep %d' % (C, n)); wait(lambda: alive(n), 10)
        out = sh('sudo podman exec -u 1001:1001 -e MODE=%s %s sh /tmp/inside.sh %d 2>&1' % (mode, C, n)); time.sleep(1)
        result('signal from inside (%s)' % mode, not alive(n), repr(out[-500:]))
        if alive(n): sh("sudo pkill -TERM -f '^sleep %d$'" % n); time.sleep(1); result('signal from the host (%s target)' % mode, not alive(n))
    log('kernel', sh("sudo dmesg | grep -i 'apparmor=.DENIED' | grep -E 'signal=(term|kill|stop|cont)' | tail -6 | cut -c1-330"))
    rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '40s', js=False)
    result('podman stop alone', rc == 0 and not alive(301), repr(out[-300:])); sh("sudo pkill -f '^sleep 301$'"); t.join()
def client_gone():
    c = new_chat('one'); p = subprocess.Popen(['crewship', '--server', BASE, 'run', 'one', '--chat', c, '--no-stream', '-q', '-p', 'RUN<<sleep 29; echo STILL-HERE>>'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    st = wait(lambda: alive(29), 60); time.sleep(3); p.kill(); p.wait(); time.sleep(5); kept = alive(29)
    wait(lambda: any('STILL-HERE' in m['content'] for m in turns(c) if m['role'] != 'user'), 60, 2); time.sleep(5)
    replies = [m['content'][:200] for m in turns(c) if m['role'] != 'user']
    result('client gone: agent keeps working, answer once', st is not None and kept and sum('STILL-HERE' in x for x in replies) == 1, 'started=%s alive after disconnect=%s status=%s replies=%r' % (st, kept, last_run(c).get('status'), replies))
def stop_neighbour():
    a, b = new_chat('one'), new_chat('two'); box = {}; beat = 'while :; do date | tee -a /tmp/%s > /dev/null; sleep 1; done'
    ta = bg(lambda: box.update(a=send('one', a, 'RUN<<sleep 301 & ' + beat % 'beat-a' + '>>')))
    tb = bg(lambda: box.update(b=send('two', b, 'RUN<<for i in $(seq 45); do date | tee -a /tmp/beat-b > /dev/null; sleep 1; done; echo NEIGHBOUR>>')))
    w = wait(lambda: alive(301) and beats('beat-b') > 2, 90)
    if w is None: result('stop: both running', False, '301=%s b=%s' % (alive(301), beats('beat-b')))
    log('agent processes before stop', agents()); s = time.time(); rc, out = cli('chat', 'stop', a, '--wait', '--timeout', '60s', js=False); took = time.time() - s; gone = wait(lambda: not alive(301), 20)
    result('stop confirmed', rc == 0, 'after %.1fs %r' % (took, out[-200:])); result('stopped process ended', gone is not None, 'after %ss' % gone)
    a1, b1 = beats('beat-a'), beats('beat-b'); time.sleep(5); a2, b2 = beats('beat-a'), beats('beat-b')
    result('stopped agent writes no more', a1 > 0 and a1 == a2, '%s -> %s in 5s' % (a1, a2)); result('neighbour writes on after the stop', b2 > b1, '%s -> %s in 5s' % (b1, b2)); log('agent processes after stop', agents())
    s = time.time(); rc, out = send('one', a, 'SAY<<AFTER-STOP>>'); result('chat free right after stop', 'AFTER-STOP' in out, '%.1fs %r' % (time.time() - s, out[-200:]))
    ta.join(); tb.join(); result('neighbour unaffected', 'NEIGHBOUR' in box['b'][1], repr(box['b'][1][-200:])); time.sleep(3); log('stop status', last_run(a).get('status'), [m['content'][:200] for m in turns(a) if m['role'] != 'user'], 'agent processes at the end', agents())
    sh("sudo pkill -f '^sleep 301$'")
def short_limit():
    c = new_chat('brief'); s = time.time(); box = []; t = bg(lambda: box.append(send('brief', c, 'RUN<<sleep 302; echo NEVER>>')))
    st = wait(lambda: alive(302), 90); b = time.time(); gone = wait(lambda: not alive(302), 150); t.join()
    result('limit 60s: process ended', st is not None and gone is not None, 'started after %ss, gone after %ss' % (st, gone)); sh("sudo pkill -f '^sleep 302$'")
    result('limit 60s: failed and explained', last_run(c).get('status') == 'FAILED' and any('60' in m['content'] or 'limit' in m['content'].lower() for m in turns(c) if m['role'] != 'user'), 'status=%s %r client=%r' % (last_run(c).get('status'), [m['content'][:300] for m in turns(c) if m['role'] != 'user'], box[0][1][-200:]))
    rc, out = send('brief', c, 'SAY<<AFTER-LIMIT>>'); result('chat free after limit', 'AFTER-LIMIT' in out, repr(out[-200:]))
def big_output():
    b = new_chat('two'); box = {}; tb = bg(lambda: box.update(b=send('two', b, 'RUN<<for i in $(seq 70); do date | tee -a /tmp/beat-c > /dev/null; sleep 1; done; echo NEIGHBOUR>>'))); wait(lambda: beats('beat-c') > 1, 60)
    c = new_chat('one'); s0 = time.time(); rc, out = send('one', c, 'RUN<<p=$$; while [ "$p" -gt 1 ]; do case "$(tr "\\0" " " < /proc/$p/cmdline)" in *opencode*run*) t=$p;; esac; p=$(awk "/^PPid/{print \\$2}" /proc/$p/status); done; echo target $t; ls -l /proc/$t/fd/1; yes "$(printf %099d 0)" | head -c 75000000 | tee /proc/$t/fd/1 > /dev/null; echo WROTE $?>>', t=300); took = time.time() - s0; wait(lambda: last_run(c).get('status') != 'RUNNING', 20); r = last_run(c); m = [x['content'] for x in turns(c) if x['role'] != 'user']
    result('too much output: failed and explained', r.get('status') == 'FAILED' and any('more output than one run may keep' in x for x in m), 'after %.0fs status=%s messages=%r client=%r' % (took, r.get('status'), [(len(x), x[-330:]) for x in m], out[-330:])); record(c)
    b1 = beats('beat-c'); time.sleep(3); b2 = beats('beat-c')
    s0 = time.time(); rc, out = send('one', c, 'SAY<<AFTER-BIG>>'); result('chat free after too much output', 'AFTER-BIG' in out, '%.1fs %r' % (time.time() - s0, out[-240:]))
    tb.join(); result('neighbour unaffected by too much output', 'NEIGHBOUR' in box['b'][1], 'beats %s -> %s, %r' % (b1, b2, box['b'][1][-160:])); log('disk', sh('sudo du -sh /var/lib/crewship/run-output'), 'service', sh('systemctl is-active crewship'))
def busy_host():
    n = os.cpu_count() * 6; burn = [subprocess.Popen(['sh', '-c', 'while :; do :; done']) for _ in range(n)]
    try:
        time.sleep(3); sh('sudo systemctl restart crewship', 120); up = ready(180); log('load', open('/proc/loadavg').read().strip(), 'burners', n, 'ready after', up)
        for i in range(4):
            c = new_chat('one'); s = time.time(); rc, out = send('one', c, 'SAY<<BUSY-%d>>' % i); result('busy host: reply %d' % i, 'BUSY-%d' % i in out, '%.1fs %r' % (time.time() - s, out[-200:])); record(c, 'busy host: protected capture used')
        C = sh(ENGINE + ' ps -q | head -1'); bad, times = [], []
        for i in range(60):
            s = time.time(); out = sh(ENGINE + ' exec -u 1001:1001 ' + C + ' /usr/local/bin/crewship-sidecar --host-capture-probe-v1; echo rc=$?', 30); times.append(round(time.time() - s, 2))
            if not out.endswith('rc=0'): bad.append(out[-160:])
        result('busy host: 60 probes', bool(bad) == LEGACY, 'refused %d of 60, median %ss max %ss, load %s, e.g. %r' % (len(bad), sorted(times)[30], max(times), open('/proc/loadavg').read().split()[0], bad[:2]))
    finally:
        for p in burn: p.kill()
def routine_cancel():
    for name, step, mark in (('agent', {'id': 'w', 'type': 'agent_run', 'agent_slug': 'two', 'prompt': 'RUN<<sleep 303; echo NEVER>>'}, 303), ('script', {'id': 'w', 'type': 'script', 'script': {'path': 'long.sh', 'interpreter': 'bash'}}, 304)):
        if name == 'script':
            open('/tmp/long.sh', 'w').write('sleep 304\necho NEVER\n'); log(cli('crew', 'files', 'save', 'first', 'shared/long.sh', '--file', '/tmp/long.sh', js=False))
        p = '/tmp/r-%s.json' % name; json.dump({'dsl_version': '1.0', 'name': 'r-' + name, 'description': 'cancel check', 'steps': [step]}, open(p, 'w'))
        log(cli('routine', 'save', '--name', 'r-' + name, '--definition', p, '--author-crew', 'first', '--author-agent', 'two', '--description', 'cancel check', '--trigger-manual', js=False))
        rc, out = cli('routine', 'run', 'r-' + name, '--async', js=False); m = re.search(r'(run_[A-Za-z0-9_]+|prun_[A-Za-z0-9_]+|[a-z]*run[_-][A-Za-z0-9]+)', out); log('routine run', rc, out[-300:])
        st = wait(lambda: alive(mark), 90); rid = m and m.group(1)
        rc, out = cli('routine', 'cancel', str(rid), js=False); gone = wait(lambda: not alive(mark), 60)
        result('routine %s step cancel: process ended' % name, st is not None and gone is not None, 'started after %ss, cancel rc=%s %r, gone after %ss' % (st, rc, out[-160:], gone)); sh("sudo pkill -f '^sleep %d$'" % mark); time.sleep(3)
def tools():
    c = new_chat('two')
    rc, out = send('two', c, 'USE<<create_issue {"request_key":"k1","title":"Made by a tool"}>>'); rows = js('issue', 'list')
    result('tool: create issue', 'Made by a tool' in json.dumps(rows), repr(out[-240:]))
    rc, out = send('two', c, 'USE<<memory_write {"tier":"AGENT","content":"The code word is MARIGOLD.","mode":"append","operation_id":"op-1"}>>'); log('memory write', repr(out[-300:]))
    c2 = new_chat('two'); rc, out2 = send('two', c2, 'USE<<memory_read {"tier":"AGENT"}>>'); k = out2.find('MARIGOLD')
    result('tool: memory across chats', k >= 0, 'write rc ok=%s read length=%d around=%r' % ('mutation_id' in out, len(out2), out2[max(0, k - 200):k + 60]))
    c3 = new_chat('two'); rc, out3 = send('two', c3, 'KNOW<<MARI,GOLD>>'); result('memory is in the prompt of a third chat', re.search(r'(?<!UN)KNOWN', out3) is not None, repr(out3[:120]))
    rc, out = send('two', c, 'USE<<list_notification_channels {}>>'); log('channels', repr(out[-300:]))
    rc, out = send('two', c, 'USE<<ask_person {"question":"Blue or red?","options":[{"label":"Blue"},{"label":"Red"}]}>>'); log('ask_person', repr(out[-300:])); log('inbox', json.dumps(js('inbox', 'list'))[:500])

threading.Thread(target=sampler, daemon=True).start()
log('healthz after', ready(), '| service', sh('systemctl show crewship -p User -p MainPID -p ActiveState | tr "\\n" " "'), '| account', sh('id crewship'))
if ready(3) is None: print(sh('sudo journalctl -u crewship --no-pager -o cat | tail -25')[-5000:]); raise SystemExit('service did not start')
setup()
def stop_lost_run():
    """After a restart that left the run held: does the advised stop free the agent?"""
    d = js('run', 'list'); held = [x for x in d if x.get('status') == 'RUNNING'] if isinstance(d, list) else []
    if not held: return result('no run left held after the restart', True)
    for x in held:
        t = time.time(); rc, out = cli('chat', 'stop', x['chat_id'], '--wait', '--timeout', '60s', js=False); result('advised stop of the held run', rc == 0, '%.1fs %r' % (time.time() - t, out[-300:]))
        for m in [x['chat_id'], new_chat('one')]:
            t = time.time(); rc, out = send('one', m, 'SAY<<FREED>>'); result('agent answers after the advised stop', 'FREED' in out, '%.1fs %r' % (time.time() - t, out[-260:]))
        log('held run now', last_run(x['chat_id']).get('status'), [m['content'][:200] for m in turns(x['chat_id']) if m['role'] != 'user'])
def processes(when, mark):
    """Every process of the agents as the host and as the container number it: PID, PPID, group, session."""
    rows = [x for x in sh("ps -eo pid,ppid,pgid,sid,stat,etimes,args --no-headers").splitlines() if re.search(r'opencode|sleep \d+$|crewship|conmon|/bin/sh -c|bash -c', x) and 'ps -eo' not in x]
    for x in rows[:40]: log('host processes', when, x[:230])
    seen = inside('for p in /proc/[0-9]*; do read -r l < $p/stat 2>/dev/null && echo "$l" | cut -d" " -f1-6 | tr "\\n" " " && tr "\\0" " " < $p/cmdline | cut -c1-150; echo; done')
    for x in [y for y in seen.splitlines() if y.strip()][:40]: log('container processes (pid comm state ppid group session)', when, x[:230])
    cli_up = any('opencode' in x and 'conmon' not in x for x in rows); log('ALIVE', when, 'agent CLI:', cli_up, '| its command:', alive(mark)); return cli_up
def own_group():
    """The process group a command gets inside the container, by the command line and by the API."""
    try:
        C = sh(ENGINE + ' ps -q | head -1').strip(); sock = '/var/run/docker.sock' if 'docker' in ENGINE else '/run/podman/podman.sock'
        api = lambda path, body: sh("sudo curl -sS -m 10 --unix-socket %s -H 'Content-Type: application/json' -d '%s' http://d/v1.41/%s | tr -cd '[:print:]'" % (sock, json.dumps(body), path), 20)
        e = json.loads(api('containers/%s/exec' % C, {'Cmd': ['sh', '-c', 'cut -c1-60 /proc/$$/stat'], 'AttachStdout': True, 'AttachStderr': True, 'User': '1001:1001'}))['Id']
        log('own group: command line', repr(sh(ENGINE + ' exec -u 1001:1001 ' + C + " cut '-d ' -f5 /proc/self/stat", 20)), 'API', repr(api('exec/%s/start' % e, {'Detach': False, 'Tty': False})), 'setsid', repr(sh(ENGINE + ' exec -u 1001:1001 ' + C + " setsid --wait cut '-d ' -f5 /proc/self/stat", 20)), sh(ENGINE + ' --version'))
    except Exception as x: log('own group: not measured', repr(x))
def watch(over, mark, limit):
    """Until the run is over: when that was, and whether its work was still alive."""
    s = time.time(); ended = None
    while time.time() - s < limit:
        live = alive(mark)
        if ended is None and not live: ended = round(time.time() - s, 1)
        if over(): return round(time.time() - s, 1), ended, live and alive(mark)
        time.sleep(1)
    return None, ended, alive(mark)
def helpers(when):
    """Every process of the service account; the one beside the server is the helper of a protected run."""
    rows = sh("ps -u crewship -o pid=,ppid=,etimes=,args= | cut -c1-110").splitlines(); main = sh('systemctl show -p MainPID --value crewship')
    rest = [' '.join(x.split()) for x in rows if x.split()[0] != main and 'crewship' in x]
    log('RESULT', os.environ.get('LABEL') or os.environ['RUNTIME_KIND'], 'helper process', when + ':', 'ALIVE' if rest else 'none', rest[:4], 'server', main)
def upgrade():
    before = sh('systemctl show -p MainPID --value crewship'); log('before the upgrade', sh('crewship version | head -1'), 'pid', before); s = time.time()
    swap = 'sudo dnf -y install --allow-downgrade ./pkg/crewship_*_linux_amd64.rpm 2>&1 | tail -6' if KIND.startswith('rpm') else 'sudo apt-get install -y --allow-downgrades --reinstall --no-install-recommends ./pkg/crewship_*_linux_amd64.deb 2>&1 | tail -4'
    out = sh(swap, 400); pid = sh('systemctl show -p MainPID --value crewship')
    if pid == before: sh('sudo systemctl restart crewship', 200)
    log('after the upgrade', sh('crewship version | head -1'), 'pid', sh('systemctl show -p MainPID --value crewship'), 'restarted by the package', pid != before, 'took %.0fs' % (time.time() - s), out[-300:])
def restart_live(orphan=False, act=None, mark=150):
    name = 'agent gone before the start' if act is gone_at_start else 'chat, crash' if act is crash else 'upgrade: live agent' if act else 'command outlives its agent' if orphan else 'live agent'
    c = new_chat('one'); t = bg(lambda: send('one', c, 'RUN<<sleep %d; echo LATE>>' % mark))
    if wait(lambda: alive(mark), 60) is None: result(name + ' after restart', False, 'work never started'); t.join(); return
    time.sleep(3); log('record before restart', *captured(c)); helpers('before the restart'); processes('before', mark); act() if act else sh('sudo systemctl restart crewship', 120); log('ready after', ready(), 'work alive', alive(mark), 'run', last_run(c).get('status')); processes('after', mark); helpers('after the restart'); own_group()
    if not alive(mark): result(name + ' after restart', None, 'the restart itself ended the work')
    if orphan: log('agent killed', sh("sudo pkill -KILL -f '[o]pencode'"), 'work alive', alive(mark), 'agent', agents() or 'none')
    # nobody writes to this agent until the run is over: a message could free it
    at, ended, live = watch(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None), mark, mark + 240)
    result(name + ': not released while it works', not (at is not None and live), 'run over after %ss, work ended after %ss, work alive when released: %s' % (at, ended, live))
    result(name + ': released after the work ended', at is not None, 'status=%s messages=%r' % (last_run(c).get('status'), [m['content'][:260] for m in turns(c) if m['role'] != 'user']))
    helpers('when the watch ended')
    late = lambda: any('LATE' in m['content'] for m in turns(c) if m['role'] != 'user')
    log(name + ': over by itself', at is not None, 'seconds after the work ended', None if at is None or ended is None else round(at - ended, 1)); wait(late, 20, 2)
    result(name + ': the reply arrived', late(), repr([[q.get('content', '')[:200] for q in (m.get('parts') or [])] for m in turns(c) if m['role'] != 'user'])[:500])
    if at is None:
        s = time.time(); rc, out = cli('chat', 'stop', c, '--wait', js=False); off = wait(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None), 120, 1)
        result(name + ': Stop frees the chat', off is not None, 'command %.1fs rc=%s %r, run over after %ss, status=%s, messages=%r' % (time.time() - s - (off or 120), rc, out[-240:], off, last_run(c).get('status'), [m['content'][:200] for m in turns(c) if m['role'] != 'user']))
    t.join()
    rc, out = send('one', c, 'SAY<<AFTER-LIVE>>'); result(name + ': next message works', 'AFTER-LIVE' in out, repr(out[-260:]))
def upgrade_live(): restart_live(False, upgrade, 260)
def kept(c):
    """What a person would miss after the upgrade."""
    agents_ = js('agent', 'list'); issues = json.dumps(js('issue', 'list')); chats = json.dumps(js('chat', 'list', '--agent', 'one'))
    return {'agents': sorted(a for a in ('one', 'two', 'brief') if a in json.dumps(agents_)), 'issue': 'Made before the upgrade' in issues, 'chat listed': c in chats, 'messages': [m['content'][:60] for m in turns(c)]}
def from_release():
    """Use the published release, upgrade it while its agent works, and look for everything again."""
    was = sh('crewship version | head -1'); c = new_chat('one'); rc, out = send('one', c, 'SAY<<KEPT-BEFORE>>'); result('release: first reply', 'KEPT-BEFORE' in out, '%s %r' % (was, out[-200:]))
    must('issue', 'create', '--crew', 'first', '--title', 'Made before the upgrade'); a = kept(c); log('before', a)
    restart_live(False, upgrade, 260)
    now = sh('crewship version | head -1'); b = kept(c); result('release: the new version runs', now != was and ready() is not None, '%s -> %s' % (was, now))
    result('release: everything is still there', a == b and a['issue'] and len(a['messages']) > 1, 'before %r after %r' % (a, b))
    rc, out = send('one', c, 'SAY<<KEPT-AFTER>>'); result('release: the old chat goes on', 'KEPT-AFTER' in out and any('KEPT-BEFORE' in m['content'] for m in turns(c)), repr(out[-200:]))
    rc, out = send('two', new_chat('two'), 'RUN<<echo two-$((40+2))>>'); result('release: another agent works', 'two-42' in out, repr(out[-200:]))
    log('errors after the upgrade', sh("sudo journalctl -u crewship --no-pager -o cat | grep '\"level\":\"ERROR\"' | grep -oE '\"msg\":\"[^\"]*\"' | sort | uniq -c | sort -rn | head -12"))
def records():
    out = sh('sudo cp /var/lib/crewship/state.db /tmp/state-copy.db && sudo chmod 644 /tmp/state-copy.db && python3 .github/first-run/runs.py /tmp/state-copy.db'); rows = [json.loads(x) for x in out.splitlines() if x.startswith('{')]
    return rows, out if 'records' not in out else ''
def hosts(name, host):
    """Allow one more host for the crew and see whether the change comes into effect."""
    rows, err = records(); left = [x for x in rows if x.get('status') == 'running']; log(name + ': run records', len(rows), 'still running', left, err[-300:])
    result(name + ': the record reader works', bool(rows), 'sees %s, e.g. %r' % (sorted({x.get('status') for x in rows}), rows[:1]))
    rc, out = cli('crew', 'network', 'allow', 'first', host, js=False); s = time.time(); net = lambda: js('crew', 'network', 'show', 'first'); state = lambda: net().get('network_apply_state')
    at = wait(lambda: state() in ('active', 'applied_on_next_start'), 60, 1); n = net()
    result(name + ': a new host comes into effect', at is not None, 'after %ss rc=%s state=%s mode=%s allowed=%s' % (at, rc, n.get('network_apply_state'), n.get('network_mode'), n.get('allowed_domains')))
    rows, _ = records(); result(name + ': no run record is left running', not [x for x in rows if x.get('status') == 'running'], repr([x for x in rows if x.get('status') == 'running'])[:600])
    if at is None: log(name + ': processes in the container', inside('for p in /proc/[0-9]*; do read -r l < $p/stat 2>/dev/null && echo "$l" | cut -c1-60; done')[:900]); log(name + ': idle log', sh("sudo journalctl -u crewship --no-pager -o cat | grep -iE 'network policy|occupied|idle' | tail -5 | cut -c1-300"))
def crash():
    log('crash', sh('sudo systemctl kill -s KILL crewship; sleep 1; sudo systemctl reset-failed crewship; sudo systemctl start crewship; systemctl is-active crewship', 200))
def settle(what, act, mark=97):
    c = new_chat('one'); rc, out = send('one', c, 'SAY<<HELLO>>'); result(what + ': first reply', 'HELLO' in out, repr(out[-160:])); hosts(what + ' before', 'before.example.com')
    if what.startswith('issue'):
        o = must('issue', 'create', '--crew', 'first', '--title', 'Cut off', '--description', 'RUN<<sleep %d; echo DONE>>' % mark, '--assignee', 'one'); n = re.search(r'[A-Z][A-Z0-9]*-+\d+', o).group(0); must('issue', 'start', n); t = None
    else: n = None; t = bg(lambda: send('one', c, 'RUN<<sleep %d; echo DONE>>' % mark))
    if wait(lambda: alive(mark), 90) is None: result(what + ': work started', False); return
    time.sleep(3); act() if act else sh('sudo systemctl restart crewship', 200); log('ready', ready(300), 'work alive', alive(mark), 'version', sh('crewship version | head -1'))
    gone = wait(lambda: not alive(mark), mark + 60, 1); busy = lambda: [x.get('id') for x in (js('run', 'list') if isinstance(js('run', 'list'), list) else []) if x.get('status') in ('RUNNING', 'PENDING')]
    free = wait(lambda: not busy(), 240, 2); result(what + ': the agent is free', free is not None, 'work ended after %ss, free %ss later, issue %s' % (gone, free, js('issue', 'get', n).get('status') if n else '-'))
    hosts(what + ' after', 'after.example.com'); rc, out = send('one', new_chat('one'), 'SAY<<AGAIN>>'); result(what + ': the agent works again', 'AGAIN' in out, repr(out[-160:])); hosts(what + ' after the next reply', 'later.example.com')
    if t: t.join()
NOTE = 'may still finish'
def told(name, mark, texts, agent, chat):
    """After the end was asked for: does the command go on, is the person told, and is the agent usable?"""
    at = time.time(); gone = wait(lambda: not alive(mark), 12); seen_ = {k: v for k, v in texts().items()}
    for k, v in seen_.items(): log(name + ': text of', k, repr(v[-900:]))
    where = [k for k, v in seen_.items() if NOTE in v]; log(name + ': command', 'ended after %ss' % gone if gone is not None else 'goes on', '| told in', where or 'nowhere')
    result(name + ': told that the command may finish', bool(where) or gone is not None, 'command goes on=%s told in=%s' % (gone is None, where))
    for c, w in ((chat, 'the same chat'), (new_chat(agent), 'a new chat')):
        if not c: continue
        s = time.time(); rc, out = send(agent, c, 'SAY<<NEXT>>', t=90); result(name + ': %s is usable at once' % w, 'NEXT' in out, '%.1fs command alive=%s %r' % (time.time() - s, alive(mark), out[-300:]))
    end = wait(lambda: not alive(mark), 170, 1); log(name + ': command over', end is not None, '%.0fs after the end was asked for' % (time.time() - at))
def spoken(c): return ' || '.join(m['content'] for m in turns(c) if m['role'] != 'user')
def told_stop():
    c = new_chat('one'); box = []; t = bg(lambda: box.append(send('one', c, 'RUN<<sleep 151; echo NEVER>>')))
    if wait(lambda: alive(151), 90) is None: return result('stop: work started', False)
    time.sleep(3); rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); log('stop: rc', rc); result('stop: confirmed', rc == 0, repr(out[-300:])); t.join()
    told('stop', 151, lambda: {'the stop command': out, 'chat state': cli('chat', 'state', c, js=False)[1], 'chat state json': cli('chat', 'state', c)[1], 'the chat': spoken(c), 'the waiting client': box[0][1]}, 'one', c)
def told_limit():
    c = new_chat('brief'); rc, out = send('brief', c, 'RUN<<sleep 181; echo NEVER>>'); log('limit: client rc', rc, 'run', last_run(c).get('status')); result('limit: the run ended as failed', last_run(c).get('status') == 'FAILED')
    told('limit', 181, lambda: {'the waiting client': out, 'the chat': spoken(c), 'chat state': cli('chat', 'state', c, js=False)[1], 'run list': json.dumps(last_run(c))}, 'brief', c)
def told_routine():
    for name, step, mark in (('routine, agent step', {'id': 'w', 'type': 'agent_run', 'agent_slug': 'two', 'prompt': 'RUN<<sleep 153; echo NEVER>>'}, 153), ('routine, script step', {'id': 'w', 'type': 'script', 'script': {'path': 'long.sh', 'interpreter': 'bash'}}, 154)):
        slug = 'r-agent' if mark == 153 else 'r-script'
        if mark == 154: open('/tmp/long.sh', 'w').write('sleep 154\necho NEVER\n'); log(cli('crew', 'files', 'save', 'first', 'shared/long.sh', '--file', '/tmp/long.sh', js=False))
        p = '/tmp/%s.json' % slug; json.dump({'dsl_version': '1.0', 'name': slug, 'description': 'cancel check', 'steps': [step]}, open(p, 'w'))
        log(cli('routine', 'save', '--name', slug, '--definition', p, '--author-crew', 'first', '--author-agent', 'two', '--description', 'cancel check', '--trigger-manual', js=False))
        rc, out = cli('routine', 'run', slug, '--async', js=False); m = re.search(r'(run_[A-Za-z0-9_]+|prun_[A-Za-z0-9_]+|[a-z]*run[_-][A-Za-z0-9]+)', out); rid = str(m and m.group(1)); log(name + ': run', rid)
        if wait(lambda: alive(mark), 90) is None: result(name + ': work started', False, out[-200:]); continue
        time.sleep(3); rc, out = cli('routine', 'cancel', rid, js=False); result(name + ': cancel accepted', rc == 0, repr(out[-300:])); time.sleep(5)
        told(name, mark, lambda: dict([('the cancel command', out)] + [(k, cli('routine', k, rid, js=False)[1]) for k in ('logs', 'report', 'result', 'executions')] + [('records', cli('routine', 'records', slug)[1])]), 'two', None)
POD = {'docker': 'sudo docker', 'podman-rootless': "sudo -u crewship env -i PATH=/usr/bin:/bin HOME=/var/lib/crewship XDG_RUNTIME_DIR=/run/user/$(id -u crewship) podman"}.get(os.environ['RUNTIME_KIND'], 'sudo podman')
def scene(name, c, mark):
    """What the record, the spool, the engine and the host say about one run right now."""
    rid = str(last_run(c).get('id')); log('== ' + name, 'run', rid, last_run(c).get('status'), 'command alive', alive(mark), 'work', works())
    log('spool', sh("sudo find /var/lib/crewship/run-output/%s -printf '%%P %%s %%TT %%u\\n' | sort | cut -c1-90 | head -30" % rid))
    log('record', sh("sudo cp /var/lib/crewship/state.db /tmp/state.copy; sudo chmod 644 /tmp/state.copy; RUN=%s python3 -I .github/first-run/runs.py /tmp/state.copy | grep '^{\"one' | cut -c1-1500" % rid))
    log('engine', sh("cd /; %s ps -a --no-trunc --format '{{.ID}} {{.Status}}' | cut -c1-90; for i in $(%s ps -q); do %s inspect --format '{{.State.Status}} pid={{.State.Pid}} execs={{.ExecIDs}}' $i; %s top $i | cut -c1-170 | head -24; done" % (POD, POD, POD, POD), 40))
    log('host', sh("ps -eo pid,ppid,pgid,sid,user,stat,etimes,args --no-headers | grep -E 'opencode|sleep [0-9]+$|conmon|internal-run' | grep -v grep | cut -c1-190 | head -16"))
POLL = """import http.client, json, socket, subprocess, sys, time
class C(http.client.HTTPConnection):
    def connect(self): self.sock = socket.socket(socket.AF_UNIX); self.sock.settimeout(5); self.sock.connect(sys.argv[1])
def get(p):
    c = C('d'); c.request('GET', p); return json.loads(c.getresponse().read())
ids = [e for x in get('/containers/json') for e in (get('/containers/%s/json' % x['Id']).get('ExecIDs') or [])]; old = {}; z = time.time(); print('watching', len(ids), flush=True)
while time.time() - z < float(sys.argv[2]):
    for i in ids:
        try: e = get('/exec/%s/json' % i); v = (e.get('Running'), e.get('Pid'), e.get('ExitCode'))
        except Exception as x: v = repr(x)[:80]
        if old.get(i) != v: old[i] = v; print(time.strftime('%T', time.gmtime()) + ('%.1f' % (time.time() % 1))[1:], i[:12], 'running=%s pid=%s exit=%s' % v if isinstance(v, tuple) else v, flush=True)
    time.sleep(.5)
"""
def stop_probe(again=True):
    """Stop while a command works: confirmed at once? If not, does a second stop, time, or the crew's stop help?"""
    mark = 611; c = new_chat('one'); box = []; t = bg(lambda: box.append(send('one', c, 'RUN<<sleep %d; echo NEVER>>' % mark)))
    if wait(lambda: alive(mark), 90) is None: return result('stop probe: work started', False)
    log('process and its session', sh("cd /; i=$(%s ps -q | head -1); %s exec $i sh -c 'echo pid $$ session $(cut -d\" \" -f6 /proc/$$/stat)'; %s info --format '{{.Host.OCIRuntime.Path}} {{.Host.OCIRuntime.Version}}' 2>&1 | head -2; crun --version 2>&1 | head -1; runc --version 2>&1 | head -1" % (POD, POD, POD), 40))
    time.sleep(3); scene('before the stop', c, mark); since = sh("date '+%F %T'"); open('/tmp/poll.py', 'w').write(POLL); sock = {'docker': '/var/run/docker.sock', 'podman-rootless': '/run/user/%s/podman/podman.sock' % sh('id -u crewship')}.get(os.environ['RUNTIME_KIND'], '/run/podman/podman.sock'); polled = []; pt = bg(lambda: polled.append(sh('sudo python3 -I /tmp/poll.py %s 75' % sock, 100))); time.sleep(1.5); z = time.time(); log('STOP at', sh('date -u +%T.%N')); over = lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None)
    b = bg(lambda: (time.sleep(2), scene('2s after the stop', c, mark)))
    rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); ok = rc == 0; result('stop probe: first stop confirmed', ok, 'rc=%s after %.1fs %r' % (rc, time.time() - z, out[-260:])); b.join(); t.join(60); scene('after the first stop', c, mark)
    if not ok:
        if over(): log('over before the second stop', round(time.time() - z))
        time.sleep(max(0, 60 - (time.time() - z))); log('a minute after', last_run(c).get('status'), works()); q = time.time()
        if again: rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); again and result('stop probe: second stop confirmed', rc == 0, 'rc=%s after %.1fs %r' % (rc, time.time() - q, out[-260:]))
        at = wait(over, 300 - (time.time() - z), 2); result('stop probe: over within 5 minutes', at is not None, '%.0fs after the first stop, status=%s' % (time.time() - z, last_run(c).get('status'))); scene('five minutes or over', c, mark); pt.join(); log('what the engine said of every exec\n' + polled[0])
        if at is None:
            rc, out = cli('crew', 'stop', 'first', js=False, t=240); q = time.time(); at = wait(lambda: over() and 'needs_reconciliation' not in works().values(), 200, 1); result('stop probe: closed after the crew was stopped', at is not None, 'crew stop rc=%s, %ss, run=%s' % (rc, at, last_run(c).get('status'))); log('crew start', cli('crew', 'start', 'first', js=False, t=300)[0])
    pt.join(); ok and log('what the engine said of every exec\n' + polled[0])
    for w, h in ((c, 'the same chat'), (new_chat('one'), 'a new chat')):
        q = time.time(); rc, out = send('one', w, 'SAY<<NEXT>>', t=120); result('stop probe: %s answers' % h, 'NEXT' in out, '%.1fs %r' % (time.time() - q, out[-260:]))
    log('chat', repr(spoken(c)[:400]), '| state', repr(cli('chat', 'state', c, js=False)[1][-300:]))
    print('--- server log from the stop on\n' + sh("sudo journalctl -u crewship --since '%s' --no-pager -o cat | grep -vE 'ensure timings|launch timings|keeper|memory watcher' | cut -c1-520 | head -60" % since), flush=True)
def stop_free(rescue, pause=True):
    """After an unconfirmed stop: when does the agent work again, by itself or after its crew was stopped?"""
    c = new_chat('one'); t = bg(lambda: send('one', c, 'RUN<<sleep 611; echo NEVER>>'))
    if wait(lambda: alive(611), 90) is None: return result('free: work started', False)
    time.sleep(3); z = time.time(); rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); log('first stop rc', rc, 'after %.1fs' % (time.time() - z)); t.join(60)
    def answers():
        rc, out = send('one', new_chat('one'), 'SAY<<NEXT>>', t=60); ok = 'NEXT' in out; log('%.0fs after the stop: agent %s, run %s, work %s' % (time.time() - z, 'ANSWERS' if ok else 'refuses', last_run(c).get('status'), works()), '' if ok else repr(out[-200:])); return ok
    if rescue:
        answers(); q = time.time(); rc, out = cli('crew', 'stop', 'first', js=False, t=240); log('crew stop rc', rc, 'took %.0fs' % (time.time() - q), repr(out[-200:]))
        at = wait(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None) and not works(), 120, 1) if pause else 'not waited for'; log('closed after', at, last_run(c).get('status'), works())
        rc, out = cli('crew', 'start', 'first', js=False, t=300); log('crew start rc', rc, repr(out[-160:])); q = time.time(); at = wait(answers, 60, 5)
        result('free: agent works after crew stop, %s' % ('wait, start' if pause else 'start at once'), at is not None, '%s s after the start' % (at if at is None else round(time.time() - q)))
    else:
        at = wait(answers, 330, 4); result('free: agent works again by itself within 5 minutes', at is not None, '%.0fs after the stop' % (time.time() - z))
    scene('end', c, 611); log('agent', repr(cli('agent', 'get', 'one', js=False)[1][-400:]))
    print('--- server log\n' + sh("sudo journalctl -u crewship --since '-9 min' --no-pager -o cat | grep -E 'retained|nonterminal|occup|held|forced|reconcil' | grep -v 'ensure timings' | cut -c1-420 | tail -40"), flush=True)
def held_after(kind):
    """After a time limit or a cancelled routine: does the agent answer at once, and if not, when?"""
    if kind == 'limit':
        who = 'brief'; c = new_chat(who); rc, out = send(who, c, 'RUN<<sleep 611; echo NEVER>>'); log('limit: client rc', rc, repr(out[-260:]), 'run', last_run(c).get('status'))
    else:
        who = 'two'; p = '/tmp/r-held.json'; json.dump({'dsl_version': '1.0', 'name': 'r-held', 'description': 'cancel check', 'steps': [{'id': 'w', 'type': 'agent_run', 'agent_slug': who, 'prompt': 'RUN<<sleep 611; echo NEVER>>'}]}, open(p, 'w'))
        log(cli('routine', 'save', '--name', 'r-held', '--definition', p, '--author-crew', 'first', '--author-agent', who, '--description', 'cancel check', '--trigger-manual', js=False)[0])
        rc, out = cli('routine', 'run', 'r-held', '--async', js=False); m = re.search(r'(run_[A-Za-z0-9_]+|prun_[A-Za-z0-9_]+|[a-z]*run[_-][A-Za-z0-9]+)', out); rid = str(m and m.group(1))
        if wait(lambda: alive(611), 90) is None: return result('held: work started', False, out[-200:])
        time.sleep(3); log('cancel', cli('routine', 'cancel', rid, js=False))
    z = time.time()
    def answers():
        rc, out = send(who, new_chat(who), 'SAY<<NEXT>>', t=60); ok = 'NEXT' in out; log('%.0fs after the %s: agent %s, command alive %s, work %s' % (time.time() - z, kind, 'ANSWERS' if ok else 'refuses', alive(611), works()), '' if ok else repr(out[-200:])); return ok
    at = wait(answers, 330, 4); result('held: agent works again after the %s within 5 minutes' % kind, at is not None, '%.0fs after' % (time.time() - z)); result('held: the command ended', not alive(611))
    if at is None:
        cli('crew', 'stop', 'first', js=False, t=240); q = time.time(); wait(lambda: not works(), 120, 1); time.sleep(5); cli('crew', 'start', 'first', js=False, t=300); result('held: agent works after crew stop, wait, start', wait(answers, 60, 5) is not None, '%.0fs' % (time.time() - q))
    print('--- server log\n' + sh("sudo journalctl -u crewship --since '-9 min' --no-pager -o cat | grep -E 'retained|nonterminal|occup|held|forced|reconcil|deadline' | grep -v 'timings' | cut -c1-420 | tail -30"), flush=True)
def neighbour(kind):
    """Agent A works, then agent B of the same crew leaves a detached process (live: B goes on, done: B finished, plain: no such process). Stop A."""
    tag = 'neighbour %s' % kind; c = new_chat('one'); d = new_chat('two'); ta = bg(lambda: send('one', c, 'RUN<<sleep 611; echo NEVER>>'))
    if wait(lambda: alive(611), 90) is None: return result(tag + ': A works', False)
    left = '' if kind == 'plain' else '(setsid nohup sleep 733 > /dev/null 2>&1 < /dev/null &); sleep 2; '
    box = []; tb = bg(lambda: box.append(send('two', d, 'RUN<<%s>>' % (left + ('echo LEFT' if kind == 'done' else ('sleep 75; echo DONE-B' if kind == 'ends' else 'sleep 622; echo NEVER'))))))
    ok = wait(lambda: (kind == 'plain' or alive(733)) and (alive(75 if kind == 'ends' else 622) if kind != 'done' else last_run(d).get('status') not in ('RUNNING', 'PENDING', None)), 90)
    ps = lambda: sh("ps -eo pid,ppid,pgid,sid,etimes,args --no-headers | grep -E ' sleep (75|611|622|733)$' | grep -v 'sh -c\\|grep'")
    log('B', last_run(d).get('status'), 'processes\n' + ps()); parent = sh("p=$(pgrep -x -f 'sleep 733'); q=$(ps -o ppid= -p ${p:-0} | tr -d ' '); ps -o pid=,args= -p ${q:-0} | cut -c1-120"); log('parent of the left process', repr(parent)); result(tag + ': the scene is as meant', ok is not None and (kind == 'plain' or bool(re.search('docker-init|podman-init|catatonit|tini', parent))) and alive(611) and (kind == 'plain') != alive(733), 'B %s, left process alive %s' % (last_run(d).get('status'), alive(733)))
    time.sleep(3); scene('before the stop', c, 611); z = time.time(); rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False)
    result(tag + ': stop confirmed', rc == 0, 'rc=%s after %.1fs %r' % (rc, time.time() - z, out[-300:])); log('right after', ps(), 'A', last_run(c).get('status'), 'work', works()); time.sleep(3); result(tag + ': A command ended', not alive(611)); kind == 'plain' or result(tag + ': the process B left lives on', alive(733)); kind in ('live', 'plain') and result(tag + ': B works on', alive(622) and last_run(d).get('status') == 'RUNNING', str(last_run(d).get('status')))
    def answers(who='one'):
        rc, out = send(who, new_chat(who), 'SAY<<NEXT>>', t=60); ok = 'NEXT' in out; log('%.0fs after the stop: %s %s, A run %s, B run %s, work %s, left process %s' % (time.time() - z, who, 'ANSWERS' if ok else 'refuses', last_run(c).get('status'), last_run(d).get('status'), works(), alive(733)), '' if ok else repr(out[-330:])); return ok
    at = wait(answers, 180, 8); result(tag + ': A answers by itself within 3 minutes', at is not None, '%.0fs after the stop' % (time.time() - z)); scene('three minutes or answered', c, 611); log('B', last_run(d).get('status'), ps())
    if at is None and kind == 'ends':
        log('B finished', last_run(d).get('status'), 'ending the left process', sh("sudo pkill -x -f 'sleep 733'; echo done")); q = time.time(); at = wait(answers, 120, 5); result(tag + ': A answers once the left process ended', at is not None, '%.0fs after it' % (time.time() - q))
    if at is None:
        rc, out = cli('crew', 'stop', 'first', js=False, t=240); q = time.time(); log('crew stop', rc, repr(out[-300:])); log('closed after', wait(lambda: not works(), 120, 1)); time.sleep(5)
        log('crew start', cli('crew', 'start', 'first', js=False, t=300)[0]); result(tag + ': A answers after crew stop, wait, start', wait(answers, 90, 5) is not None, '%.0fs after the crew was stopped' % (time.time() - q))
    else: cli('chat', 'stop', d, js=False)
    print('--- server log\n' + sh("sudo journalctl -u crewship --since '-7 min' --no-pager -o cat | grep -E 'retained|nonterminal|held|holding|forced|reconcil|detached|stop' | grep -vE 'timings|keeper' | cut -c1-460 | tail -30"), flush=True)
TM = '/crew/shared/tm/tmux'


def bring_tmux():
    """The program keeps its name, as the server is told by it."""
    out = sh("""set -e; command -v tmux > /dev/null || sudo apt-get install -y -qq tmux > /dev/null 2>&1; rm -rf /tmp/tm; mkdir -p /tmp/tm/bin /tmp/tm/lib
cp "$(command -v tmux)" /tmp/tm/bin/tmux; ldd /tmp/tm/bin/tmux | awk '$3 ~ /^\\// {print $3}' | grep -vE '/(libc|libm|libpthread|libdl|libresolv)\\.so' | xargs -I{} cp -L {} /tmp/tm/lib/
printf '#!/bin/sh\\nexec env LD_LIBRARY_PATH=/crew/shared/tm/lib /crew/shared/tm/bin/tmux "$@"\\n' > /tmp/tm/tmux; chmod -R a+rX /tmp/tm; chmod a+x /tmp/tm/tmux /tmp/tm/bin/tmux
C=$(%s ps -q | head -1); tar -C /tmp -c tm | %s exec -i $C tar -C /crew/shared -x --no-same-owner; %s exec $C /crew/shared/tm/tmux -V""" % (POD, POD, POD), 120)
    log('tmux', out); result('tmux works in the crew', 'tmux 3' in out, out[-300:]); return 'tmux 3' in out


def solo(kind, amp='plain'):
    """One agent leaves a process behind, its shell ends, the agent goes on. stop: stop it then. limit: its time limit. normal: the run ends well. next: stop the NEXT message."""
    who = 'brief' if kind == 'limit' else 'one'; tag = 'one agent, %s, %s' % (kind, 'setsid' if amp == 'setsid' else 'plain &')
    left = '(setsid nohup sleep 733 > /dev/null 2>&1 < /dev/null &); sleep 1; echo UP' if amp == 'setsid' else 'nohup sleep 733 > /tmp/dev.log 2>&1 & sleep 1; echo UP'
    if kind == 'unclear': left = '(env -i /usr/bin/setsid /usr/bin/nohup /usr/bin/sleep 733 > /dev/null 2>&1 < /dev/null &); sleep 1; echo UP'
    alive_any = lambda: sh("pgrep -fc '^(/usr/bin/)?sleep 733$'") not in ('0', '')
    c = new_chat(who); box = []; z = time.time(); over = lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None)
    ps = lambda: sh("ps -eo pid,ppid,pgid,sid,etimes,args --no-headers | grep -E '[ /]sleep (611|733)$' | grep -v 'sh -c\\|grep'")
    if kind == 'tmux':
        if not bring_tmux(): return
        left = TM + ' new-session -d -s dev \'sleep 733\'; echo UP'
    if kind in ('normal', 'next', 'tmux'):
        rc, out = send(who, c, 'RUN<<%s @@ echo SECOND>>' % left); log('first message rc', rc, repr(out[-120:]), 'run', last_run(c).get('status'), 'work', works())
    if kind == 'routine':
        who = 'two'; p = '/tmp/r-solo.json'; json.dump({'dsl_version': '1.0', 'name': 'r-solo', 'description': 'cancel check', 'steps': [{'id': 'w', 'type': 'agent_run', 'agent_slug': who, 'prompt': 'RUN<<%s @@ sleep 611; echo NEVER>>' % left}]}, open(p, 'w'))
        log(cli('routine', 'save', '--name', 'r-solo', '--definition', p, '--author-crew', 'first', '--author-agent', who, '--description', 'cancel check', '--trigger-manual', js=False)[0]); rc, out = cli('routine', 'run', 'r-solo', '--async', js=False); m = re.search(r'(run_[A-Za-z0-9_]+|prun_[A-Za-z0-9_]+|[a-z]*run[_-][A-Za-z0-9]+)', out); rid = str(m and m.group(1))
        if wait(lambda: alive(611), 90) is None: log(ps(), out[-200:]); return result(tag + ': the next command works', False)
    elif kind != 'normal':
        t = bg(lambda: box.append(send(who, c, 'RUN<<echo NOW @@ sleep 611; echo NEVER>>' if kind in ('next', 'tmux') else 'RUN<<%s @@ sleep 611; echo NEVER>>' % left)))
        if wait(lambda: alive(611), 90) is None: log(ps(), box); return result(tag + ': the next command works', False)
    parent = sh("p=$(pgrep -f '^(/usr/bin/)?sleep 733$' | head -1); q=$(ps -o ppid= -p ${p:-0} | tr -d ' '); ps -o pid=,args= -p ${q:-0} | cut -c1-120"); log('parent of the left process', repr(parent), 'processes\n' + ps())
    result(tag + ': the scene is as meant', alive_any() and bool(re.search('docker-init|podman-init|catatonit|tini' + ('|tmux' if kind == 'tmux' else ''), parent)))
    if kind in ('stop', 'next', 'tmux', 'unclear'):
        time.sleep(2); z = time.time(); rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); result(tag + ': stop confirmed', rc == 0, 'rc=%s after %.1fs %r' % (rc, time.time() - z, out[-300:]))
    elif kind == 'limit':
        t.join(150); z = time.time(); log('limit: the waiting client', repr(str(box)[-300:]))
    elif kind == 'routine': time.sleep(2); z = time.time(); log('cancel', cli('routine', 'cancel', rid, js=False))
    else: z = time.time()
    log('right after: run', last_run(c).get('status'), 'work', works(), 'left process', alive(733), '\n' + ps())
    if kind != 'normal':
        gone = wait(lambda: not alive(611), 20); result(tag + ': its own command ended', gone is not None)
        if kind in ('next', 'tmux'): time.sleep(3); result(tag + ': the process of the earlier message lives on', alive(733))
        elif kind != 'unclear': result(tag + ': the process this run left was ended too', wait(lambda: not alive(733), 20) is not None)
    def answers():
        rc, out = send(who, new_chat(who), 'SAY<<NEXT>>', t=60); ok = 'NEXT' in out; log('%.0fs after the stop: %s %s, run %s, work %s, left process %s' % (time.time() - z, who, 'ANSWERS' if ok else 'refuses', last_run(c).get('status'), works(), alive(733)), '' if ok else repr(out[-330:])); return ok
    if kind == 'unclear':
        result(tag + ': the stop was NOT confirmed, as meant', rc != 0, 'rc=%s' % rc); early = answers(); log('before the process ended the agent', 'answered' if early else 'refused'); log('server so far', sh("sudo journalctl -u crewship --since '-2 min' --no-pager -o cat | grep -E 'retained|held|holding|unclear|stop' | grep -vE 'timings|keeper' | cut -c1-400 | tail -8"))
        sh("sudo pkill -f '^(/usr/bin/)?sleep 733$'"); z = time.time(); at = wait(answers, 90, 2); result(tag + ': the agent is free within 35s of the process ending', at is not None and time.time() - z <= 35, '%.0fs after the process ended, run %s' % (time.time() - z, last_run(c).get('status')))
    else: at = wait(answers, 180, 8)
    result(tag + ': the agent answers by itself within 3 minutes', at is not None, '%.0fs' % (time.time() - z)); log('the chat says', repr(spoken(c)[-400:]))
    if at is None:
        rc, out = cli('crew', 'stop', 'first', js=False, t=240); q = time.time(); log('crew stop', rc); log('closed after', wait(lambda: not works(), 120, 1)); time.sleep(5)
        log('crew start', cli('crew', 'start', 'first', js=False, t=300)[0]); result(tag + ': the agent answers after crew stop, wait, start', wait(answers, 90, 5) is not None, '%.0fs after the crew was stopped' % (time.time() - q))
    print('--- server log\n' + sh("sudo journalctl -u crewship --since '-7 min' --no-pager -o cat | grep -E 'retained|nonterminal|held|holding|forced|reconcil|detached|stop' | grep -vE 'timings|keeper' | cut -c1-460 | tail -20"), flush=True)
def first_message(n, slow=0):
    """The first message of a new crew waits for the environment and is started by the server. Stop it: after it began to work, or while the environment is still being built (slow)."""
    slug = 'new%d' % n; who = slug + 'a'; tag = 'new crew %d, %s' % (n, 'stop %ss into the build' % slow if slow else 'stop at work'); mark = 640 + n
    must('crew', 'create', '--name', slug, '--slug', slug, '--allow-private-endpoints')
    if slow:
        json.dump({'image': 'mcr.microsoft.com/devcontainers/javascript-node:26-trixie', 'postCreateCommand': 'sleep 60; echo %d' % n}, open('/tmp/slow.json', 'w')); log('slow environment', cli('crew', 'config', slug, '--devcontainer', '/tmp/slow.json', js=False))
    must('agent', 'create', '--crew', slug, '--name', who, '--slug', who, '--cli-adapter', 'OPENCODE', '--llm-model', 'ollama/scripted', '--tool-profile', 'FULL', '--memory')
    c = new_chat(who); box = []; z = time.time(); events = lambda: cli('journal', '--crew', slug, js=False)[1]
    stop = lambda chat: cli('chat', 'stop', chat, '--wait', '--timeout', '60s', js=False)
    t = bg(lambda: box.append(send(who, c, 'RUN<<sleep %d; echo NEVER>>' % mark)))
    if slow:
        time.sleep(slow); j = events(); result(tag + ': the build was still running', 'provisioning.queued' in j and 'provisioning.complete' not in j, last_run(c).get('status')); rc, out = stop(c); log(tag, 'the stop rc', rc, repr(out[-300:]))
        end = wait(lambda: 'provisioning.complete' in events(), 400, 1); log('the build ended', end); time.sleep(20)
        result(tag + ': the stopped message does not work after the build', end is not None and not alive(mark), 'run %s' % last_run(c).get('status'))
        if alive(mark): rc, out = stop(c); result(tag + ': a later stop ends it', rc == 0 and wait(lambda: not alive(mark), 20) is not None, 'rc=%s %r' % (rc, out[-200:]))
    else:
        if wait(lambda: alive(mark), 400) is None: log(box, events()[-1500:]); return result(tag + ': the agent works', False)
        time.sleep(3); z = time.time(); log('works after', 'run', last_run(c).get('status')); rc, out = stop(c); result(tag + ': stop confirmed', rc == 0, 'rc=%s after %.1fs %r' % (rc, time.time() - z, out[-300:]))
        for w, more in ((1, 1), (5, 4), (30, 25)): time.sleep(more); log('%ss after the stop' % w, 'run', last_run(c).get('status'), 'its command', alive(mark))
        result(tag + ': its command ended', not alive(mark)); result(tag + ': the run is cancelled', last_run(c).get('status') == 'CANCELLED', last_run(c).get('status'))
        if alive(mark): rc, out = stop(c); log(tag, 'the second stop rc', rc, repr(out[-200:]), 'its command', alive(mark))
    if alive(mark): sh("sudo pkill -f '^sleep %d$'" % mark)
    t.join(60); result(tag + ': the waiting client ended by itself', not t.is_alive()); log('the waiting client', repr(str(box)[-260:]), 'the chat says', repr(spoken(c)[-300:]))
    for which, chat in (('same', c), ('new', new_chat(who))): rc, out = send(who, chat, 'SAY<<NEXT>>', t=90); result(tag + ': the %s chat answers' % which, 'NEXT' in out, repr(out[-160:]))
    if slow: return
    c = new_chat(who); t = bg(send, who, c, 'RUN<<sleep %d; echo NEVER>>' % (mark + 20))
    if wait(lambda: alive(mark + 20), 90) is None: return result(tag + ': the second message works', False)
    time.sleep(2); rc, out = stop(c); result(tag + ': the second message, stop confirmed and its command ended', rc == 0 and wait(lambda: not alive(mark + 20), 20) is not None, 'rc=%s %r' % (rc, out[-200:])); t.join(60)
def waiting_crew(slug, secs):
    must('crew', 'create', '--name', slug, '--slug', slug, '--allow-private-endpoints')
    json.dump({'image': 'mcr.microsoft.com/devcontainers/javascript-node:26-trixie', 'postCreateCommand': 'sleep %d; echo %s' % (secs, slug)}, open('/tmp/%s.json' % slug, 'w')); cli('crew', 'config', slug, '--devcontainer', '/tmp/%s.json' % slug, js=False)
    must('agent', 'create', '--crew', slug, '--name', slug + 'a', '--slug', slug + 'a', '--cli-adapter', 'OPENCODE', '--llm-model', 'ollama/scripted', '--tool-profile', 'FULL', '--memory'); return slug + 'a'
def built(slug): return 'provisioning.complete' in cli('journal', '--crew', slug, js=False)[1]
def two_waiting(n=1):
    """Two messages of one person wait in one chat for the environment; one stop ends both."""
    who = waiting_crew('pair%d' % n, 50); tag = 'two waiting messages %d' % n; c = new_chat(who); box = []
    ts = [bg(lambda m=m: box.append(send(who, c, 'RUN<<sleep %d; echo NEVER>>' % m))) for m in (681,)]; time.sleep(5); ts.append(bg(lambda: box.append(send(who, c, 'RUN<<sleep 682; echo NEVER>>')))); time.sleep(5)
    log('messages in the chat', len([m for m in turns(c) if m['role'] == 'user']), 'clients ended so far', repr(box)[-300:]); result(tag + ': the build was still running', not built('pair%d' % n))
    rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); result(tag + ': stop confirmed', rc == 0, 'rc=%s %r' % (rc, out[-200:])); end = wait(lambda: built('pair%d' % n), 400, 1); ran = wait(lambda: alive(681) or alive(682), 45)
    result(tag + ': neither runs after the build', end is not None and ran is None, '681 %s 682 %s' % (alive(681), alive(682))); sh("sudo pkill -f '^sleep 68[12]$'")
    for t in ts: t.join(60)
    result(tag + ': both waiting clients ended by themselves', not any(t.is_alive() for t in ts), repr(box)[-300:]); log('the chat says', repr(spoken(c)[-400:])); rc, out = send(who, c, 'SAY<<NEXT>>', t=90); result(tag + ': the chat answers afterwards', 'NEXT' in out, repr(out[-120:]))
def two_in_order(n):
    """Two messages of one person wait in one chat for the environment, nobody stops them: both run, one after the other, in the order sent."""
    slug = 'order%d' % n; who = waiting_crew(slug, 50); tag = 'two waiting messages, no stop %d' % n; c = new_chat(who); box = {}; seen = {12: [], 13: []}
    def ask(m, w): box[w] = send(who, c, 'RUN<<sleep %d; echo %s>>' % (m, w)); log(tag, w, 'client ended at %.1f' % time.time(), repr(box[w])[-200:])
    ts = [bg(lambda: ask(12, 'FIRST'))]; time.sleep(5); ts.append(bg(lambda: ask(13, 'SECOND'))); time.sleep(5); result(tag + ': both wait, the build was still running', not built(slug) and not box, '%d messages' % len([m for m in turns(c) if m['role'] == 'user']))
    end = time.time() + 400
    while time.time() < end and not (seen[13] and not alive(13)):
        for m in seen:
            if alive(m): seen[m].append(time.time())
        time.sleep(.2)
    a, b = seen[12], seen[13]; log(tag, 'first ran', a[:1], a[-1:], 'second ran', b[:1], b[-1:]); result(tag + ': both ran', bool(a and b)); result(tag + ': in the order sent, not at once', bool(a and b) and a[-1] < b[0], '%.1fs between' % (b[0] - a[-1]) if a and b else '')
    for t in ts: t.join(60)
    late = wait(lambda: 'DONE:SECOND' in ' '.join(m.get('content', '') for m in turns(c) if m['role'] != 'user'), 60, 1); log('the second answer was saved after', late); result(tag + ': each client got the answer to its own message', 'DONE:FIRST' in str(box.get('FIRST')) and 'DONE:SECOND' in str(box.get('SECOND')))
    say = [(m['role'], m.get('content', '')[:70]) for m in turns(c)]; log('the chat', repr(say)); text = ' '.join(x for r, x in say if r != 'user'); result(tag + ': both answers are in the chat once, in order', text.count('DONE:FIRST') == 1 and text.count('DONE:SECOND') == 1 and text.index('DONE:FIRST') < text.index('DONE:SECOND')); result(tag + ': both clients ended by themselves', not any(t.is_alive() for t in ts))
def quick_stop():
    """Only measured: a stop right after the message was saved, while it is being handed over to the build."""
    lost = 0
    for n, d in enumerate((0, .1, .2, .3, .4)):
        slug = 'quick%d' % n; who = waiting_crew(slug, 8); c = new_chat(who); m = 690 + n; box = []; t = bg(lambda: box.append(send(who, c, 'RUN<<sleep %d; echo NEVER>>' % m)))
        wait(lambda: any(x['role'] == 'user' for x in turns(c)), 20, .01); time.sleep(d); at = time.time(); rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); took = time.time() - at
        saved = [x for x in turns(c) if x['role'] == 'user']; log('quick stop', n, 'extra wait %.1fs' % d, 'stop sent at %.2f, took %.2fs, rc %s' % (at, took, rc), repr(out[-170:]), 'message', {k: v for k, v in (saved[0] if saved else {}).items() if 'time' in k or 'created' in k})
        end = wait(lambda: built(slug), 200, 1); ran = wait(lambda: alive(m), 25); lost += ran is not None
        again = None
        if ran is not None: again = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False)[0]
        result('quick stop %d' % n, None, 'first rc=%s, the message %s, second stop rc=%s, its command now %s' % (rc, 'RAN ANYWAY' if ran is not None else 'did not run', again, alive(m))); sh("sudo pkill -f '^sleep %d$'" % m); t.join(30)
    result('quick stops lost', None, '%d of 5' % lost)
def full_crew(n):
    """A new crew with one place; both messages wait for its environment. One is refused, the other's agent is stopped at once. The refused message must not start by itself."""
    slug = 'full%d' % n; tag = 'full new crew %d' % n; must('crew', 'create', '--name', slug, '--slug', slug, '--allow-private-endpoints', '--memory-mb', '3072')
    json.dump({'image': 'mcr.microsoft.com/devcontainers/javascript-node:26-trixie', 'postCreateCommand': 'sleep 20; echo full%d' % n}, open('/tmp/full.json', 'w')); cli('crew', 'config', slug, '--devcontainer', '/tmp/full.json', js=False)
    who = [slug + 'a', slug + 'b']; marks = [660 + 2 * n, 661 + 2 * n]; box = {}
    for a in who: must('agent', 'create', '--crew', slug, '--name', a, '--slug', a, '--cli-adapter', 'OPENCODE', '--llm-model', 'ollama/scripted', '--tool-profile', 'FULL', '--memory')
    chats = [new_chat(a) for a in who]; z = time.time(); refusal = lambda i: i in box and 'as many agents' in box[i][1]
    def ask(i): r = send(who[i], chats[i], 'RUN<<sleep %d; echo NEVER>>' % marks[i]); box[i] = r; log(tag, who[i], 'client ended after %.1fs rc' % (time.time() - z), r[0], repr(r[1][-330:]))
    ts = [bg(ask, i) for i in (0, 1)]; time.sleep(8); j = cli('journal', '--crew', slug, js=False)[1]
    result(tag + ': both messages wait for the environment', 'provisioning.queued' in j and 'provisioning.complete' not in j and not box)
    if wait(lambda: refusal(0) or refusal(1), 400, .1) is None: log(box); return result(tag + ': the other was refused, the crew is full', False)
    q = time.time(); r = 0 if refusal(0) else 1; w = 1 - r; result(tag + ': the other was refused, the crew is full', True)
    for _ in range(8):
        a = cli('agent', 'stop', who[w], js=False); st = last_run(chats[w]).get('status'); log(tag, 'agent stop %.1fs after the refusal rc' % (time.time() - q), a[0], repr(a[1][-120:]), 'its run', st, 'its command', alive(marks[w]))
        if st not in ('RUNNING', 'PENDING', None) and not alive(marks[w]): break
    log(tag, 'the place is free %.1fs after the refusal' % (time.time() - q))
    at = wait(lambda: alive(marks[r]), 80); log('after the refusal: started' if at is not None else 'never started', '%.1fs' % (time.time() - q)); result(tag + ': the refused message does not start by itself within 80s of a free place', at is None, 'its run %s' % last_run(chats[r]).get('status')); log('the chat says', repr(spoken(chats[r])[-300:]))
    for m in marks: sh("sudo pkill -f '^sleep %d$'" % m)
    time.sleep(3); rc, out = send(who[r], chats[r], 'SAY<<NEXT>>', t=90); result(tag + ': sent again, the refused agent answers', 'NEXT' in out, repr(out[-160:]))
def first_messages():
    for n in (1, 2, 3): first_message(n)
    first_message(4, 8); first_message(5, 30)
def shared_tmux(during):
    """Agent B's run starts the terminal server, agent A runs a command in it. The stop of A must not be confirmed while that command works; then A is free by itself."""
    tag = 'tmux of B, started %s A' % ('during' if during else 'before'); inside = TM + " new-window -d -t dev 'sleep 733'; sleep 1; echo IN"
    if not bring_tmux(): return
    start = lambda: log('B', repr(send('two', new_chat('two'), "RUN<<" + TM + " new-session -d -s dev 'sleep 744'; sleep 1; echo UP>>")[1][-120:]))
    c = new_chat('one'); ask = 'RUN<<%s%s @@ sleep 611; echo NEVER>>' % ('sleep 612 & until ' + TM + ' has-session -t dev 2>/dev/null; do sleep 1; done; kill %1; ' if during else '', inside)
    if not during: start()
    t = bg(lambda: send('one', c, ask))
    if during:
        if wait(lambda: alive(612), 90) is None: return result(tag + ': A works', False)
        start()
    if wait(lambda: alive(611) and alive(733), 90) is None: return result(tag + ': the command of A works in the server', False, sh("ps -eo pid,ppid,etimes,args | grep -E 'tmux|sleep' | grep -v grep | cut -c1-150"))
    look = lambda: sh("ps -eo pid,ppid,sid,etimes,args --no-headers | grep -E 'tmux|sleep (611|733|744)$' | grep -vE 'grep|sh -c|bash -c' | cut -c1-130"); log('processes\n' + look()); time.sleep(3)
    judge = result if during else (lambda name, ok, why='': log('FINDING', name, 'yes' if ok else 'no', why))
    z = time.time(); rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); judge(tag + ': the stop is NOT confirmed while the command works', rc != 0, 'rc=%s after %.1fs %r' % (rc, time.time() - z, out[-260:]))
    def answers():
        rc, out = send('one', new_chat('one'), 'SAY<<NEXT>>', t=60); ok = 'NEXT' in out; log('%.0fs after the stop: %s, run %s, work %s, command in the server %s, server %s' % (time.time() - z, 'ANSWERS' if ok else 'refuses', last_run(c).get('status'), works(), alive(733), alive(744)), '' if ok else repr(out[-260:])); return ok
    judge(tag + ': A is held while the command works', not answers() and not wait(answers, 20, 5)); judge(tag + ': the command and the server live', alive(733) and alive(744)); result(tag + ': its own command ended', not alive(611)); log('processes\n' + look())
    sh("sudo pkill -x -f 'sleep 733'"); q = time.time(); at = wait(answers, 90, 2); judge(tag + ': A is free within 35s of the command ending', at is not None and time.time() - q <= 35, '%.0fs after it, run %s' % (time.time() - q, last_run(c).get('status'))); result(tag + ': the server of B lives on', alive(744))
def tmux_hold(own, rescue):
    """A terminal server started while A works, by A itself or by B, then a stop of A. What frees A: nothing by itself, the end of the server, or stopping the crew?"""
    tag = 'tmux started by %s, %s' % ('A itself' if own else 'B', 'crew stop' if rescue else 'server ends'); server = lambda: sh("pgrep -fc '^/crew/shared/tm/bin/tmux'") not in ('0', '')
    if not bring_tmux(): return
    new = TM + " new-session -d -s dev 'sleep 733'; sleep 1; echo UP"; c = new_chat('one')
    t = bg(lambda: send('one', c, 'RUN<<%s @@ sleep 611; echo NEVER>>' % (new if own else 'sleep 612')))
    if not own:
        if wait(lambda: alive(612), 90) is None: return result(tag + ': the scene is as meant', False)
        d = new_chat('two'); log('B', repr(send('two', d, 'RUN<<' + new + '>>')[1][-100:])); sh("sudo pkill -x -f 'sleep 612'")
    ok = wait(lambda: alive(611) and alive(733) and server(), 90) is not None; log('processes\n' + sh("ps -eo pid,ppid,sid,etimes,comm,args --no-headers | grep -E 'tmux|sleep (611|733)$' | grep -vE 'grep|sh -c|bash -c' | cut -c1-130")); result(tag + ': the scene is as meant', ok)
    if not ok: return
    time.sleep(3); z = time.time(); rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False); log('FINDING', tag, 'stop confirmed' if rc == 0 else 'stop NOT confirmed', '%.1fs %r' % (time.time() - z, out[-240:]))
    def answers():
        rc, out = send('one', new_chat('one'), 'SAY<<NEXT>>', t=60); ok = 'NEXT' in out; log('%.0fs after the stop: %s, run %s, work %s, server %s' % (time.time() - z, 'ANSWERS' if ok else 'refuses', last_run(c).get('status'), works(), server()), '' if ok else repr(out[-260:])); return ok
    at = wait(answers, 90, 5); log('FINDING', tag, 'with the server alive the agent', 'answers' if at is not None else 'does NOT answer', '%.0fs after the stop' % (time.time() - z)); result(tag + ': its own command ended', not alive(611))
    log('FINDING', tag, 'while held, B run', 'none' if own else last_run(d).get('status'), 'processes pid ppid age name\n' + sh("%s exec $(%s ps -q | head -1) ps -eo pid,ppid,etimes,comm --no-headers" % (POD, POD)))
    if at is not None: return
    if rescue:
        rc, out = cli('crew', 'stop', 'first', js=False, t=240); q = time.time(); log('crew stop', rc); log('closed after', wait(lambda: not works(), 120, 1)); time.sleep(5); log('crew start', cli('crew', 'start', 'first', js=False, t=300)[0])
    else: sh("sudo pkill -x -f 'sleep 733'"); q = time.time(); time.sleep(1); log('FINDING', tag, 'only the command in the window was ended; the server', 'lives' if server() else 'ended by itself')
    at = wait(answers, 120, 2); result(tag + ': the agent answers after that', at is not None, '%.0fs after, run %s' % (time.time() - q, last_run(c).get('status')))
def issue_crash():
    """A crash during an issue, with a detached process that outlives its command. Nobody stops the crew."""
    name = 'issue, crash, crew left alone'; cmd, bg_ = 97, 233; first_reply(); hosts(name + ' before', 'before.example.com')
    o = must('issue', 'create', '--crew', 'first', '--title', 'Cut off', '--description', 'RUN<<(setsid sleep %d </dev/null >/dev/null 2>&1 &); sleep %d; echo DONE>>' % (bg_, cmd), '--assignee', 'one'); n = re.search(r'[A-Z][A-Z0-9]*-+\d+', o).group(0); must('issue', 'start', n)
    if wait(lambda: alive(cmd) and alive(bg_), 90) is None: result(name + ': both processes started', False, 'command %s detached %s' % (alive(cmd), alive(bg_))); return
    time.sleep(3); crash(); up = time.time(); log(name + ': ready', ready(300), 'command alive', alive(cmd), 'detached alive', alive(bg_)); t = {}; seen_ = []; left = lambda: [x for x in records()[0] if x.get('status') == 'running']
    while time.time() - up < bg_ + 360 and not ('released' in t and 'detached ended' in t):
        now = round(time.time() - up, 1); st = (js('issue', 'get', n).get('status'), tuple(sorted(works().values())), last_state(), alive(cmd), alive(bg_), len(left()))
        if not seen_ or seen_[-1][1:] != st: seen_.append((now,) + st); log(name + ': at %ss issue=%s work=%s run=%s command=%s detached=%s running records=%s' % seen_[-1])
        if not st[3]: t.setdefault('command ended', now)
        if not st[4]: t.setdefault('detached ended', now)
        if st[0] != 'IN_PROGRESS' and not st[1] and st[2] not in ('RUNNING', 'PENDING'): t.setdefault('released', now); t.setdefault('detached alive when released', st[4])
        time.sleep(1)
    result(name + ': held while anything of it works', t.get('detached alive when released') is not True, repr(t)); result(name + ': free by itself afterwards', 'released' in t and not t['detached alive when released'], repr(t))
    log(name + ': comments', json.dumps(js('issue', 'comments', n))[:600]); s = time.time(); rc, out = send('one', new_chat('one'), 'SAY<<AGAIN>>', t=240); result(name + ': the agent works again', 'AGAIN' in out, '%.1fs %r' % (time.time() - s, out[-220:])); hosts(name + ' after', 'after.example.com')
def last_state():
    d = js('run', 'list'); return (d[0].get('status') if isinstance(d, list) and d else None)
def chat_crash():
    """A crash while an agent answers in a chat: does the chat hold, and free itself?"""
    first_reply(); hosts('chat, crash before', 'before.example.com'); restart_live(False, crash); hosts('chat, crash after', 'after.example.com')
def chat_crash_stop():
    """The same, then a second crash where the crew is stopped while the command still works."""
    chat_crash(); name = 'chat, second crash'; mark = 2400; c = new_chat('one'); t = bg(lambda: send('one', c, 'RUN<<sleep %d; echo LATE>>' % mark))
    if wait(lambda: alive(mark), 90) is None: result(name + ': work started', False); t.join(); return
    time.sleep(3); crash(); log(name + ': ready', ready(300), 'work alive', alive(mark), 'run', last_run(c).get('status')); time.sleep(60)
    log(name + ': a minute later, run', last_run(c).get('status'), 'open work', works(), 'work alive', alive(mark)); result(name + ': still held while the command works', last_run(c).get('status') in ('RUNNING', 'PENDING') and alive(mark), 'run=%s' % last_run(c).get('status'))
    s = time.time(); rc, out = cli('crew', 'stop', 'first', js=False, t=240); log(name + ': crew stop rc', rc, '%.1fs' % (time.time() - s), out[-200:])
    closed = lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None) and 'needs_reconciliation' not in works().values()
    at = wait(closed, 420, 1); result(name + ': the work is closed while the crew is stopped', at is not None, 'after %ss run=%s open=%s messages=%r' % (at, last_run(c).get('status'), works(), [m['content'][:240] for m in turns(c) if m['role'] != 'user']))
    rc, out = cli('crew', 'start', 'first', js=False, t=300); log(name + ': crew start rc', rc, out[-120:]); t.join()
    s = time.time(); rc, out = send('one', c, 'SAY<<AGAIN>>', t=240); result(name + ': the same chat answers', 'AGAIN' in out, '%.1fs %r' % (time.time() - s, out[-200:])); hosts(name + ' after', 'later.example.com')
def works():
    """Every open work item as {id: state}, whatever the list is wrapped in."""
    d = js('work', 'list', '--open'); rows = d if isinstance(d, list) else next((v for v in d.values() if isinstance(v, list)), [])
    return {x['id']: x.get('state') for x in rows if isinstance(x, dict) and x.get('id')}
def work_state(w):
    d = js('work', 'get', w); return d.get('state') or next((v.get('state') for v in d.values() if isinstance(v, dict) and v.get('state')), None)
def stop_start(name, wait_first):
    """Work left open by a crash: does stopping and starting the crew release its agent?"""
    c = new_chat('one'); rc, out = send('one', c, 'SAY<<HELLO>>'); result(name + ': first reply', 'HELLO' in out, repr(out[-160:])); hosts(name + ' before', 'before.example.com'); mark = 2400
    o = must('issue', 'create', '--crew', 'first', '--title', 'Cut off', '--description', 'RUN<<sleep %d; echo DONE>>' % mark, '--assignee', 'one'); n = re.search(r'[A-Z][A-Z0-9]*-+\d+', o).group(0); must('issue', 'start', n)
    if wait(lambda: alive(mark), 90) is None: result(name + ': work started', False); return
    time.sleep(3); mine = list(works()); log(name + ': open work before the crash', works()); crash(); log('ready', ready(300), 'work alive', alive(mark))
    parked = wait(lambda: 'needs_reconciliation' in works().values(), 900, 3); result(name + ': the work waits for a decision', parked is not None, 'after %ss open=%s alive=%s' % (parked, works(), alive(mark)))
    if parked is None: log('work get', [js('work', 'get', w) for w in mine]); return
    w = next(k for k, v in works().items() if v == 'needs_reconciliation'); rc, out = send('one', new_chat('one'), 'SAY<<HELD>>', t=20); log(name + ': the agent before the stop', rc, repr(out[-200:]))
    s = time.time(); rc, out = cli('crew', 'stop', 'first', js=False, t=240); log(name + ': crew stop rc', rc, '%.1fs' % (time.time() - s), out[-300:], 'work alive', alive(mark), 'state', work_state(w))
    if wait_first:
        at = wait(lambda: work_state(w) not in ('needs_reconciliation', None), 420, 1); result(name + ': the work is settled while the crew is stopped', at is not None, 'after %ss state=%s' % (at, work_state(w)))
    s = time.time(); rc, out = cli('crew', 'start', 'first', js=False, t=300); log(name + ': crew start rc', rc, '%.1fs' % (time.time() - s), out[-300:], 'state', work_state(w))
    if not wait_first:
        at = wait(lambda: work_state(w) not in ('needs_reconciliation', None), 90, 1); result(name + ': settled without waiting', None, 'after %ss state=%s' % (at, work_state(w)))
        if at is None:
            s = time.time(); rc, out = cli('crew', 'stop', 'first', js=False, t=240); at = wait(lambda: work_state(w) not in ('needs_reconciliation', None), 420, 1)
            result(name + ': a second stop with the wait settles it', at is not None, 'stop rc=%s, settled %ss after it, state=%s' % (rc, at, work_state(w))); rc, out = cli('crew', 'start', 'first', js=False, t=300); log('second start', rc, out[-120:])
    at = wait(lambda: work_state(w) not in ('needs_reconciliation', None), 420, 1); result(name + ': the work is settled', at is not None, '%ss after the start, state=%s issue=%s' % (at, work_state(w), js('issue', 'get', n).get('status')))
    s = time.time(); rc, out = send('one', new_chat('one'), 'SAY<<AGAIN>>', t=240); result(name + ': the agent works again', 'AGAIN' in out, '%.1fs %r' % (time.time() - s, out[-200:]))
    hosts(name + ' after', 'after.example.com')
def gone_at_start():
    """End the agent between the stop and the start of the server; its command goes on."""
    log('stopped', sh('sudo systemctl stop crewship; systemctl is-active crewship', 120)); log('agent killed', sh("sudo pkill -KILL -f '[o]pencode.exe'"), 'left', agents() or 'none', 'command', alive(150)); log('started', sh('sudo systemctl start crewship', 120))
def other_helper():
    """Let the group write to the folder of the helper: the server then keeps no record of a run."""
    log('helper folder', ready(), sh('sudo chmod g+w /var/lib/crewship/output/.runtime; sudo stat -c "%A %U %n" /var/lib/crewship/output /var/lib/crewship/output/.runtime /var/lib/crewship/output/.runtime/crewship-sidecar'))
def restart_orphan(): restart_live(True)
def restart_issue():
    out = must('issue', 'create', '--crew', 'first', '--title', 'Restart in the middle', '--description', 'RUN<<pwd | tee -a /tmp/count-i; sleep 97; echo ISSUE-DONE>>', '--assignee', 'one'); n = re.search(r'[A-Z][A-Z0-9]*-+\d+', out).group(0); must('issue', 'start', n)
    status = lambda: js('issue', 'get', n).get('status'); runs = lambda: cli('issue', 'runs', n, js=False)[1][-700:]
    if wait(lambda: alive(97), 90) is None: result('issue: work started', False, '%s %s' % (status(), runs())); return
    time.sleep(3); processes('before', 97); sh('sudo systemctl restart crewship', 120); log('ready after', ready(), 'work alive', alive(97), 'issue', status()); was = alive(97); processes('after', 97); own_group()
    running = lambda: [x for x in (js('run', 'list') if isinstance(js('run', 'list'), list) else []) if x.get('status') in ('RUNNING', 'PENDING')]
    at, ended, live = watch(lambda: not running(), 97, 780)
    result('issue: not released while it works', not (at is not None and live), 'work survived the restart: %s, runs over after %ss, work ended after %ss' % (was, at, ended)); time.sleep(5)
    result('issue: run over after restart', at is not None, 'issue=%s runs=%r comments=%r' % (status(), runs(), cli('issue', 'comments', n, js=False)[1][-500:]))
    rc, out = send('one', new_chat('one'), 'SAY<<AFTER-ISSUE>>'); result('issue: agent free', 'AFTER-ISSUE' in out, repr(out[-260:]))
    for line in sh("sudo journalctl -u crewship --no-pager -o cat | grep -F 'close interrupted assignments' | tail -6").splitlines(): log('issue: server log', line[:700])
    for x in (js('issue', 'runs', n) if isinstance(js('issue', 'runs', n), list) else [js('issue', 'runs', n)]): log('issue: run record', json.dumps(x)[:1500])
    log('issue: record', json.dumps(js('issue', 'get', n))[:900])
    for line in sh("sudo journalctl -u crewship --no-pager -o cat | grep -E 'assignment|dispatch|outcome|lead|review|interrupted|attempt' | grep -v ensure | tail -25").splitlines(): log('issue: restart log', line[:600])
    log('issue: command started', inside('wc -l < /tmp/count-i'), 'times before anybody restarted it; agent runs over', at, 's after the restart, work ended', ended, 's after it')
    starts = inside('wc -l < /tmp/count-i').strip(); result('issue: command ran once', starts == '1', 'started %s times' % starts)
    rr = js('issue', 'runs', n); rr = rr if isinstance(rr, list) else (rr or {}).get('runs') or (rr or {}).get('items') or []
    result('issue: no lead review', len(rr) == 1, 'runs: %r' % [(x.get('agent_slug') or x.get('agent_name') or x.get('agent_id'), x.get('status'), x.get('exit_code'), x.get('origin'), (x.get('error_message') or x.get('error') or '')[:160]) for x in rr])
    cc = js('issue', 'comments', n); cc = cc if isinstance(cc, list) else (cc or {}).get('comments') or (cc or {}).get('items') or []
    result('issue: failed with one comment', status() == 'FAILED' and len(cc) == 1, 'issue=%s comments=%d' % (status(), len(cc)))
    words = ' '.join(str(x.get('body') or '') for x in cc); warned = 'A command it had started may still be running.' in words
    result('issue: the comment warns when a command goes on', warned if was else None, 'command alive after the restart: %s, warning in the comment: %s, comment: %r' % (was, warned, words[:600]))
    for line in sh("sudo journalctl -u crewship --no-pager -o cat | grep -iE 'exit.?(code|status)|signal|exited' | tail -12").splitlines(): log('issue: exit log', line[:500])
    if at is None:
        for act in ('stop', 'start'): log('issue: crew', act, cli('crew', act, 'first', js=False)[1][-300:])
        freed = wait(lambda: not running(), 90, 2); rc, out = send('one', new_chat('one'), 'SAY<<AFTER-CREW-STOP>>')
        result('issue: crew stop and start free the agent', 'AFTER-CREW-STOP' in out, 'runs over after %ss, issue=%s, %r' % (freed, status(), out[-260:]))
    said = js('issue', 'comments', n); items = said if isinstance(said, list) else said.get('comments') or said.get('items') or []; log('issue: comments', len(items))
    log('issue: what the person reads', repr([x.get('body') for x in (said if isinstance(said, list) else said.get('comments') or said.get('items') or [])])[:900] if isinstance(said, (list, dict)) else repr(said)[:600])
    log('issue: reopened', cli('issue', 'update', n, '--status', 'TODO', js=False)[1][-200:] if status() == 'FAILED' else 'not needed', status())
    rc, out = cli('issue', 'start', n, js=False); again = wait(lambda: sh('sudo true; ' + ENGINE + " exec $(" + ENGINE + " ps -q | head -1) sh -c 'wc -l < /tmp/count-i'") == '2', 60)
    log('issue: who ran the command', repr(inside('cat /tmp/count-i')), 'home', repr(inside('ls -d /home/*/* | head')))
    result('issue: can be started again', rc == 0, 'rc=%s %r, command seen twice after %ss, issue=%s' % (rc, out[-200:], again, status()))
ROWS = """import sqlite3,glob
for p in glob.glob('/var/lib/crewship/**/*.db', recursive=True):
    try: print(*sqlite3.connect('file:%s?mode=ro' % p, uri=True, timeout=3).execute("SELECT COUNT(*),COALESCE(MAX(length(payload)),0) FROM journal_entries WHERE entry_type='exec.output_chunk' AND trace_id LIKE 'msg_%'").fetchone())
    except Exception as e: print('no', p, e)
"""
open('/tmp/rows.py', 'w').write(ROWS)
def rate(name, c, stop):
    """Stored lines every 10 s, to tell a slow run from one that slows down."""
    s0, last = time.time(), 0
    while not stop.is_set():
        out = [x for x in sh('sudo python3 /tmp/rows.py').split('\n') if x and x[0].isdigit()]; n = max([int(x.split()[0]) for x in out] or [0]); at = time.time() - s0
        log('RATE', name, 'at %.0fs rows %d (+%d) writing=%s run=%s spool=%s' % (at, n, n - last, alive(77), last_run(c).get('status'), sh('sudo du -sm /var/lib/crewship/run-output | cut -f1'))); last = n; stop.wait(10)
def big(name, command, over, limit=140):
    c = new_chat('one'); find = 'p=$$; while [ "$p" -gt 1 ]; do case "$(tr "\\0" " " < /proc/$p/cmdline)" in *opencode*run*) t=$p;; esac; p=$(awk "/^PPid/{print \\$2}" /proc/$p/status); done; '
    s0 = time.time(); t = bg(lambda: send('one', c, 'RUN<<' + find + command + ' | tee /proc/$t/fd/1 > /dev/null; echo WROTE>>', t=limit + 10)); log(name, 'started')
    stop = threading.Event(); k = bg(rate, name, c, stop) if limit > 200 else None
    time.sleep(5); other = []; o = bg(lambda: (lambda s1: other.append((send('two', new_chat('two'), 'SAY<<BESIDE>>', t=120)[1][-200:], round(time.time() - s1, 1))))(time.time()))
    at = wait(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None), limit, 2); stop.set(); r = last_run(c); m = [x['content'] for x in turns(c) if x['role'] != 'user']
    log(name, 'agent processes', agents() or 'none', 'stored', sh('sudo du -sh /var/lib/crewship/run-output'))
    good = any('more output than one run may keep' in x for x in m) and r.get('status') == 'FAILED' if over else r.get('status') == 'COMPLETED'
    result(name + ': ended as it should', bool(at is not None and good), 'over after %ss status=%s messages=%r' % (at, r.get('status'), [(len(x), x[-260:]) for x in m]))
    result(name + ': one message', len(m) == 1, '%d messages, lengths %s, tells its end: %s' % (len(m), [len(x) for x in m], over or any('WROTE' in x for x in m))); o.join(); result(name + ': neighbour answers', bool(other) and 'BESIDE' in other[0][0], repr(other))
    if at is None:
        rc, out = cli('chat', 'stop', c, js=False, t=60); freed = wait(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None), 40, 2)
        result(name + ': stop frees the chat', freed is not None, 'rc=%s %r after %ss status=%s' % (rc, out[-240:], freed, last_run(c).get('status')))
    t.join(); rc, out = send('one', c, 'SAY<<AFTER-BIG>>', t=90); result(name + ': next message works', 'AFTER-BIG' in out, repr(out[-240:]))
def big_long(): big('over the cap, long lines', "head -c 75000000 /dev/zero | tr '\\0' x | fold -w 1000000", True)
def big_short(): big('under the cap, short lines', "yes \"$(printf %099d 0)\" | head -c 20000000", False, 540)
def big_restart():
    c = new_chat('one'); find = 'p=$$; while [ "$p" -gt 1 ]; do case "$(tr "\\0" " " < /proc/$p/cmdline)" in *opencode*run*) t=$p;; esac; p=$(awk "/^PPid/{print \\$2}" /proc/$p/status); done; '
    t = bg(lambda: send('one', c, 'RUN<<' + find + 'yes "$(printf %099d 0)" | head -n 20000 | tee /proc/$t/fd/1 > /dev/null; sleep 45; echo LONG-DONE>>', t=300))
    if wait(lambda: alive(45), 90) is None: result('20000 lines and a restart', False, 'work never reached its second half: %s' % last_run(c).get('status')); t.join(); return
    time.sleep(3); log('stored before the restart', sh('sudo du -sh /var/lib/crewship/run-output')); sh('sudo systemctl restart crewship', 120); log('ready after', ready(), 'work alive', alive(45))
    other = []; o = bg(lambda: other.append((lambda s0: (send('two', new_chat('two'), 'SAY<<OTHER>>', t=120)[1][-200:], round(time.time() - s0, 1)))(time.time())))
    at, ended, live = watch(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None), 45, 300); r = last_run(c); m = [x['content'][-260:] for x in turns(c) if x['role'] != 'user']
    why = [[q.get('content', '')[:300] for q in (x.get('parts') or []) if q.get('type') == 'error'] for x in turns(c) if x['role'] != 'user']; result('20000 lines and a restart: the person reads why', any('LONG-DONE' in x for x in m) or any(why), repr(why))
    result('20000 lines and a restart: run over', at is not None, 'work ended after %ss, run over after %ss, status=%s messages=%r' % (ended, at, r.get('status'), m))
    result('20000 lines and a restart: the reply arrived', any('LONG-DONE' in x for x in m), repr(m)); o.join(); result('20000 lines and a restart: neighbour answers', bool(other) and 'OTHER' in other[0][0], repr(other)); t.join()
    s0 = time.time(); rc, out = send('one', c, 'SAY<<AFTER-LONG>>', t=120); result('20000 lines and a restart: next message works', 'AFTER-LONG' in out, '%.0fs %r' % (time.time() - s0, out[-240:]))
def lines(n, limit=400):
    c = new_chat('one'); find = 'p=$$; while [ "$p" -gt 1 ]; do case "$(tr "\\0" " " < /proc/$p/cmdline)" in *opencode*run*) t=$p;; esac; p=$(awk "/^PPid/{print \\$2}" /proc/$p/status); done; '
    t = bg(lambda: send('one', c, 'RUN<<' + find + 'yes "$(printf %%099d 0)" | head -n %d | tee /proc/$t/fd/1 > /dev/null; sleep 8; echo LINES-DONE>>' % n, t=limit))
    if wait(lambda: alive(8), 120, .2) is None: result('%d lines' % n, False, 'work never reached its second half: %s' % last_run(c).get('status')); t.join(); return
    wait(lambda: not alive(8), 30, .2); s0 = time.time(); said = lambda: [x['content'][-200:] for x in turns(c) if x['role'] != 'user']
    reply = wait(lambda: any('LINES-DONE' in x for x in said()), limit - 60, .3 if n <= 20000 else 3); over = wait(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None), 60, .5)
    rc, out = cli('chat', c); log('the same chat in the CLI', rc, len(out), repr(out[-200:]) if rc else 'readable')
    result('%d lines without a restart' % n, reply is not None and last_run(c).get('status') == 'COMPLETED', 'reply %ss after the work ended, run over %s, status=%s messages=%r' % (reply, over, last_run(c).get('status'), said())); t.join()
def big_stop():
    c = new_chat('one'); find = 'p=$$; while [ "$p" -gt 1 ]; do case "$(tr "\\0" " " < /proc/$p/cmdline)" in *opencode*run*) t=$p;; esac; p=$(awk "/^PPid/{print \\$2}" /proc/$p/status); done; '
    t = bg(lambda: send('one', c, 'RUN<<' + find + 'sleep 301 & while :; do yes "$(printf %099d 0)" | head -c 200000 | tee /proc/$t/fd/1 > /dev/null; sleep .05; done>>', t=200))
    if wait(lambda: alive(301), 90) is None: result('stop during large output', False, 'work never started: %s' % last_run(c).get('status')); t.join(); return
    time.sleep(6); log('stored before the stop', sh('sudo du -sh /var/lib/crewship/run-output'), 'status', last_run(c).get('status')); s0 = time.time()
    rc, out = cli('chat', 'stop', c, '--wait', '--timeout', '60s', js=False, t=90); took = round(time.time() - s0, 1); gone = wait(lambda: not alive(301), 30)
    over = wait(lambda: last_run(c).get('status') not in ('RUNNING', 'PENDING', None), 90, 1); m = [x['content'] for x in turns(c) if x['role'] != 'user']
    result('stop during large output: confirmed', rc == 0, '%ss %r' % (took, out[-240:])); result('stop during large output: its command ended', gone is not None, 'after %ss' % gone); log('agents left', [x for x in agents().split('\n') if 'pgrep' not in x])
    result('stop during large output: run over', over is not None, 'after %ss status=%s messages=%r' % (over, last_run(c).get('status'), [(len(x), x[-200:]) for x in m])); t.join()
    for a, w in (('one', c), ('two', new_chat('two'))):
        s0 = time.time(); rc, out = send(a, w, 'SAY<<AFTER-CUT>>', t=120); result('stop during large output: %s answers' % a, 'AFTER-CUT' in out, '%.1fs %r' % (time.time() - s0, out[-200:]))
    sh("sudo pkill -f '^sleep 301$'")
def lines_few(): lines(100); lines(20000)
def lines_many(): lines(80000)
GROUPS = {'newcrew': (first_messages, first_reply), 'newwork': (lambda: [first_message(n) for n in (1, 2, 3)],), 'oldcrun': (lambda: first_message(1), lambda: first_message(4, 8)), 'newcrunwork': (lambda: [first_message(n) for n in (1, 2, 3)],), 'newcrunslow': (lambda: first_message(4, 8), lambda: first_message(5, 30), two_waiting), 'newfull': (lambda: full_crew(1), lambda: full_crew(2)), 'newquick': (quick_stop,), 'newslow': (lambda: first_message(4, 8), lambda: first_message(5, 30)), 'newpair': (lambda: [two_waiting(n) for n in (1, 2, 3)],), 'neworder': (lambda: [two_in_order(n) for n in (1, 2, 3)],), 'lines20': (first_reply, lines_few), 'lines80': (first_reply, lines_many), 'stop': (first_reply, stop_neighbour, short_limit, routine_cancel), 'restart': (first_reply, tools, restart_in_work, client_gone, busy_host), 'output': (first_reply, big_output), 'biglong': (first_reply, big_long), 'bigrestart': (first_reply, big_restart), 'bigshort': (first_reply, big_short), 'bigstop': (first_reply, big_stop), 'live': (first_reply, restart_live), 'orphan': (first_reply, restart_orphan), 'rc6': (from_release,), 'netissue': (lambda: settle('issue, restart', None),), 'issuecrash': (issue_crash,), 'stopa': (first_reply, stop_probe), 'stopb': (first_reply, stop_probe), 'stopc': (first_reply, stop_probe), 'stopd': (first_reply, lambda: stop_probe(False)), 'stopnew': (first_reply, lambda: [stop_probe(), stop_probe()]), 'stopself': (first_reply, lambda: stop_free(False)), 'stoprescue': (first_reply, lambda: stop_free(True)), 'stopnowait': (first_reply, lambda: stop_free(True, False)), 'heldlimit': (first_reply, lambda: held_after('limit')), 'heldroutine': (first_reply, lambda: held_after('routine')), 'bga': (first_reply, lambda: neighbour('live')), 'bgb': (first_reply, lambda: neighbour('live')), 'bgc': (first_reply, lambda: neighbour('live')), 'bgdone': (first_reply, lambda: neighbour('done')), 'bgends': (first_reply, lambda: neighbour('ends')), 'bgends2': (first_reply, lambda: neighbour('ends')), 'bgplain': (first_reply, lambda: neighbour('plain')), 'netupbg': (first_reply, lambda: neighbour('live')), 'solo1': (first_reply, lambda: solo('stop', 'setsid')), 'solo2': (first_reply, lambda: solo('stop')), 'sololimit': (first_reply, lambda: solo('limit', 'setsid')), 'solonormal': (first_reply, lambda: solo('normal', 'setsid')), 'solonext': (first_reply, lambda: solo('next', 'setsid')), 'soloroutine': (first_reply, lambda: solo('routine', 'setsid')), 'solotmux': (first_reply, lambda: solo('tmux')), 'solounclear': (first_reply, lambda: solo('unclear', 'setsid')), 'tmuxbefore': (first_reply, lambda: shared_tmux(False)), 'tmuxduring': (first_reply, lambda: shared_tmux(True)), 'tmuxown': (first_reply, lambda: tmux_hold(True, False)), 'tmuxownstop': (first_reply, lambda: tmux_hold(True, True)), 'tmuxother': (first_reply, lambda: tmux_hold(False, False)), 'tmuxotherstop': (first_reply, lambda: tmux_hold(False, True)), 'netuptmux': (first_reply, lambda: tmux_hold(True, True)), 'netupsolo': (first_reply, lambda: solo('stop', 'setsid')), 'rootlessshipped': (first_reply,), 'rootlessopen': (first_reply, told_stop, tools, lambda: restart_live(False)), 'toldstop': (first_reply, told_stop), 'toldlimit': (first_reply, told_limit), 'toldroutine': (first_reply, told_routine), 'chatcrash': (chat_crash,), 'chatcrashstop': (chat_crash_stop,), 'crewstopnow': (lambda: stop_start('crew stop, start at once', False),), 'crewstopwait': (lambda: stop_start('crew stop, wait, start', True),), 'netchat': (lambda: settle('chat, restart', None),), 'netcrash': (lambda: settle('issue, crash', crash),), 'netupissue': (lambda: settle('issue, upgrade', upgrade, 260),), 'netupchat': (lambda: settle('chat, upgrade', upgrade, 260),), 'goneboot': (first_reply, lambda: restart_live(False, gone_at_start)), 'liveold': (other_helper, first_reply, restart_live), 'upgrade': (first_reply, upgrade_live), 'issue': (first_reply, restart_issue), 'issue2': (first_reply, restart_issue), 'issue3': (first_reply, restart_issue), 'issue4': (first_reply, restart_issue), 'issue5': (first_reply, restart_issue), 'held': (first_reply, restart_in_work, stop_lost_run)}
for f in GROUPS[os.environ['TRIALS']]: safe(f)
