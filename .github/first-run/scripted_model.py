#!/usr/bin/env python3
"""Scripted stand-in for a chat-completions model. Deterministic on purpose.
In the last user message:  RUN<<command>>  asks the agent's shell tool to run it,
USE<<tool-suffix {json}>>  calls a tool by name suffix, SAY<<text>> answers.
After the tool result it answers  DONE:<tool result>.
BIG<<n>> writes n parts of 6 MB, one per step.  KNOW<<ab,cd>> says whether the prompt holds "abcd"."""
import json, re, sys, time, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
MODELS = ['scripted'] + sys.argv[3:]
LOG = open(sys.argv[2] if len(sys.argv) > 2 else '/dev/stdout', 'a', buffering=1)
def text(c):
    return c if isinstance(c, str) else ''.join(p.get('text', '') for p in c or [] if isinstance(p, dict))
def plan(req):
    msgs, tools = req.get('messages', []), [t['function'] for t in req.get('tools') or []]
    last = max((i for i, m in enumerate(msgs) if m['role'] == 'user'), default=-1)
    user = text(msgs[last]['content']) if last >= 0 else ''
    user = user.rsplit('[USER]', 1)[-1]
    done = [text(m.get('content')) for m in msgs[last + 1:] if m['role'] == 'tool']
    say, run, use, big, know = (re.findall(k + r'<<(.*?)>>', user, re.S) for k in ('SAY', 'RUN', 'USE', 'BIG', 'KNOW'))
    names = [t['name'] for t in tools]
    # Earlier turns can be quoted in the prompt: only the newest instruction counts.
    newest = max(((user.rfind(k + '<<'), k) for k in ('SAY', 'RUN', 'USE', 'BIG', 'KNOW')), default=(-1, ''))[1]
    if newest != 'RUN': run = []
    if newest != 'USE': use = []
    LOG.write(json.dumps({'t': time.time(), 'user': user[-160:], 'results': len(done), 'tools': names}) + '\n')
    if newest == 'KNOW': return 'KNOWN' if know[-1].replace(',', '') in json.dumps(msgs) else 'UNKNOWN', None
    shell = next((n for n in names if n in ('bash', 'shell')), None)
    if newest == 'BIG' and shell and len(done) < int(big[-1]): return ('y' * 99 + '\n') * 62915, (shell, {'command': 'echo part-%d' % len(done), 'description': 'count'})
    steps = run[-1].split(' @@ ') if run else []  # several commands, one tool call after another
    if shell and len(steps) > 1 and len(done) < len(steps): return None, (shell, {'command': steps[len(done)], 'description': 'step %d' % len(done), 'timeout': 900000})
    if done: return 'DONE:' + done[-1].strip()[-4000:], None
    if tools and run:
        name = next((n for n in names if n in ('bash', 'shell')), None)
        if name: return None, (name, {'command': run[-1], 'description': 'run the requested command', 'timeout': 900000})
        return 'NO-SHELL-TOOL:' + ','.join(names), None
    if tools and use:
        suffix, _, args = use[-1].partition(' ')
        name = next((n for n in names if n.endswith(suffix)), None)
        if name: return None, (name, json.loads(args or '{}'))
        ex = next((t for t in tools if t['name'] == 'execute'), None)
        if ex:  # the agent CLI reaches other servers' tools through its code tool
            found = re.findall(r'[A-Za-z_$][\w$.\[\]"-]*' + re.escape(suffix), ex.get('description', ''))
            LOG.write(json.dumps({'execute': ex.get('description', '')[:6000], 'found': found[:5]}) + '\n')
            path = found[0] if found else 'tools["%s"].%s' % ('crewship-memory' if suffix.startswith('memory') else 'crewship-issues', suffix)
            return None, ('execute', {'code': 'return await ' + path + '(' + (args or '{}') + ')'})
        return 'NO-SUCH-TOOL:' + suffix + ' in ' + ','.join(names), None
    return (say[-1] if say else 'OK'), None
class H(BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    def log_message(self, *a): pass
    def send(self, body, kind='application/json'):
        self.send_response(200); self.send_header('Content-Type', kind); self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_GET(self):
        self.send(json.dumps({'object': 'list', 'data': [{'id': m, 'object': 'model'} for m in MODELS], 'models': [{'name': m, 'model': m} for m in MODELS]}).encode())
    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get('Content-Length', 0))) or b'{}'
        req = json.loads(raw)
        if req.get('model') != 'scripted':  # a real model served on this host
            r = urllib.request.Request('http://127.0.0.1:11434/v1/chat/completions', raw, {'Content-Type': 'application/json'})
            t = time.time()
            with urllib.request.urlopen(r, timeout=1800) as up:
                self.send_response(up.status); self.send_header('Content-Type', up.headers.get('Content-Type', '')); self.send_header('Connection', 'close'); self.end_headers()
                out = b''
                while chunk := up.read1(65536): self.wfile.write(chunk); self.wfile.flush(); out += chunk
            LOG.write(json.dumps({'t': time.time(), 'real': req.get('model'), 'seconds': round(time.time() - t, 1), 'request_bytes': len(raw), 'tools': len(req.get('tools') or []), 'reply': out[-700:].decode(errors='replace')}) + '\n')
            self.close_connection = True; return
        answer, call = plan(req)
        usage = {'prompt_tokens': 10, 'completion_tokens': 5, 'total_tokens': 15}
        base = {'id': 'x%d' % time.time_ns(), 'created': int(time.time()), 'model': 'scripted'}
        tc = [{'index': 0, 'id': 'call_%d' % time.time_ns(), 'type': 'function', 'function': {'name': call[0], 'arguments': json.dumps(call[1])}}] if call else None
        reason = 'tool_calls' if call else 'stop'
        if not req.get('stream'):
            m = {'role': 'assistant', 'content': answer}
            if tc: m['tool_calls'] = tc
            return self.send(json.dumps({**base, 'object': 'chat.completion', 'choices': [{'index': 0, 'message': m, 'finish_reason': reason}], 'usage': usage}).encode())
        d = {'role': 'assistant', 'content': answer or ''}
        if tc: d['tool_calls'] = tc
        ev = [{**base, 'object': 'chat.completion.chunk', 'choices': [{'index': 0, 'delta': d, 'finish_reason': None}]},
              {**base, 'object': 'chat.completion.chunk', 'choices': [{'index': 0, 'delta': {}, 'finish_reason': reason}]},
              {**base, 'object': 'chat.completion.chunk', 'choices': [], 'usage': usage}]
        self.send(b''.join(b'data: ' + json.dumps(e).encode() + b'\n\n' for e in ev) + b'data: [DONE]\n\n', 'text/event-stream')
ThreadingHTTPServer(('0.0.0.0', int(sys.argv[1])), H).serve_forever()
