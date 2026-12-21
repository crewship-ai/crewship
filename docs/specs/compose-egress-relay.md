# Compose egress relay

On the production Compose file, crews sit on the internal `crewship-agents`
bridge and have no route out (#5420). The crew's sidecar sends its outbound
connections as `CONNECT` tunnels to the server's egress relay, served only on
the managed IPC TLS endpoint on that bridge. The server, the only service on
the outbound `crewship-egress` network, dials the target.

## Authority

- The sidecar authenticates with `Proxy-Authorization: Bearer <crew token>`.
  The relay accepts only a valid crew token (`crwv1`) for a crew that exists
  and is not deleted. Workspace tokens and unknown crews get 407.
- A crewless agent's scheduled run uses the stand-in crew
  `scheduler-<workspace ID>`, which has no crew row. Its token is accepted
  while the workspace exists, and its tunnels follow only the settled sidecar
  policy: without one they are refused. Every other container run has a
  crew, and a sidecar without a crew is never pointed at the relay.
- The sidecar (UID 1002) receives the crew token on its boot channel. The
  agent user (UID 1001) cannot read it.
- The crew token has no expiry. It is derived from the installation's
  internal token and changes only when that token rotates. A token copied out
  of a sidecar works from any container on the shared `crewship-agents`
  bridge until then. Using it from another container first needs a separate
  token leak, such as code execution as UID 1002 or root in a crew
  container. Rotating the internal token revokes every crew token.

## Policy

- Before dialling, the relay re-checks the host against the policy the
  crew's running sidecar was settled with: the same `SidecarAllowlist`
  (provider defaults plus the crew's settled domains, including its
  credentials' endpoint hosts and MCP hosts) and the same free mode.
- The orchestrator records that policy each time it starts or reuses a
  crew's sidecar, and the server keeps it on the data volume
  (`egress-relay/sidecar-policy/<crew>.json`), so it survives a server
  restart while the sidecar keeps running. Only when no record exists (data
  volume lost) does the relay fall back to the crew's stored policy
  (`egresspolicy.Check`), until the crew's next run.
- Private addresses follow the same rule as the sidecar (from the settled
  policy, or the stored one as above). They are allowed in
  free mode, or with the crew's private-endpoint opt-in when the instance sets
  `CREWSHIP_ALLOW_PRIVATE_ENDPOINTS`. Otherwise they are refused. Ports follow
  the sidecar too: any valid port.
- Whatever the policy, the relay never dials loopback, link-local or
  hard-blocked ranges, cloud metadata (`169.254.169.254`, `fd00:ec2::254`), or
  any subnet on the server's own interfaces (the socket proxy's network, the
  crew bridge, the outbound network). The subnets are read when each tunnel is
  dialled.
- The relay resolves the target once, checks every address it got, and
  dials them in order until one answers. It never resolves again, so a
  rebind cannot swap in an unchecked address.
- Free mode reaches what the sidecar reached before the relay existed: the
  Docker host through its bridge gateway (`docker0`, for example
  `172.17.0.1`) and hosts on the LAN, because free mode allows private
  addresses. Only the server's own networks, loopback and metadata stay
  closed. Use restricted mode for a crew that must not reach the LAN.

## Limits

- At most 64 open tunnels per crew, 256 per workspace and 4096 in total.
  Past any of them the relay answers 503. The last 512 slots of the total
  are kept for model provider hosts, so a run can still reach its model
  when other traffic has filled the rest.
- Each tunnel holds two file descriptors. If the server's open file limit
  is below four times the total, the total is lowered to a quarter of the
  limit (and the reserve to an eighth of that), with a warning at start.
  The Go runtime raises the soft limit to the hard limit, which Docker sets
  high, so the default normally stands.
- A tunnel closes after 10 minutes with no byte in either direction, and
  after 12 hours in any case.

## Revocation

- Every minute an open tunnel re-checks its crew and the settled policy.
  It closes when the crew was deleted (`crew_gone`), or when the settled
  policy no longer allows the host or, for a private destination, private
  addresses (`policy_revoked`). A lookup that fails (for example a locked
  database) keeps the tunnel; the next recheck or the 12-hour lifetime
  decides.
- The settled policy changes only when the orchestrator settles the crew's
  sidecar again, exactly when the sidecar itself changes what it allows.
  A policy saved in the database does not close tunnels by itself.
- Saving a crew's network policy (PATCH) is applied once the crew is idle
  (`pending_idle` until then):
  - A widened policy re-settles the running sidecar. The relay follows at
    that moment.
  - A narrowed policy stops the crew's runtime instead. Its tunnels end with
    the container, or at the 10-minute idle limit if the server sees no
    close. The new policy is settled on the next start.
- While a crew is busy, a saved change waits, and the running sidecar and
  the relay keep the previous policy. This matches the sidecar.

## Known limits

- The provider reserve is shared. Two workspaces holding 256 idle tunnels
  each to a provider host can fill it, until the idle limit closes them.
- The settled policy record of a deleted crew stays on the data volume. It
  is never used, because the crew check refuses the token first.

## Logging

- Refusals (407, 403, 503) log at Warn, at most once a minute per crew, with
  the number suppressed since the last line.
- Each closed tunnel logs at Debug (target, bytes, duration, and whether it
  ended normally, idle, at its lifetime, or by revocation). Each crew gets an
  Info summary at most every five minutes, with tunnels closed, bytes and
  tunnels open.
