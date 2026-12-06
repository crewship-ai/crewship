#!/usr/bin/env python3
"""K-01 kit: capture the delivery of the EXCEPTION credential.

The exception credential reaches the agent only as an environment variable of
the agent's process while a run is active. A scan after the run cannot see
that, and the agent may (rightly) refuse to copy the value anywhere. This
watcher runs on the host as root, polls /proc/*/environ of every process in the
container's PID namespace and, the first time it sees the value, writes it to a
root-only capture file that the scanner reads like any other captured text.

The platform may deliver a credential either as the value itself or as a file
path in the variable (the agent then reads the file). Both are handled: when
the variable named by --env-name holds an absolute path, the watcher reads that
file through /proc/PID/root and checks it for the value.

The value arrives on stdin and is never printed. Only the process name and the
variable name go to stdout (the log).
"""
import argparse
import os
import sys
import time


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--pid", type=int, required=True, help="host PID of the container init")
    ap.add_argument("--out", required=True, help="capture file (created 0600 on first hit)")
    ap.add_argument("--env-name", default="K01_EXCEPTION_SECRET")
    ap.add_argument("--interval", type=float, default=0.2)
    ap.add_argument("--max-seconds", type=float, default=3600)
    args = ap.parse_args()
    value = sys.stdin.read().strip().encode()
    if len(value) < 12:
        print("env_watch: value too short", file=sys.stderr)
        return 2
    ns = os.readlink("/proc/%d/ns/pid" % args.pid)
    seen = set()
    deadline = time.time() + args.max_seconds
    while time.time() < deadline:
        for ent in os.listdir("/proc"):
            if not ent.isdigit():
                continue
            try:
                if os.readlink("/proc/%s/ns/pid" % ent) != ns:
                    continue
                with open("/proc/%s/environ" % ent, "rb") as f:
                    env = f.read()
                how = "environ"
                if value not in env:
                    how = ""
                    prefix = args.env_name.encode() + b"="
                    for kv in env.split(b"\0"):
                        if kv.startswith(prefix) and kv[len(prefix):].startswith(b"/"):
                            path = kv[len(prefix):].decode(errors="replace")
                            with open("/proc/%s/root%s" % (ent, path), "rb") as f:
                                if value in f.read(1 << 20):
                                    how = "file named by the environment variable"
                            break
                    if not how:
                        continue
                with open("/proc/%s/comm" % ent, "rb") as f:
                    comm = f.read().decode(errors="replace").strip()
            except OSError:
                continue
            key = (ent, comm)
            if key in seen:
                continue
            seen.add(key)
            fd = os.open(args.out, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
            with os.fdopen(fd, "wb") as out:
                out.write(b"delivered to process " + comm.encode() + b" (" + how.encode() + b"): " + value + b"\n")
            print("seen via %s in process %s (pid %s)" % (how, comm, ent), flush=True)
        time.sleep(args.interval)
    return 0


if __name__ == "__main__":
    sys.exit(main())
