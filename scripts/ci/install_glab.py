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
    # Go can fetch several modules concurrently. Only progress lines may
    # accompany transport failures. An unknown diagnostic is terminal.
    failures = 0
    for line in message.splitlines():
        line = line.strip()
        if not line or re.fullmatch(r'go: downloading \S+ \S+', line):
            continue
        if not re.search(r'https?://|sum[.]golang[.]org|proxy[.]golang[.]org|git fetch', line):
            return False
        if re.search(r'\b[45]\d\d (?:[A-Z]|status)', line, re.I):
            return False
        if not re.search(r'ETIMEDOUT|ECONNRESET|connection reset by peer|i/o timeout|TLS handshake timeout|'
                         r'unexpected EOF|stream error: stream ID \d+; INTERNAL_ERROR|HTTP/2.*INTERNAL_ERROR',
                         line, re.I):
            return False
        failures += 1
    return failures > 0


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
