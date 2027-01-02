#!/bin/bash
# Point the installed service at the chosen container runtime and start it.
set -euo pipefail
echo 'CREWSHIP_ALLOW_PRIVATE_ENDPOINTS=1' | sudo tee -a /etc/crewship/crewship.env > /dev/null
D=/etc/systemd/system/crewship.service.d; U=$(id -u crewship)
if [ "$RUNTIME_KIND" = podman-rootful ]; then
  sudo mkdir -p /etc/systemd/system/podman.socket.d
  printf '[Socket]\nSocketGroup=crewship\nSocketMode=0660\n' | sudo tee /etc/systemd/system/podman.socket.d/group.conf > /dev/null
  sudo systemctl daemon-reload; sudo systemctl stop podman.socket podman.service || true
  sudo systemctl enable --now podman.socket; sudo chmod 0755 /run/podman; ls -la /run/podman
elif [ "$RUNTIME_KIND" = podman-rootless ]; then
  sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
  sudo install -d -o crewship -g crewship -m 0750 /var/lib/crewship
  sudo usermod --add-subuids 300000-365535 --add-subgids 300000-365535 crewship
  echo 'host sets for every account:'; grep -n XDG_RUNTIME_DIR /etc/environment /etc/security/pam_env.conf || echo nothing
  sudo sed -i '/^XDG_RUNTIME_DIR=/d' /etc/environment
  sudo mkdir -p /etc/systemd/user/podman.service.d; printf '[Service]\nEnvironment=XDG_RUNTIME_DIR=%%t\n' | sudo tee /etc/systemd/user/podman.service.d/own.conf > /dev/null
  sudo loginctl enable-linger crewship; sleep 3
  ls -ld /run/user/$U /run/user/$U/bus || true; systemctl is-active user@$U || true
  sudo systemctl --user -M crewship@ enable --now podman.socket || {
    echo 'NOTE user manager not reachable, starting the API service directly'
    sudo systemd-run --unit=crewship-podman --uid=crewship --gid=crewship -p Delegate=yes -E XDG_RUNTIME_DIR=/run/user/$U -E HOME=/var/lib/crewship bash -c "mkdir -p /run/user/$U/podman; exec podman system service --time=0 unix:///run/user/$U/podman/podman.sock"
  }
  sleep 3; sudo ls -la /run/user/$U/podman
  sudo -u crewship env -i PATH="$PATH" XDG_RUNTIME_DIR=/run/user/$U HOME=/var/lib/crewship bash -c 'cd / && podman info --format "{{.Host.Security.Rootless}} {{.Host.NetworkBackend}} {{.Host.CgroupManager}}"'
  sudo mkdir -p $D
  printf '[Service]\nProtectHome=no\nEnvironment=XDG_RUNTIME_DIR=/run/user/%s\n' "$U" | sudo tee $D/rootless.conf > /dev/null
  sudo systemctl daemon-reload
fi
if [ "${ACCOUNT:-}" = uid1001 ]; then
  sudo mkdir -p $D
  printf '[Service]\nUser=%s\nGroup=%s\nProtectHome=no\n' "$(id -un 1001)" "$(id -gn 1001)" | sudo tee $D/account.conf > /dev/null
  sudo systemctl daemon-reload
fi
if [ -n "${UNIT_EXTRA:-}" ]; then
  sudo mkdir -p $D; printf '[Service]\n%s\n' "$UNIT_EXTRA" | sudo tee $D/extra.conf > /dev/null; sudo systemctl daemon-reload
fi
sudo systemctl enable --now crewship; sleep 5
systemctl show crewship -p KillMode
sudo systemctl status crewship --no-pager -n 15 || true
if [ "$RUNTIME_KIND" = podman-rootless ]; then bash .github/first-run/rootless.sh; fi
