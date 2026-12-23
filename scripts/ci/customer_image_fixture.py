#!/usr/bin/env python3
"""Fake model, customer MCP server and egress target for smoke-customer-image.sh.

The Codex CLI, the Crewship server, its egress relay and the crew sidecar are
real; only the far ends are fixtures. The model decides nothing: it asks for
one fixed tool call per turn and compares each result with values that exist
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

    def turns(self):
        """One tool call per turn, with the text its result must contain."""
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
        turns = self.turns()
        results = {item.get('call_id'): json.dumps(item.get('output')) for item in body.get('input', [])
                   if isinstance(item, dict) and str(item.get('type', '')).endswith('_call_output')}
        for call, wanted in turns:
            if call['call_id'] not in results:
                return call
            result = results[call['call_id']]
            missing = [text for text in wanted if text not in result]
            if missing:
                failure = f"{call['call_id']}: expected {missing} in {result[:2000]}"
                with self.lock:
                    self.failures.append(failure)
                return message('CUSTOMER-SMOKE-FAILED ' + failure)
        return message(DONE)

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


def verify_chat(fixture, messages):
    """The saved chat shows what each tool returned, and the final answer."""
    parts = [part for entry in messages if entry.get('role') == 'assistant' for part in entry.get('parts') or []]
    results = [part.get('content', '') for part in parts if part.get('type') == 'tool_result']
    errors = [f'chat has no tool result with {text!r}'
              for text in (fixture['marker'], fixture['egress_proof'], 'blocked=403', fixture['mcp_proof'])
              if not any(text in result for result in results)]
    if not any(DONE in entry.get('content', '') for entry in messages if entry.get('role') == 'assistant'):
        errors.append('chat has no final answer')
    return errors


def verify_inspect(report):
    """inspect lists two shell calls and one MCP call, all ok, and no error."""
    entries = report.get('entries') or []
    spans = [entry.get('payload') or {} for entry in entries if entry.get('entry_type') == 'run.agent_span']
    errors = [f"inspect shows a tool call that is not ok: {json.dumps(span)}" for span in spans
              if span.get('status') != 'ok']
    errors += [f"inspect shows an error: {entry.get('entry_type')}: {entry.get('summary')}" for entry in entries
               if entry.get('severity') == 'error']
    for kind, count in (('bash', 2), ('mcp_tool', 1)):
        found = sum(span.get('kind') == kind for span in spans)
        if found != count:
            errors.append(f'inspect shows {found} {kind} calls, expected {count}')
    return errors


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    serve = commands.add_parser('serve')
    for name in ('allowed', 'blocked', 'certificate', 'key'):
        serve.add_argument('--' + name, required=True)
    commands.add_parser('verify-chat')
    commands.add_parser('verify-inspect')
    for command in ('serve', 'verify-chat'):
        for name in ('marker', 'egress-proof', 'mcp-proof'):
            commands.choices[command].add_argument('--' + name, required=True)
    args = parser.parse_args()
    if args.command != 'serve':
        document = json.load(sys.stdin)
        errors = verify_chat(vars(args), document) if args.command == 'verify-chat' else verify_inspect(document)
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
