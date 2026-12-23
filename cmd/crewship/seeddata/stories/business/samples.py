#!/usr/bin/env python3
"""Write samples.json: what the Pages show before anybody ran a story.

The content is the output of story.py for the shipped catalogue, labelled as a
sample. Run it after changing the catalogue or story.py; test_story.py fails
when the file is out of date.
"""
import json
from pathlib import Path
import tempfile

import story

TARGET = Path(__file__).with_name('samples.json')
LABEL = 'Sample result: '
ISSUE = 'SAMPLE-ISSUE'


def table(records):
    first, *rest = records['columns']
    return {'columns': [{**first, 'label': 'Sample record'}, *rest], 'rows': records['rows']}


def text(summary, *blocks):
    return story.narrative(LABEL + summary['verdict'], *(b for b in blocks if ISSUE not in b))


def build():
    out = {}
    root = story.ROOT
    try:
        for s in json.loads(story.CATALOGUE.read_text()):
            slug = s['slug']
            with tempfile.TemporaryDirectory() as temp:
                story.ROOT = Path(temp)
                (story.ROOT / 'bindings.json').write_text(json.dumps({slug: {'identifier': ISSUE}}))
                check = story.run(slug, 'check')
                waiting = story.run(slug, 'prepare')
                draft = story.run(slug, 'draft', '<demo-draft>' + s['sample_draft'] + '</demo-draft>')
                done = story.run(slug, 'complete')
            texts = lambda summary: [b['text'] for b in summary['blocks']]
            out[slug] = {
                'records': table(check['records']),
                'finding': text(check['summary'], *texts(check['summary'])),
                'draft': text(draft['summary'], s['sample_draft'], 'Written for the demo. Your agent writes its own draft.'),
                'proposal': text(waiting['summary'], texts(waiting['summary'])[0], 'In a real run the decision waits in Inbox.' if s['approval'] else 'A real run repairs the local demo delivery without asking.'),
                'outcome': text(done['summary'], *texts(done['summary']), 'This is an example. No run has finished yet and nothing was sent.'),
                'resolved-records': table(done['records']),
            }
    finally:
        story.ROOT = root
    return out


if __name__ == '__main__':
    TARGET.write_text(json.dumps(build(), indent=1, ensure_ascii=False) + '\n')
