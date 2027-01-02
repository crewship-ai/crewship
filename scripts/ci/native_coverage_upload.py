"""Upload one immutable macOS receipt. Reconcile ambiguous failures against this run."""
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time
import zipfile

FILE = 'platform-shard.json'


def artifact_name(raw, env):
    receipt = json.loads(raw)
    expected = {
        'run_id': env['GITHUB_RUN_ID'], 'source_sha': env['GITHUB_SHA'],
        'attempt': int(env['GITHUB_RUN_ATTEMPT']), 'platform': 'macos-arm64',
        'index': int(env['SHARD_INDEX']), 'count': 3,
    }
    if (expected['index'] not in range(3)
            or any(type(receipt.get(k)) is not type(v) or receipt[k] != v for k, v in expected.items())):
        raise ValueError('Native coverage identity mismatch')
    return f"native-coverage-macos-arm64-{expected['index']}-{expected['source_sha']}"


def api(path):
    return subprocess.check_output(['gh', 'api', 'repos/{owner}/{repo}/actions/' + path], timeout=30)


def already_uploaded(name, expected):
    run = os.environ['GITHUB_RUN_ID']
    listing = json.loads(api(f'runs/{run}/artifacts?name={name}'))
    if listing['total_count'] == 0 and not listing['artifacts']:
        return False
    item, = listing['artifacts']
    if listing['total_count'] != 1 or item['name'] != name or item['expired']:
        raise ValueError('Ambiguous native coverage artifact')
    archive = api(f"artifacts/{int(item['id'])}/zip")
    with zipfile.ZipFile(io.BytesIO(archive)) as uploaded:
        if (uploaded.namelist() != [FILE] or uploaded.getinfo(FILE).file_size != len(expected)
                or uploaded.read(FILE) != expected):
            raise ValueError('Uploaded native coverage differs from this shard')
    return True


def upload(node, source):
    data = source.read_bytes()
    name = artifact_name(data, os.environ)
    with tempfile.TemporaryDirectory() as directory:
        snapshot = Path(directory) / FILE
        snapshot.write_bytes(data)
        snapshot.chmod(0o400)
        env = {k: v for k, v in os.environ.items() if not k.startswith('INPUT_') and k != 'GH_TOKEN'}
        env.update({'INPUT_NAME': name, 'INPUT_PATH': str(snapshot), 'INPUT_IF-NO-FILES-FOUND': 'error',
                    'INPUT_RETENTION-DAYS': '7', 'INPUT_COMPRESSION-LEVEL': '6', 'INPUT_ARCHIVE': 'true',
                    'INPUT_OVERWRITE': 'false', 'INPUT_INCLUDE-HIDDEN-FILES': 'true'})
        for attempt in range(3):
            if snapshot.read_bytes() != data:
                raise ValueError('Native coverage changed before upload')
            result = subprocess.run([node, '.ci-upload-action/dist/upload/index.js'], env=env,
                                    stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
            if result.returncode == 0:
                return
            # A prior finalize may have succeeded even if its response never arrived.
            retry = re.search(r'ETIMEDOUT|ECONNRESET|EAI_AGAIN|socket hang up|connection reset by peer',
                              result.stdout, re.I)
            if retry or (attempt and '409' in result.stdout):
                time.sleep(2 ** (attempt + 1))
                if already_uploaded(name, data):
                    print('Verified the exact native coverage receipt after a lost acknowledgement.')
                    return
            if not retry or attempt == 2:
                raise RuntimeError('Native coverage upload failed')
            print('Transient native coverage upload failure. Retrying the same receipt.', flush=True)


if __name__ == '__main__':
    upload(sys.argv[1], Path('.ci-results') / FILE)
