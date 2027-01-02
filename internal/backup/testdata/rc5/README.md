`instance.tar.zst` is an instance backup made by the released `v0.1.0-rc.5`
binary for Linux: a new server filled with `crewship seed` (the offline demo and
the UI tour), automations on `mission.status_change`, three routines that wait for
an approval before they call `127.0.0.1:47811`, file an issue or send a notice,
each started once by a person and once by an automation, and
`crewship admin instance backups run --scope instance` with the recovery kit on.
It holds demo data only and is encrypted for `../compat/TEST-ONLY-age-identity.txt`.

The host name in the manifest was replaced with `demo-server`. The payload and
its checksum are what rc.5 wrote. Do not regenerate it: it stands for backups
that already exist.
