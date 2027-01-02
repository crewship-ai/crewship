#!/bin/bash
# The packaged service with a rootless container runtime: the unit as shipped, or with one line changed.
U=$(id -u crewship); SOCK=/run/user/$U/podman/podman.sock; D=/etc/systemd/system/crewship.service.d
. /etc/os-release; echo "host: $PRETTY_NAME, $(podman --version), $(systemctl --version | head -1)"; grep crewship /etc/subuid /etc/subgid
user() { sudo env -i PATH=/usr/bin:/bin systemctl --user -M crewship@ "$@"; }
ping_from() { # $1 label, then the sandbox settings of the service
  local n=$1 p=(); shift; for x in "$@"; do p+=(-p "$x"); done
  sudo env -i PATH=/usr/bin:/bin systemd-run --quiet --pipe --wait -p User=crewship -p Group=crewship -p NoNewPrivileges=yes -p ProtectSystem=full "${p[@]}" \
    bash -c "cd /; ls -ld $SOCK 2>&1; for i in 1 2 3; do curl -s -m 20 -o /dev/null -w 'ping %{http_code} after %{time_total}s %{errormsg}\n' --unix-socket $SOCK http://d/_ping; done" 2>&1 | sed "s/^/$n: /"
}
echo "user manager: $(user show-environment | grep -E '^(XDG_|HOME)' | tr '\n' ' ')"
sudo systemctl stop crewship; sudo rm -f $D/rootless.conf; user reset-failed podman.socket podman.service; user restart podman.socket; sleep 1
ping_from 'plain account' ProtectHome=no; ping_from 'sandbox as shipped' ProtectHome=yes
echo "RESULT socket alive before the trial: $(user is-active podman.socket)"
if [ "$TRIALS" != rootlessshipped ]; then sudo mkdir -p $D; printf '[Service]\nProtectHome=no\n' | sudo tee $D/rootless.conf; fi
if [ "$TRIALS" = stopnew ] || [ "$TRIALS" = newcrunwork ] || [ "$TRIALS" = newcrunslow ]; then
  curl -fsSL -o /tmp/crun https://github.com/containers/crun/releases/download/1.32/crun-1.32-linux-amd64
  echo "5774caf8c8829ddd80581b8cb43b49ead741bc07d647c80b857d66674764bae7  /tmp/crun" | sha256sum -c - || exit 1
  sudo install -m 0755 /tmp/crun /usr/local/bin/crun-new; sudo mkdir -p /etc/containers/containers.conf.d
  printf '[engine]\nruntime = "crun"\n[engine.runtimes]\ncrun = ["/usr/local/bin/crun-new"]\n' | sudo tee /etc/containers/containers.conf.d/90-crun.conf; user restart podman.service
fi
echo "packaged $(crun --version | head -1); the account uses: $(cd /; sudo -u crewship env -i PATH=/usr/bin:/bin HOME=/var/lib/crewship XDG_RUNTIME_DIR=/run/user/$U podman info --format '{{.Host.OCIRuntime.Path}} {{.Host.OCIRuntime.Version}}' | head -2 | tr '\n' ' ')"
sudo systemctl daemon-reload; sudo systemctl reset-failed crewship; AT=$(date '+%F %T'); sudo systemctl start crewship
for _ in $(seq 30); do curl -fsS -m 2 http://127.0.0.1:8080/healthz > /dev/null 2>&1 && break; sleep 1; done
echo "RESULT $TRIALS: $(systemctl show crewship -p ProtectHome,ActiveState,SubState,NRestarts | tr '\n' ' ') healthz=$(curl -s -m 2 -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/healthz) readyz=$(curl -s -m 5 -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/readyz)"
sudo journalctl -u crewship --since "$AT" --no-pager -o cat | grep -iE 'runtime|podman|docker|fail|error|warn' | cut -c1-320 | head -20
echo "after: socket $(user is-active podman.socket) service $(user is-active podman.service)"
exit 0
