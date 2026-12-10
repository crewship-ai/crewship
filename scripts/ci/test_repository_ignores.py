"""Synthetic workspace files exercise the Git index and Docker build-context filters."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
SIDECARS = {f"nested/workspace.{suffix}-{sidecar}"
            for suffix in ("db", "sqlite", "sqlite3") for sidecar in ("journal", "shm", "wal")}
INPUTS = {"nested/testdata/input.json", ".env.example", ".env.production", "e2e/preview-profiles/dev2.env"}


class RepositoryIgnores(unittest.TestCase):
    def test_git_ignores_only_generated_fixture_paths(self):
        for path in SIDECARS | INPUTS:
            result = subprocess.run(["git", "check-ignore", "--no-index", "-q", "--", path], cwd=ROOT)
            self.assertEqual(result.returncode, 0 if path in SIDECARS else 1, path)

    @unittest.skipUnless(os.environ.get("GITHUB_ACTIONS") == "true", "uses the hosted Linux Docker builder")
    def test_docker_context_excludes_sqlite_sidecars_and_keeps_inputs(self):
        with tempfile.TemporaryDirectory() as temp:
            context = Path(temp, "context")
            for path in SIDECARS | INPUTS:
                target = context / path
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text("synthetic\n")
            (context / ".dockerignore").write_bytes((ROOT / ".dockerignore").read_bytes())
            output = Path(temp, "export")
            subprocess.run(["docker", "buildx", "build", "--output", f"type=local,dest={output}",
                            "--file", "-", str(context)], input="FROM scratch\nCOPY . /\n", text=True, check=True)
            for path in SIDECARS | INPUTS:
                self.assertEqual((output / path).exists(), path in INPUTS, path)
