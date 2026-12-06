#!/usr/bin/env python3
"""K-01 canary scanner (PRD-credentials §11 K-01).

Reads canary values as JSON on stdin and searches every location the PRD
names for them. Prints only labels, locations and counts, never a value.

stdin:  {"items": [{"label": "mcp_bearer", "value": "...", "kind": "protected"},
                   {"label": "control_file", "value": "...", "kind": "control",
                    "expect": "container-file"}]}

Locations (all optional, combine freely):
  --container-pid PID   host PID of the crew container's init process. Scans
                        /proc/<pid>/environ and /proc/<pid>/cmdline of every
                        process in that PID namespace, and the container
                        filesystem through /proc/PID/root under --container-paths.
  --db FILE             SQLite database, opened read-only. Every column of every
                        table except the --exclude-column ones, plus the raw
                        bytes of FILE, FILE-wal and FILE-shm (deleted pages).
  --data-dir DIR        every regular file under DIR (raw; *.gz decompressed).
  --file NAME=PATH      an extra captured text (journal export, engine logs...).

A value is matched raw and in base64 (standard and URL alphabets, every byte
alignment, so a value inside a larger encoded blob is still found), plus the
HTTP Basic form base64(":" + value).

Exit status: 0 when every protected item has zero findings and every control
item was found in its expected location kind; 1 otherwise; 2 on usage error.

Python 3.9+ standard library only. Run as root on the VM.
"""

import argparse
import base64
import gzip
import json
import os
import re
import sqlite3
import stat
import sys

DEFAULT_CONTAINER_PATHS = "/home,/root,/tmp,/var/tmp,/secrets,/crew,/output,/workspace,/run/secrets,/opt/crew-tools"
DEFAULT_EXCLUDED_COLUMNS = "credentials.encrypted_value,credential_fields.encrypted_value"
MAX_FILE = 256 << 20
CHUNK = 8 << 20


def needles(value):
    """Every byte string the value may appear as."""
    out = {value.encode()}
    for plain in (value.encode(), b":" + value.encode()):
        for enc in (base64.standard_b64encode, base64.urlsafe_b64encode):
            for k in range(3):
                s = enc(b"\0" * k + plain)
                lo, hi = (k * 4 + 2) // 3, len(s) - 4
                if hi - lo >= 12:
                    out.add(s[lo:hi])
    return sorted(out, key=len, reverse=True)


class Matcher:
    def __init__(self, items):
        self.items = items
        self.patterns = []
        for it in items:
            alts = b"|".join(re.escape(n) for n in needles(it["value"]))
            self.patterns.append((it["label"], re.compile(alts)))
        self.overlap = max(len(n) for it in items for n in needles(it["value"]))

    def labels_in(self, data):
        return [label for label, rx in self.patterns if rx.search(data)]


class Report:
    def __init__(self, matcher):
        self.matcher = matcher
        self.hits = {it["label"]: {} for it in matcher.items}
        self.coverage = {}

    def cover(self, kind, n=1):
        self.coverage[kind] = self.coverage.get(kind, 0) + n

    def check(self, location, data):
        for label in self.matcher.labels_in(data):
            locs = self.hits[label]
            locs[location] = locs.get(location, 0) + 1

    def check_stream(self, location, f):
        """Chunked scan with overlap so a value across a chunk edge is found."""
        tail = b""
        found = set()
        while True:
            chunk = f.read(CHUNK)
            if not chunk:
                break
            data = tail + chunk
            found.update(self.matcher.labels_in(data))
            tail = data[-self.matcher.overlap:]
        for label in found:
            locs = self.hits[label]
            locs[location] = locs.get(location, 0) + 1


def read_small(path):
    try:
        with open(path, "rb") as f:
            return f.read(MAX_FILE)
    except OSError:
        return None


def scan_processes(rep, cpid):
    try:
        target = os.readlink("/proc/%d/ns/pid" % cpid)
    except OSError as e:
        raise SystemExit("cannot read the container PID namespace: %s" % e)
    for name in os.listdir("/proc"):
        if not name.isdigit():
            continue
        pid = int(name)
        try:
            if os.readlink("/proc/%d/ns/pid" % pid) != target:
                continue
            st = os.stat("/proc/%d" % pid)
        except OSError:
            continue
        comm = (read_small("/proc/%d/comm" % pid) or b"?").strip().decode("utf-8", "replace")
        tag = "%s uid=%d" % (comm, st.st_uid)
        rep.cover("processes")
        for part in ("environ", "cmdline"):
            data = read_small("/proc/%d/%s" % (pid, part))
            if data is not None:
                rep.check("proc-%s:%s" % (part, tag), data)


def scan_tree(rep, root, label_prefix, strip=""):
    """Every regular file under root, not following symlinks or crossing into /proc,/sys,/dev."""
    if not os.path.isdir(root):
        return
    for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
        rel = dirpath[len(strip):] if strip and dirpath.startswith(strip) else dirpath
        dirnames[:] = [d for d in dirnames if (rel.rstrip("/") + "/" + d) not in ("/proc", "/sys", "/dev")]
        for fn in filenames:
            path = os.path.join(dirpath, fn)
            try:
                st = os.lstat(path)
            except OSError:
                continue
            if not stat.S_ISREG(st.st_mode):
                continue
            shown = path[len(strip):] if strip and path.startswith(strip) else path
            if st.st_size > MAX_FILE:
                rep.cover(label_prefix + "-skipped-large")
                continue
            try:
                with open(path, "rb") as f:
                    rep.cover(label_prefix + "-files")
                    rep.check_stream("%s:%s" % (label_prefix, shown), f)
                if fn.endswith(".gz"):
                    with gzip.open(path, "rb") as g:
                        rep.check_stream("%s:%s(gunzip)" % (label_prefix, shown), g)
            except (OSError, EOFError, gzip.BadGzipFile):
                rep.cover(label_prefix + "-unreadable")


def scan_db(rep, path, excluded):
    uri = "file:%s?mode=ro" % path
    con = sqlite3.connect(uri, uri=True)
    con.text_factory = bytes
    tables = [r[0].decode() for r in con.execute("SELECT name FROM sqlite_master WHERE type='table'")]
    for t in tables:
        cols = [r[1].decode() for r in con.execute('PRAGMA table_info("%s")' % t.replace('"', '""'))]
        for c in cols:
            if "%s.%s" % (t, c) in excluded:
                rep.cover("db-columns-excluded")
                continue
            rep.cover("db-columns")
            q = 'SELECT CAST("%s" AS BLOB) FROM "%s" WHERE "%s" IS NOT NULL' % (
                c.replace('"', '""'), t.replace('"', '""'), c.replace('"', '""'))
            try:
                for (val,) in con.execute(q):
                    if val:
                        rep.check("db:%s.%s" % (t, c), bytes(val))
            except sqlite3.DatabaseError:
                rep.cover("db-columns-unreadable")
    con.close()
    for suffix in ("", "-wal", "-shm"):
        p = path + suffix
        if os.path.isfile(p):
            with open(p, "rb") as f:
                rep.cover("db-raw-files")
                rep.check_stream("db-raw:%s" % os.path.basename(p), f)


def verdict(items, rep):
    ok = True
    rows = []
    for it in items:
        locs = rep.hits[it["label"]]
        total = sum(locs.values())
        if it["kind"] == "protected":
            good = total == 0
        else:
            want = it.get("expect", "")
            good = any(loc.startswith(want) for loc in locs) if want else total > 0
        ok = ok and good
        rows.append({"label": it["label"], "kind": it["kind"], "expect": it.get("expect"),
                     "findings": total, "locations": locs, "pass": good})
    return ok, rows


def main(argv=None):
    ap = argparse.ArgumentParser(description="K-01 canary scanner; values on stdin, counts on stdout.")
    ap.add_argument("--container-pid", type=int)
    ap.add_argument("--container-paths", default=DEFAULT_CONTAINER_PATHS)
    ap.add_argument("--db")
    ap.add_argument("--exclude-column", default=DEFAULT_EXCLUDED_COLUMNS,
                    help="comma-separated table.column list skipped in the column scan")
    ap.add_argument("--data-dir", action="append", default=[])
    ap.add_argument("--file", action="append", default=[], help="NAME=PATH of a captured text")
    args = ap.parse_args(argv)

    try:
        doc = json.load(sys.stdin)
        items = doc["items"]
        for it in items:
            if not isinstance(it.get("value"), str) or len(it["value"]) < 12:
                raise ValueError("every item needs a value of at least 12 characters")
            if it.get("kind") not in ("protected", "control"):
                raise ValueError("kind must be protected or control")
    except (ValueError, KeyError, TypeError) as e:
        print("scanner: bad canary input: %s" % e, file=sys.stderr)
        return 2

    rep = Report(Matcher(items))
    if args.container_pid:
        scan_processes(rep, args.container_pid)
        root = "/proc/%d/root" % args.container_pid
        for p in args.container_paths.split(","):
            p = p.strip()
            if p:
                scan_tree(rep, root + p, "container-file", strip=root)
    if args.db:
        scan_db(rep, args.db, set(x.strip() for x in args.exclude_column.split(",") if x.strip()))
    for d in args.data_dir:
        scan_tree(rep, d, "data-dir")
    for spec in args.file:
        name, _, path = spec.partition("=")
        if not path or not os.path.isfile(path):
            rep.cover("captures-missing")
            continue
        with open(path, "rb") as f:
            rep.cover("captures")
            rep.check_stream(name, f)

    ok, rows = verdict(items, rep)
    json.dump({"pass": ok, "coverage": rep.coverage, "items": rows}, sys.stdout, indent=2, sort_keys=True)
    sys.stdout.write("\n")
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
