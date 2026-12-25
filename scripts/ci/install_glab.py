"""Retry only network failures when fetching the checksummed glab fixture."""
import os
import re
import subprocess
import sys
import time


def transient(message):
    if re.search(r'checksum mismatch|SECURITY ERROR|does not match|invalid signature|'
                 r'verification failed|sumdb.*mismatch|invalid checksum|hash mismatch', message, re.I):
        return False
    if not re.search(r'https?://|sum[.]golang[.]org|proxy[.]golang[.]org|git fetch', message):
        return False
    return bool(re.search(r'ETIMEDOUT|ECONNRESET|connection reset by peer|i/o timeout|TLS handshake timeout|'
                          r'unexpected EOF|stream error: stream ID \d+; INTERNAL_ERROR|HTTP/2.*INTERNAL_ERROR',
                          message, re.I))


def glab():
    for attempt in range(3):
        result = subprocess.run(['go', 'install', 'gitlab.com/gitlab-org/cli/cmd/glab@v1.130.0'],
                                env=dict(os.environ, GOSUMDB='sum.golang.org'), text=True,
                                stderr=subprocess.PIPE)
        if not result.returncode:
            return
        print(result.stderr, file=sys.stderr)
        if attempt == 2 or not transient(result.stderr):
            raise SystemExit(result.returncode)
        time.sleep(2 ** (attempt + 1))


if __name__ == '__main__':
    glab()
