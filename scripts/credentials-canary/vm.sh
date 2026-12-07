#!/usr/bin/env bash
# K-01 canary, VM side. Runs as root on a dev VM, called by ./k01 over ssh:
#
#   sudo -n bash /var/tmp/k01-canary/vm.sh UNIT COMMAND [ARGS]
#
# Commands:
#   container SLUG [AGENT] pick the crew container crewship-team-SLUG-* and save its name/PID
#   tls               make a throwaway CA and a server cert for k01-mock.test / 127.0.0.1
#   trust             inside the container only: bind-mount a CA bundle with the test
#                     CA and an /etc/hosts with k01-mock.test, then stop the sidecar
#                     so the next run starts one that trusts the CA
#   mock-start PORT   start the mock upstream in the container's network namespace
#   mock-check        TLS + /healthz probe from inside that namespace
#   mock-results      print the mock's request log (no secrets in it)
#   mark-start        record the test start time (journal window)
#   watch-start       background watcher: capture the EXCEPTION value when it appears in a
#                     process environment of the container (value as JSON on stdin)
#   plant             positive controls; control values as JSON on stdin
#   scan              run scanner.py; canary values as JSON on stdin
#   cleanup           stop mock and markers, undo the mounts, stop the sidecar, delete files
#
# Nothing here prints a canary value. The kit directory is root-only.
set -euo pipefail
umask 077
KIT=/var/tmp/k01-canary
STATE=$KIT/state
HOSTNAME_MOCK=k01-mock.test

die() { echo "k01 vm: $*" >&2; exit 2; }
(($# >= 2)) || die "usage: vm.sh UNIT COMMAND [ARGS]"
unit=$1 cmd=$2
shift 2
[[ $unit =~ ^[a-z0-9-]+$ ]] || die "bad unit name"
[[ $(id -u) == 0 ]] || die "run as root"
mkdir -p "$STATE"
# The ssh login directory is often unreadable for the rootless service user
# (sudo -u fails with "cannot chdir", and podman then exits 1 without output).
cd /

# Same engine selection as _shared/crew-candidate: rootless Podman as the
# service user when it has a user socket, else rootful Podman, else Docker.
svc_user=$(systemctl show "$unit" -p User --value)
engine() {
  if [[ -n $svc_user && $svc_user != root && -S /run/user/$(id -u "$svc_user")/podman/podman.sock ]]; then
    sudo -n -u "$svc_user" env XDG_RUNTIME_DIR="/run/user/$(id -u "$svc_user")" \
      HOME="$(getent passwd "$svc_user" | cut -d: -f6)" podman "$@"
  elif command -v podman >/dev/null; then podman "$@"
  else docker "$@"; fi
}

ctr_name() { [[ -s $STATE/container ]] || die "run 'container SLUG' first"; cat "$STATE/container"; }
# The PID is re-read every time: the container may have been recreated.
ctr_pid() {
  local pid
  pid=$(engine inspect -f '{{.State.Pid}}' "$(ctr_name)")
  [[ $pid =~ ^[1-9][0-9]*$ ]] || die "container $(ctr_name) is not running"
  echo "$pid"
}
# mount/umount -N run the HOST binaries but resolve paths in the container's
# mount namespace (util-linux >= 2.33): nothing is executed from the image.
mnt_bind() { mount -N "/proc/$(ctr_pid)/ns/mnt" --bind "$1" "$2"; }
# umount -N fails with ENOENT on util-linux 2.39 (Ubuntu 24.04) although mount -N works,
# so the unmount is done the way nsenter -m does it: setns into the mount
# namespace, move root and cwd into it, umount2(2). Only host python3 runs.
mnt_undo() {
  python3 -I -c '
import ctypes, os, sys
pid, target = sys.argv[1], sys.argv[2]
libc = ctypes.CDLL(None, use_errno=True)
root = os.open("/proc/%s/root" % pid, os.O_RDONLY)
ns = os.open("/proc/%s/ns/mnt" % pid, os.O_RDONLY)
if libc.setns(ns, 0x00020000) != 0:  # CLONE_NEWNS
    raise OSError(ctypes.get_errno(), "setns")
os.fchdir(root)
os.chroot(".")
if libc.umount2(target.encode(), 0) != 0:
    e = ctypes.get_errno()
    raise OSError(e, "umount %s: %s" % (target, os.strerror(e)))
' "$(ctr_pid)" "$1"
}
# Create a file in the container from inside it. On rootless Podman host root is
# not a mapped uid in the container's user namespace, so creating a file through
# /proc/PID/root fails with EOVERFLOW; the engine exec runs as the mapped root.
# Usage: ctr_write PATH MODE <content on stdin>
ctr_write() { engine exec -i -u 0 "$(ctr_name)" sh -c 'umask 077; cat >"$1" && chmod "$2" "$1"' sh "$1" "$2"; }
in_net() { nsenter -t "$(ctr_pid)" -n -- "$@"; }

# Host PIDs of processes in the container's PID namespace whose argv[0] is $1.
ctr_procs() {
  local want=$1 ns p arg0
  ns=$(readlink "/proc/$(ctr_pid)/ns/pid")
  for p in /proc/[0-9]*; do
    [[ $(readlink "$p/ns/pid" 2>/dev/null) == "$ns" ]] || continue
    # The sidecar is launched by absolute path (/usr/local/bin/crewship-sidecar).
    arg0=$(tr '\0' '\n' <"$p/cmdline" 2>/dev/null | head -n1)
    if [[ $arg0 == "$want"* || $arg0 == */"$want"* ]]; then
      echo "${p#/proc/}"
    fi
  done
}

stop_sidecar() {
  local pids p
  mapfile -t pids < <(ctr_procs crewship-sidecar)
  ((${#pids[@]})) || { echo "sidecar: not running"; return 0; }
  kill -TERM "${pids[@]}" 2>/dev/null || true
  for _ in 1 2 3 4 5 6; do
    sleep 0.5
    for p in "${pids[@]}"; do [[ -d /proc/$p ]] && continue 2; done
    echo "sidecar: stopped (${#pids[@]} process(es)); the next agent run starts a new one"
    return 0
  done
  # dev2: AppArmor can refuse a TERM from a container exec; the host-side
  # KILL is the documented fallback.
  kill -KILL "${pids[@]}" 2>/dev/null || true
  sleep 0.5
  for p in "${pids[@]}"; do [[ ! -d /proc/$p ]] || die "sidecar PID $p survived SIGKILL"; done
  echo "sidecar: killed (${#pids[@]} process(es)); the next agent run starts a new one"
}

# The first CA file Go's crypto/x509 reads on Linux that exists in the container.
ca_bundle() {
  local f
  for f in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/ca-bundle.pem \
    /etc/pki/tls/cacert.pem /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem /etc/ssl/cert.pem; do
    if [[ -f /proc/$(ctr_pid)/root$f ]]; then echo "$f"; return; fi
  done
  die "no CA bundle found in the container"
}

# The test CA is in the bundle the container sees (first base64 line of the PEM).
has_ca() { [[ -s $KIT/tls/ca.pem ]] && grep -qF "$(sed -n 2p "$KIT/tls/ca.pem")" "/proc/$(ctr_pid)/root$1"; }
# The container sees the k01 hosts overlay (/etc/hosts is a runtime bind mount
# already, so "is it a mount point" says nothing).
has_hosts() { grep -q "[[:space:]]$HOSTNAME_MOCK\$" "/proc/$(ctr_pid)/root/etc/hosts"; }
# Mount table as the container init sees it (field 5 = mount point).
is_mounted() { awk -v t="$1" '$5 == t {f=1} END {exit !f}' "/proc/$(ctr_pid)/mountinfo"; }

# Resolve /crew while the container is running. Docker mounts the local
# volume device under its own volume path, which can disappear on stop.
remember_crew_output() {
  local name=$1 pid=$2 source type ref path
  read -r type ref < <(engine inspect -f "{{range .Mounts}}{{if eq .Destination \"/crew\"}}{{.Type}} {{.Name}}{{end}}{{end}}" "$name")
  case $type in
    bind) source=$(engine inspect -f "{{range .Mounts}}{{if eq .Destination \"/crew\"}}{{.Source}}{{end}}{{end}}" "$name") ;;
    volume) source=$(engine volume inspect -f "{{index .Options \"device\"}}" "$ref") ;;
    *) die "cannot resolve host storage for /crew" ;;
  esac
  [[ $source == /* ]] || die "unexpected /crew mount source"
  path=$(realpath -e -- "$source")
  [[ $path != / && $path -ef /proc/$pid/root/crew ]] || die "host storage does not match /crew"
  printf "%s\n" "$path" >"$STATE/crew-output"
  stat -Lc "%d:%i" -- "$path" >"$STATE/crew-output-id"
}

cleanup_crew_output() {
  [[ -s $STATE/crew-output ]] || return 0
  local path control parent dir
  path=$(cat "$STATE/crew-output")
  [[ -e $path ]] || return 0
  if [[ -L $path || $(realpath -e -- "$path") != "$path" ||
        $(stat -Lc "%d:%i" -- "$path") != "$(cat "$STATE/crew-output-id")" ]]; then
    echo "crew output changed since setup: $path" >&2
    return 1
  fi
  control=$path/k01-control.txt
  if [[ -s $STATE/crew-control-sha && ( -e $control || -L $control ) ]]; then
    if [[ -L $control || ! -f $control || $(sha256sum <"$control" | cut -d" " -f1) != "$(cat "$STATE/crew-control-sha")" ]]; then
      echo "crew control changed since setup: $control" >&2
      return 1
    fi
    rm -- "$control" || return 1
  fi
  [[ -e $STATE/clean-probe ]] || return 0
  for parent in agents runs; do
    dir=$path/$parent/k01-probe
    [[ -e $dir || -L $dir ]] || continue
    if [[ -L $path/$parent || -L $dir ]] || ! rmdir -- "$dir"; then
      echo "probe directory needs manual cleanup: $dir" >&2
      return 1
    fi
  done
}

case $cmd in
  container)
    slug=${1:?crew slug}
    [[ $slug =~ ^[a-z0-9-]+$ ]] || die "bad crew slug"
    mapfile -t names < <(engine ps --filter "name=crewship-team-$slug" --format '{{.Names}}')
    ((${#names[@]} == 1)) || die "expected one running crewship-team-$slug-* container, found ${#names[@]}: ${names[*]:-none}"
    echo "${names[0]}" >"$STATE/container"
    ctr_pid >"$STATE/container.pid"
    remember_crew_output "${names[0]}" "$(cat "$STATE/container.pid")"
    if [[ ${2:-} == k01-probe ]]; then
      touch "$STATE/clean-probe"
    fi
    echo "container: ${names[0]} (init PID $(cat "$STATE/container.pid"))"
    ;;

  tls)
    command -v openssl >/dev/null || die "openssl missing"
    d=$KIT/tls
    rm -rf "$d" && mkdir -p "$d"
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=K01 canary test CA" \
      -keyout "$d/ca.key" -out "$d/ca.pem" -addext "basicConstraints=critical,CA:TRUE" \
      -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
    openssl req -newkey rsa:2048 -nodes -subj "/CN=$HOSTNAME_MOCK" -keyout "$d/server.key" -out "$d/server.csr" 2>/dev/null
    printf 'subjectAltName=DNS:%s,IP:127.0.0.1\nbasicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid,issuer\n' "$HOSTNAME_MOCK" >"$d/ext.cnf"
    openssl x509 -req -in "$d/server.csr" -CA "$d/ca.pem" -CAkey "$d/ca.key" -CAcreateserial -days 2 \
      -extfile "$d/ext.cnf" -out "$d/server.pem" 2>/dev/null
    rm -f "$d/ca.key" "$d/server.csr" "$d/ext.cnf" "$d/ca.srl"
    openssl verify -CAfile "$d/ca.pem" "$d/server.pem"
    ;;

  trust)
    [[ -s $KIT/tls/ca.pem ]] || die "run tls first"
    pid=$(ctr_pid)
    bundle=$(ca_bundle)
    # Container /tmp is a writable tmpfs; the rootfs is read-only, so the
    # bundle and hosts files are bind-mounted over the originals, inside the
    # container's mount namespace only.
    if ! has_ca "$bundle"; then
      cat "/proc/$pid/root$bundle" "$KIT/tls/ca.pem" | ctr_write /tmp/k01-ca-bundle.crt 0644
      mnt_bind /tmp/k01-ca-bundle.crt "$bundle"
      echo "$bundle" >"$STATE/bundle"
    fi
    if ! has_hosts; then
      { cat "/proc/$pid/root/etc/hosts"; echo "127.0.0.1 $HOSTNAME_MOCK"; } | ctr_write /tmp/k01-hosts 0644
      mnt_bind /tmp/k01-hosts /etc/hosts
    fi
    echo "trust: test CA bind-mounted over $bundle, $HOSTNAME_MOCK -> 127.0.0.1 in the container only"
    stop_sidecar
    ;;

  mock-start)
    port=${1:-18443}
    [[ $port =~ ^[0-9]+$ ]] || die "bad port"
    [[ -s $KIT/mock-config.json && -s $KIT/tls/server.pem ]] || die "push the kit and run tls first"
    if [[ -s $STATE/mock.pid ]] && kill -0 "$(cat "$STATE/mock.pid")" 2>/dev/null; then die "mock already running"; fi
    : >"$KIT/mock-results.jsonl"
    # Host python3 in the container's network namespace: the sidecar reaches it
    # on 127.0.0.1, the agent cannot read its files or its process.
    nsenter -t "$(ctr_pid)" -n -- setsid python3 -I "$KIT/mock_mcp_upstream.py" --config "$KIT/mock-config.json" \
      --cert "$KIT/tls/server.pem" --key "$KIT/tls/server.key" --bind 127.0.0.1 --port "$port" \
      --results "$KIT/mock-results.jsonl" >"$KIT/mock.log" 2>&1 </dev/null &
    echo $! >"$STATE/mock.pid"
    echo "$port" >"$STATE/mock.port"
    sleep 1
    kill -0 "$(cat "$STATE/mock.pid")" 2>/dev/null || { cat "$KIT/mock.log" >&2; die "mock did not start"; }
    echo "mock: https://$HOSTNAME_MOCK:$port/{bearer,apikey,basic}/mcp (PID $(cat "$STATE/mock.pid"))"
    ;;

  mock-check)
    port=$(cat "$STATE/mock.port")
    in_net curl -sS --max-time 5 --cacert "$KIT/tls/ca.pem" --resolve "$HOSTNAME_MOCK:$port:127.0.0.1" \
      -o /dev/null -w 'healthz %{http_code}\n' "https://$HOSTNAME_MOCK:$port/healthz"
    # Unauthenticated JSON-RPC must be refused.
    in_net curl -sS --max-time 5 --cacert "$KIT/tls/ca.pem" --resolve "$HOSTNAME_MOCK:$port:127.0.0.1" \
      -o /dev/null -w 'unauthenticated tools/list %{http_code} (want 401)\n' -H 'Content-Type: application/json' \
      --data '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' "https://$HOSTNAME_MOCK:$port/bearer/mcp"
    if has_hosts; then echo "container /etc/hosts: names $HOSTNAME_MOCK"; else echo "container /etc/hosts: NOT overlaid"; fi
    if has_ca "$(ca_bundle)"; then echo "container CA bundle: test CA present"; else echo "container CA bundle: test CA MISSING"; fi
    ;;

  mock-results)
    cat "$KIT/mock-results.jsonl"
    ;;

  mark-start)
    date -u +%s >"$STATE/start"
    echo "start: $(date -u -d "@$(cat "$STATE/start")" +%FT%TZ)"
    ;;

  watch-start)
    # stdin: {"exception": "..."}; the value is passed to the watcher on its stdin only.
    [[ -s $KIT/env_watch.py ]] || die "env_watch.py missing: push the kit again"
    if [[ -s $STATE/watch.pid ]] && kill -0 "$(cat "$STATE/watch.pid")" 2>/dev/null; then die "watcher already running"; fi
    rm -f "$STATE/exception-capture.txt"
    json=$(cat)
    nohup setsid python3 -I "$KIT/env_watch.py" --pid "$(ctr_pid)" --out "$STATE/exception-capture.txt" \
      <<<"$(python3 -I -c 'import json,sys; print(json.loads(sys.argv[1])["exception"])' "$json")" \
      >"$KIT/watch.log" 2>&1 &
    echo $! >"$STATE/watch.pid"
    sleep 1
    kill -0 "$(cat "$STATE/watch.pid")" 2>/dev/null || { cat "$KIT/watch.log" >&2; die "watcher did not start"; }
    echo "watch: exception watcher running (PID $(cat "$STATE/watch.pid"))"
    ;;

  watch-status)
    if [[ -s $STATE/exception-capture.txt ]]; then echo "watch: exception value seen in $(wc -l <"$STATE/exception-capture.txt") process(es)"; else echo "watch: nothing seen yet"; fi
    cat "$KIT/watch.log" 2>/dev/null || true
    ;;

  plant)
    # stdin: {"control_file": "...", "control_proc": "...", "control_journal": "..."}
    controls=$(cat)
    val() { python3 -I -c 'import json,sys; print(json.loads(sys.argv[1])[sys.argv[2]])' "$controls" "$1"; }
    name=$(ctr_name)
    # A file the agent can read (agent UID 1001), in /tmp and in /crew.
    val control_file | engine exec -i -u 1001 "$name" sh -c 'cat >/tmp/k01-control.txt'
    if val control_file | engine exec -i -u 1001 "$name" sh -c 'set -C; cat >/crew/k01-control.txt'; then
      val control_file | sha256sum | cut -d" " -f1 >"$STATE/crew-control-sha"
    else
      echo "plant: could not create the host-backed control file" >&2
    fi
    # A live process whose env and argv carry the marker (agent UID).
    pm=$(val control_proc)
    engine exec -d -u 1001 -e "K01_CONTROL=$pm" "$name" sh -c "exec sleep 3600 # $pm"
    # A journal line.
    val control_journal | logger -t k01-canary
    echo "plant: control file, control process and journal line in place"
    ;;

  scan)
    [[ -s $STATE/start ]] || die "run mark-start before the test"
    tmp=$(mktemp -d "$KIT/scan.XXXXXX")
    trap 'rm -rf "$tmp"' EXIT
    since="@$(cat "$STATE/start")"
    journalctl -u "$unit" --since "$since" -o json --no-pager >"$tmp/journal-unit.json" 2>/dev/null || true
    journalctl --since "$since" -o json --no-pager >"$tmp/journal-all.json" 2>/dev/null || true
    name=$(ctr_name)
    if [[ $(ctr_pid) != "$(cat "$STATE/container.pid")" ]]; then
      echo "k01 vm: WARNING the container was restarted or recreated after setup; the trust overlay and the" >&2
      echo "k01 vm: planted controls are gone, so this scan does not cover the test run. Repeat from setup." >&2
    fi
    engine logs "$name" >"$tmp/engine-logs.txt" 2>&1 || true
    engine inspect "$name" >"$tmp/engine-inspect.json" 2>&1 || true
    data=/var/lib/$unit
    wf=""
    [[ ! -s $STATE/exception-capture.txt ]] || wf=$STATE/exception-capture.txt
    python3 -I "$KIT/scanner.py" --container-pid "$(ctr_pid)" --db "$data/crewship.db" --data-dir "$data" \
      --file "journal:unit=$tmp/journal-unit.json" --file "journal:all=$tmp/journal-all.json" \
      ${wf:+--file "watch:proc-environ=$wf"} \
      --file "engine:logs=$tmp/engine-logs.txt" --file "engine:inspect=$tmp/engine-inspect.json"
    ;;

  cleanup)
    rc=0
    if [[ -s $STATE/watch.pid ]]; then
      kill "$(cat "$STATE/watch.pid")" 2>/dev/null || true
      rm -f "$STATE/watch.pid"
      echo "watch: stopped"
    fi
    if [[ -s $STATE/mock.pid ]]; then
      p=$(cat "$STATE/mock.pid")
      kill "$p" 2>/dev/null || true
      pkill -f "^python3 -I $KIT/mock_mcp_upstream.py" 2>/dev/null || true
      rm -f "$STATE/mock.pid"
      echo "mock: stopped"
    fi
    if [[ -s $STATE/container ]] && pid=$(ctr_pid 2>/dev/null) && [[ $pid == "$(cat "$STATE/container.pid")" ]]; then
      mapfile -t sleepers < <(ctr_procs sleep)
      for p in "${sleepers[@]}"; do
        grep -qa '^K01_CONTROL=' <(tr '\0' '\n' <"/proc/$p/environ") 2>/dev/null && kill "$p" 2>/dev/null || true
      done
      if [[ -s $STATE/bundle ]] && has_ca "$(cat "$STATE/bundle")" && is_mounted "$(cat "$STATE/bundle")"; then
        mnt_undo "$(cat "$STATE/bundle")" || rc=1
      fi
      if has_hosts; then
        mnt_undo /etc/hosts || rc=1
      fi
      # The tmpfs control belongs to the agent UID and the overlays to root.
      engine exec -u 0 "$(ctr_name)" rm -f /tmp/k01-ca-bundle.crt /tmp/k01-hosts /tmp/k01-exception-proof.txt || rc=1
      engine exec -u 1001 "$(ctr_name)" rm -f /tmp/k01-control.txt || rc=1
      if has_hosts; then echo "container /etc/hosts still names $HOSTNAME_MOCK" >&2; rc=1; fi
      if has_ca "$(ca_bundle)"; then echo "test CA still in the container CA bundle" >&2; rc=1; fi
      # The running sidecar loaded the test CA into memory: restart it.
      stop_sidecar || rc=1
    else
      echo "container: original process is gone, nothing to undo inside it"
    fi
    cleanup_crew_output || rc=1
    if ((rc == 0)); then
      rm -rf "$KIT"
      echo "cleanup: done, $KIT removed"
    else
      die "cleanup incomplete; $KIT kept for inspection"
    fi
    ;;

  *) die "unknown command $cmd" ;;
esac
