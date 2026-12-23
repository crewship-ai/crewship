"""The Craft package gate's check of its own output (e2e/craft-packages/check-output-secrets.py)."""
import hashlib
import io
import os
import pathlib
import random
import subprocess
import sys
import tempfile
import unittest
import zipfile

SCRIPT = pathlib.Path(__file__).resolve().parents[2] / "e2e/craft-packages/check-output-secrets.py"
KEY = hashlib.sha256(b"not a real key").hexdigest()


def zipped(name, data):
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w", zipfile.ZIP_DEFLATED) as archive:
        archive.writestr(name, data)
    return buffer.getvalue()


def nested(data, levels):
    for level in range(levels):
        data = zipped(f"{level}.bin", data)
    return data


class CraftGateOutputTests(unittest.TestCase):
    def check(self, files):
        """Runs the check; returns its exit code, its message and the files left."""
        with tempfile.TemporaryDirectory() as folder:
            root = pathlib.Path(folder)
            for name, data in files.items():
                (root / name).write_bytes(data)
            result = subprocess.run([sys.executable, str(SCRIPT), folder], capture_output=True, text=True,
                                    env={**os.environ, "CRAFT_GATE_SECRET": KEY})
            self.assertNotIn(KEY, result.stdout + result.stderr)
            return result.returncode, result.stderr, sorted(p.name for p in root.iterdir())

    def test_clean_output_passes(self):
        files = {"server.log": b"ready", "trace.zip": nested(b"a page", 3), "empty.zip": zipped("a", b"")}
        self.assertEqual(self.check(files), (0, "", sorted(files)))

    def test_key_and_derived_tokens_are_found(self):
        tokens = {"key": KEY, "run": f"agtv2.d3M.YWdlbnQ.cnVu.{'a' * 64}", "crew": f"crwv1.ws.crew.{'b' * 64}"}
        for name, value in tokens.items():
            for data in (value.encode(), nested(value.encode(), 3)):
                with self.subTest(name, zipped=data[:2] == b"PK"):
                    code, message, left = self.check({"bad": data, "good.log": b"ready"})
                    self.assertEqual((code, left), (1, ["good.log"]))
                    self.assertIn("host key or a token", message)

    def test_damaged_zip_fails(self):
        whole = zipped("trace.network", random.Random(1).randbytes(4096).hex().encode() + KEY.encode())
        damaged = bytearray(whole)
        damaged[200] ^= 0xFF
        cases = {"cut off": whole[:len(whole) // 2], "changed": bytes(damaged), "nested": zipped("inner.zip", whole[:300]),
                 "no signature": b"\0" * 100}
        for name, data in cases.items():
            with self.subTest(name):
                code, message, left = self.check({"trace.zip": data})
                self.assertEqual((code, left), (1, []))
                self.assertIn("could not be read", message)

    def test_zip_nested_too_deep_fails(self):
        code, message, left = self.check({"trace.zip": nested(KEY.encode(), 4)})
        self.assertEqual((code, left), (1, []))
        self.assertIn("nested more than 3 deep", message)


if __name__ == "__main__":
    unittest.main()
