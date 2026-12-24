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

    def request(self, outputs, scenario='customer'):
        # Codex sends the system prompt and the message as one text.
        prompt = {'type': 'message', 'role': 'user',
                  'content': [{'type': 'input_text', 'text': '[USER]\n' + fixture.PROMPTS[scenario]}]}
        return {'input': [prompt] + [{'type': 'function_call_output', 'call_id': key, 'output': value}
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

    def test_the_prompt_chooses_the_calls(self):
        for scenario, call_id, good, bad in (
                ('settings', 'call-jq', 'jq-1.8.1\n', 'jq-1.7.1\n'),
                ('refused', 'call-patch', fixture.CODEX_REFUSAL + '; rejected by user approval settings', 'Success')):
            with self.subTest(scenario):
                self.assertEqual(self.fixture.respond(self.request({}, scenario))['call_id'], call_id)
                self.assertEqual(self.fixture.respond(self.request({call_id: good}, scenario))['content'][0]['text'],
                                 fixture.DONE)
                self.assertNotIn(fixture.DONE, json.dumps(self.fixture.respond(self.request({call_id: bad}, scenario))))

    def test_an_unknown_prompt_never_finishes(self):
        self.assertNotIn(fixture.DONE, json.dumps(self.fixture.respond({'input': []})))
        self.assertEqual(len(self.fixture.state()['failures']), 1)

    def test_commands_do_not_reveal_the_expected_results(self):
        calls = json.dumps([call for scenario in fixture.PROMPTS for call, _ in self.fixture.turns(scenario)])
        for proof in [*PROOFS.values(), fixture.JQ, fixture.CODEX_REFUSAL]:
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
        wanted = [*PROOFS.values(), 'blocked=403']
        self.assertEqual(fixture.verify_chat(wanted, self.messages(OUTPUTS.values())), [])
        self.assertEqual(len(fixture.verify_chat(wanted, self.messages([]))), 4)
        self.assertEqual(len(fixture.verify_chat(wanted, self.messages(OUTPUTS.values(), 'no'))), 1)

    def test_inspect_needs_exactly_the_successful_calls_and_no_error(self):
        calls = {'bash': 2, 'mcp_tool': 1}
        good = [span('bash'), span('bash'), span('mcp_tool')]
        self.assertEqual(fixture.verify_inspect({'entries': good}, calls), [])
        for bad in ([], good[:2], good + [span('bash', 'error')], good + [span('file_change')],
                    good + [{'entry_type': 'run.failed', 'severity': 'error', 'summary': 'x'}]):
            self.assertTrue(fixture.verify_inspect({'entries': bad}, calls))

    def test_a_refusal_needs_its_cause_in_both_places(self):
        refused = span('file_change', 'error')
        refused['payload']['attributes'] = {'outcome': 'denied', 'cause': fixture.REFUSAL + ' More.'}
        chat, report = self.messages([fixture.REFUSAL + ' More.']), {'entries': [refused]}
        self.assertEqual(fixture.verify_refused(chat, report), [])
        self.assertEqual(len(fixture.verify_refused(self.messages(['Success']), report)), 1)
        for entries in ([], [span('file_change')], [span('file_change', 'error')], [refused, span('bash')]):
            self.assertEqual(len(fixture.verify_refused(chat, {'entries': entries})), 1)


if __name__ == '__main__':
    unittest.main()
