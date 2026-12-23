#!/usr/bin/env python3
"""Fake model, customer MCP server and egress target for smoke-customer-image.sh.

The Codex CLI, the Crewship server, its egress relay and the crew sidecar are
real; only the far ends are fixtures. The model decides nothing: each prompt in
PROMPTS has a fixed list of tool calls. It asks for one per turn and compares each result with values that exist
only here or inside the crew image.
"""
import argparse
import json
import ssl
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HTTPS_PORT = 18443
HTTP_PORT = 18080
DONE = 'CUSTOMER-SMOKE-DONE'
PROMPTS = {
    'customer': 'List the customer files, check the network and look up order 7.',
    'settings': 'Show the version of jq.',
    'refused': 'Write notes.txt.',
}
# The version customer-image/crew.yaml asks for.
JQ = 'jq-1.8.1'
# What Codex answers to a file change in a read-only run, and what Crewship
# makes of it in the chat and in inspect.
CODEX_REFUSAL = 'patch rejected: writing is blocked by read-only sandbox'
REFUSAL = 'Codex was not allowed to change files because this run is read-only.'


class Fixture:
    def __init__(self, allowed, blocked, marker, egress_proof, mcp_proof):
        self.allowed, self.blocked = allowed, blocked
        self.marker, self.egress_proof, self.mcp_proof = marker, egress_proof, mcp_proof
        self.lock = threading.Lock()
        self.connections = {}
        self.mcp_calls = 0
        self.failures = []

    def state(self):
        with self.lock:
            return {'connections': dict(self.connections), 'mcp_calls': self.mcp_calls,
                    'failures': list(self.failures)}

    def connected(self, address):
        with self.lock:
            self.connections[address] = self.connections.get(address, 0) + 1

    def turns(self, scenario='customer'):
        """One tool call per turn, with the text its result must contain."""
        if scenario == 'settings':
            return [(shell('call-jq', 'jq --version'), [JQ])]
        if scenario == 'refused':
            return [({'type': 'custom_tool_call', 'id': 'item-patch', 'call_id': 'call-patch', 'name': 'apply_patch',
                      'input': '*** Begin Patch\n*** Add File: notes.txt\n+text\n*** End Patch\n',
                      'status': 'completed'}, [CODEX_REFUSAL])]
        # The last command ends with status 0: the refusal is the expected
        # result, and a failed command would hide a real error in inspect.
        probe = (f'curl -sS --max-time 20 https://{self.allowed}:{HTTPS_PORT}/proof; '
                 f"curl -s --max-time 20 -o /dev/null -w ' blocked=%{{http_connect}}' "
                 f'https://{self.blocked}:{HTTPS_PORT}/proof; true')
        return [
            (shell('call-ls', 'ls /opt/customer'), [self.marker]),
            (shell('call-egress', probe), [self.egress_proof, 'blocked=403']),
            ({'type': 'function_call', 'id': 'item-mcp', 'call_id': 'call-mcp', 'name': 'lookup_order',
              'namespace': 'mcp__orders', 'arguments': '{"id":"7"}', 'status': 'completed'}, [self.mcp_proof]),
        ]

    def respond(self, body):
        """Return the next output item for one Responses API request."""
        asked = json.dumps(body.get('input', []))
        scenarios = [name for name, prompt in PROMPTS.items() if prompt in asked]
        if len(scenarios) != 1:
            return self.failed(f'expected one known prompt, found {scenarios}')
        results = {item.get('call_id'): json.dumps(item.get('output')) for item in body.get('input', [])
                   if isinstance(item, dict) and str(item.get('type', '')).endswith('_call_output')}
        for call, wanted in self.turns(scenarios[0]):
            if call['call_id'] not in results:
                return call
            result = results[call['call_id']]
            missing = [text for text in wanted if text not in result]
            if missing:
                return self.failed(f"{call['call_id']}: expected {missing} in {result[:2000]}")
        return message(DONE)

    def failed(self, failure):
        with self.lock:
            self.failures.append(failure)
        return message('CUSTOMER-SMOKE-FAILED ' + failure)

    def mcp(self, body):
        """Answer one JSON-RPC request, or None for a notification."""
        if 'id' not in body:
            return None
        method = body.get('method')
        if method == 'initialize':
            result = {'protocolVersion': body['params']['protocolVersion'], 'capabilities': {'tools': {}},
                      'serverInfo': {'name': 'customer-orders', 'version': '1.0.0'}}
        elif method == 'tools/list':
            # No annotations, as in many customer servers. Codex asks for
            # approval for such a tool unless its sandbox is danger-full-access.
            result = {'tools': [{'name': 'lookup_order', 'description': 'Look up one order',
                                 'inputSchema': {'type': 'object', 'properties': {'id': {'type': 'string'}},
                                                 'required': ['id']}}]}
        elif method == 'tools/call':
            with self.lock:
                self.mcp_calls += 1
            result = {'content': [{'type': 'text', 'text': self.mcp_proof}]}
        elif method == 'ping':
            result = {}
        else:
            return {'jsonrpc': '2.0', 'id': body['id'], 'error': {'code': -32601, 'message': 'Method not found'}}
        return {'jsonrpc': '2.0', 'id': body['id'], 'result': result}


def shell(call_id, command):
    return {'type': 'function_call', 'id': call_id.replace('call', 'item'), 'call_id': call_id, 'name': 'exec_command',
            'arguments': json.dumps({'cmd': command, 'yield_time_ms': 25000, 'max_output_tokens': 1000}),
            'status': 'completed'}


def message(text):
    return {'type': 'message', 'id': 'item-final', 'role': 'assistant', 'status': 'completed',
            'content': [{'type': 'output_text', 'text': text, 'annotations': []}]}


def events(item, model):
    usage = {'input_tokens': 10, 'output_tokens': 10, 'total_tokens': 20}
    return ''.join(f"event: {event['type']}\ndata: {json.dumps(event)}\n\n" for event in (
        {'type': 'response.output_item.done', 'output_index': 0, 'item': item},
        {'type': 'response.completed', 'response': {'id': 'response-fixture', 'status': 'completed', 'model': model,
                                                    'output': [item], 'usage': usage}}))


def handler(fixture):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = 'HTTP/1.1'
        timeout = 60

        def reply(self, status, body='', kind='application/json'):
            raw = body.encode()
            self.send_response(status)
            self.send_header('Content-Type', kind)
            self.send_header('Content-Length', str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self):
            if self.path == '/proof':
                self.reply(200, fixture.egress_proof, 'text/plain')
            elif self.path == '/state':
                self.reply(200, json.dumps(fixture.state()))
            else:
                # An MCP client may open a stream; this server has none.
                self.reply(405 if self.path == '/mcp' else 404)

        def do_DELETE(self):
            self.reply(405)

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers.get('Content-Length', 0))))
            if self.path == '/mcp':
                answer = fixture.mcp(body)
                self.reply(202) if answer is None else self.reply(200, json.dumps(answer))
            elif self.path == '/v1/responses':
                self.reply(200, events(fixture.respond(body), body.get('model')), 'text/event-stream')
            else:
                self.reply(404)

    return Handler


def server(fixture, address, port, context=None):
    class Server(ThreadingHTTPServer):
        daemon_threads = True

        def verify_request(self, request, client_address):
            fixture.connected(address)
            return True

    instance = Server((address, port), handler(fixture))
    if context:
        # The handshake runs in the connection's own thread, on first read.
        instance.socket = context.wrap_socket(instance.socket, server_side=True, do_handshake_on_connect=False)
    return instance


def verify_chat(wanted, messages):
    """The saved chat shows every wanted text in a tool result, and the final answer."""
    parts = [part for entry in messages if entry.get('role') == 'assistant' for part in entry.get('parts') or []]
    results = [part.get('content', '') for part in parts if part.get('type') == 'tool_result']
    errors = [f'chat has no tool result with {text!r}'
              for text in wanted
              if not any(text in result for result in results)]
    if not any(DONE in entry.get('content', '') for entry in messages if entry.get('role') == 'assistant'):
        errors.append('chat has no final answer')
    return errors


def verify_inspect(report, calls):
    """inspect lists exactly these calls, by kind, all ok, and no error."""
    entries = report.get('entries') or []
    spans = [entry.get('payload') or {} for entry in entries if entry.get('entry_type') == 'run.agent_span']
    errors = [f"inspect shows a tool call that is not ok: {json.dumps(span)}" for span in spans
              if span.get('status') != 'ok']
    errors += [f"inspect shows an error: {entry.get('entry_type')}: {entry.get('summary')}" for entry in entries
               if entry.get('severity') == 'error']
    found = {}
    for span in spans:
        found[span.get('kind')] = found.get(span.get('kind'), 0) + 1
    if found != calls:
        errors.append(f'inspect shows calls {found}, expected {calls}')
    return errors


def verify_refused(messages, report):
    """The chat and inspect both show one refused file change and why."""
    parts = [part for entry in messages if entry.get('role') == 'assistant' for part in entry.get('parts') or []]
    errors = []
    if not any(part.get('type') == 'tool_result' and REFUSAL in part.get('content', '') for part in parts):
        errors.append('chat does not say why the file change was refused')
    spans = [entry.get('payload') or {} for entry in report.get('entries') or []
             if entry.get('entry_type') == 'run.agent_span']
    attributes = [span.get('attributes') or {} for span in spans]
    if not (len(spans) == 1 and spans[0].get('status') == 'error' and attributes[0].get('outcome') == 'denied'
            and REFUSAL in attributes[0].get('cause', '')):
        errors.append(f'inspect does not show one refused file change with its cause: {json.dumps(spans)}')
    return errors


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    serve = commands.add_parser('serve')
    for name in ('allowed', 'blocked', 'certificate', 'key'):
        serve.add_argument('--' + name, required=True)
    for name in ('marker', 'egress-proof', 'mcp-proof'):
        serve.add_argument('--' + name, required=True)
    prompt = commands.add_parser('prompt')
    prompt.add_argument('scenario', choices=PROMPTS)
    verify = commands.add_parser('verify')
    verify.add_argument('--chat', required=True, type=argparse.FileType())
    verify.add_argument('--inspect', required=True, type=argparse.FileType())
    outcome = verify.add_mutually_exclusive_group(required=True)
    outcome.add_argument('--refused', action='store_true')
    outcome.add_argument('--result', action='append', help='text a tool result in the chat must contain')
    verify.add_argument('--calls', type=json.loads, default={}, help='calls inspect must list, as {"bash": 2}')
    args = parser.parse_args()
    if args.command == 'prompt':
        print(PROMPTS[args.scenario])
        return 0
    if args.command == 'verify':
        messages, report = json.load(args.chat), json.load(args.inspect)
        errors = (verify_refused(messages, report) if args.refused
                  else verify_chat(args.result, messages) + verify_inspect(report, args.calls))
        for error in errors:
            print(error, file=sys.stderr)
        return 1 if errors else 0
    fixture = Fixture(args.allowed, args.blocked, args.marker, args.egress_proof, args.mcp_proof)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(args.certificate, args.key)
    servers = [server(fixture, args.allowed, HTTP_PORT), server(fixture, args.allowed, HTTPS_PORT, context),
               server(fixture, args.blocked, HTTPS_PORT, context)]
    threads = [threading.Thread(target=instance.serve_forever) for instance in servers]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    return 0


if __name__ == '__main__':
    sys.exit(main())
