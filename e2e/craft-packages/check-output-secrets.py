"""Fails when the output of the Craft package gate holds the server's host key.

  CRAFT_GATE_SECRET=<key> check-output-secrets.py <output dir>

Looks for the key and for the crew and run tokens made from it in every file,
also inside zip archives (Playwright traces). A file that holds one is deleted,
so a later upload step cannot publish it. So is a file that cannot be read
completely, such as a trace cut off by a crash. The value itself is never printed.
"""
import io
import os
import pathlib
import re
import sys
import zipfile

secret = os.environ.get("CRAFT_GATE_SECRET", "").encode()
if len(secret) < 32:
    sys.exit("CRAFT_GATE_SECRET is missing")
TOKEN = re.compile(rb"(?:agtv2(?:\.[\w-]+){3}|crwv1(?:\.[\w-]+){2})\.[0-9a-f]{64}")


MAX_DEPTH = 3


def problem(data, name="", depth=0):
    """Why these bytes must not be published, or "" when all of them were read and hold nothing."""
    if secret in data or TOKEN.search(data):
        return "holds the gate's host key or a token made from it"
    if data[:2] != b"PK" and not name.lower().endswith(".zip"):
        return ""
    if depth == MAX_DEPTH:
        return f"holds zip archives nested more than {MAX_DEPTH} deep, so it could not be checked"
    try:
        with zipfile.ZipFile(io.BytesIO(data)) as archive:
            return next(filter(None, (problem(archive.read(entry), entry.filename, depth + 1) for entry in archive.infolist())), "")
    except Exception as error:  # damaged, cut off, encrypted or an unknown compression
        return f"holds a zip archive that could not be read ({type(error).__name__}), so it could not be checked"


root, checked, found = pathlib.Path(sys.argv[1]), 0, []
for path in sorted(root.rglob("*")):
    if path.is_file() and not path.is_symlink():
        checked += 1
        why = problem(path.read_bytes(), path.name)
        if why:
            found.append((path.relative_to(root).as_posix(), why))
            path.unlink()
for name, why in found:
    print(f"{name} {why}; the file was deleted and the gate fails", file=sys.stderr)
print(f"checked {checked} output files for the host key")
sys.exit(1 if found else 0)
