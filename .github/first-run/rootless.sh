#!/bin/bash
# Which settings let the packaged service reach the rootless container runtime?
U=$(id -u crewship); SOCK=/run/user/$U/podman/podman.sock; D=/etc/systemd/system/crewship.service.d
. /etc/os-release; echo "host: $PRETTY_NAME, $(podman --version)"; systemctl cat crewship --no-pager | grep -vE '^#|^$'
state() {
  echo "=== $1"; sudo systemctl daemon-reload; sudo systemctl reset-failed crewship; local at; at=$(date '+%F %T'); sudo systemctl restart crewship
  for _ in $(seq 20); do curl -fsS -m 2 http://127.0.0.1:8080/healthz > /dev/null 2>&1 && break; sleep 1; done
  echo "RESULT $1: $(systemctl show crewship -p ActiveState,SubState,NRestarts,ExecMainStatus | tr '\n' ' ') healthz=$(curl -s -m 2 -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/healthz)"
  sudo journalctl -u crewship --since "$at" --no-pager -o cat | grep -vE '^$' | cut -c1-300 | head -14
}
look() { # the same sandbox as the service, without the service
  echo "--- socket seen with $*"; local p=(); for x in "$@"; do p+=(-p "$x"); done
  sudo systemd-run --quiet --pipe --wait -p User=crewship -p Group=crewship -p NoNewPrivileges=yes -p ProtectSystem=full "${p[@]}" \
    bash -c "ls -ld /run/user/$U 2>&1; ls -la $SOCK 2>&1; for i in 1 2 3; do curl -s -m 20 -o /dev/null -w 'ping %{http_code} after %{time_total}s (%{errormsg})\n' --unix-socket $SOCK http://d/_ping; done; curl -s -m 20 --unix-socket $SOCK http://d/version | cut -c1-300" 2>&1
}
sudo journalctl _UID="$U" --no-pager -o short-precise | grep -iE 'podman|error|fail' | cut -c1-260 | tail -20
look ProtectHome=no; look ProtectHome=yes
set_dropin() { printf '[Service]\n%s\n' "$1" | sudo tee $D/rootless.conf > /dev/null; }
sudo rm -f $D/rootless.conf; state 'unit as shipped'
set_dropin "ProtectHome=no"; state 'ProtectHome=no'
set_dropin "ProtectHome=no
Environment=XDG_RUNTIME_DIR=/run/user/$U"; state 'ProtectHome=no, XDG_RUNTIME_DIR'
set_dropin "ProtectHome=no
Environment=DOCKER_HOST=unix://$SOCK"; state 'ProtectHome=no, DOCKER_HOST'
echo '--- doctor'; sudo systemd-run --quiet --pipe --wait -p User=crewship -p Group=crewship -p Environment=HOME=/var/lib/crewship crewship doctor 2>&1 | cut -c1-220 | head -40
echo '--- user units'; sudo systemctl --user -M crewship@ status podman.socket podman.service --no-pager -n 20 2>&1 | cut -c1-240
sudo journalctl _UID="$U" --no-pager -o short-precise | grep -iE 'podman|error|fail' | cut -c1-260 | tail -20
exit 0
