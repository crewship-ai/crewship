import json
import unittest

import customer_image_fixture as fixture

PROOFS = {'marker': 'listing-1', 'egress_proof': 'egress-1', 'mcp_proof': 'order-1'}
OUTPUTS = {'call-ls': 'listing-1\n', 'call-egress': 'egress-1 blocked=403\n', 'call-mcp': 'order-1'}


def span(kind, status='ok'):
    return {'entry_type': 'run.agent_span', 'severity': 'info' if status == 'ok' else 'warn',
            'payload': {'kind': kind, 'status': status}}


class ModelTests(unittest.TestCase):
    def setUp(self):
        self.fixture = fixture.Fixture('192.88.99.10', '192.88.99.11', **PROOFS)

    def request(self, outputs):
        return {'input': [{'type': 'function_call_output', 'call_id': key, 'output': value}
                          for key, value in outputs.items()]}

    def test_each_turn_asks_for_the_next_tool_and_then_finishes(self):
        seen = {}
        for call_id, output in OUTPUTS.items():
            self.assertEqual(self.fixture.respond(self.request(seen))['call_id'], call_id)
            seen[call_id] = output
        self.assertEqual(self.fixture.respond(self.request(seen))['content'][0]['text'], fixture.DONE)
        self.assertEqual(self.fixture.state()['failures'], [])

    def test_a_wrong_tool_result_never_finishes(self):
        for call_id, output in (('call-ls', 'bwrap: No permissions'), ('call-egress', 'egress-1 blocked=200'),
                                ('call-mcp', 'MCP tool call requires approval')):
            with self.subTest(call_id):
                before = len(self.fixture.state()['failures'])
                text = self.fixture.respond(self.request(OUTPUTS | {call_id: output}))['content'][0]['text']
                self.assertNotIn(fixture.DONE, text)
                self.assertEqual(len(self.fixture.state()['failures']), before + 1)

    def test_commands_do_not_reveal_the_expected_results(self):
        calls = json.dumps([call for call, _ in self.fixture.turns()])
        for proof in PROOFS.values():
            self.assertNotIn(proof, calls)

    def test_mcp_tool_has_no_annotations(self):
        tool = self.fixture.mcp({'id': 1, 'method': 'tools/list'})['result']['tools'][0]
        self.assertNotIn('annotations', tool)
        self.assertIsNone(self.fixture.mcp({'method': 'notifications/initialized'}))


class VerifierTests(unittest.TestCase):
    def messages(self, outputs, answer=fixture.DONE):
        return [{'role': 'user', 'content': 'go'},
                {'role': 'assistant', 'content': answer,
                 'parts': [{'type': 'tool_result', 'content': value} for value in outputs]}]

    def test_chat_needs_every_result_and_the_answer(self):
        self.assertEqual(fixture.verify_chat(PROOFS, self.messages(OUTPUTS.values())), [])
        self.assertEqual(len(fixture.verify_chat(PROOFS, self.messages([]))), 4)
        self.assertEqual(len(fixture.verify_chat(PROOFS, self.messages(OUTPUTS.values(), 'no'))), 1)

    def test_inspect_needs_three_successful_calls_and_no_error(self):
        good = [span('bash'), span('bash'), span('mcp_tool')]
        self.assertEqual(fixture.verify_inspect({'entries': good}), [])
        for bad in ([], good[:2], good + [span('bash', 'error')],
                    good + [{'entry_type': 'run.failed', 'severity': 'error', 'summary': 'x'}]):
            self.assertTrue(fixture.verify_inspect({'entries': bad}))


if __name__ == '__main__':
    unittest.main()
