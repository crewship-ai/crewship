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
  credentials' endpoint hosts and MCP hosts) and the same free mode. A crew
  this server process has not settled yet (a sidecar started before a server
  restart) falls back to the crew's stored policy (`egresspolicy.Check`)
  until its next run settles it.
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
- The relay resolves the target once and dials the address it checked.

## Limits

- At most 64 open tunnels per crew and 1024 in total. Past either limit the
  relay answers 503.
- A tunnel closes after 10 minutes with no byte in either direction, and
  after 12 hours in any case.

## Logging

- Refusals (407, 403, 503) log at Warn, at most once a minute per crew, with
  the number suppressed since the last line.
- Each closed tunnel logs at Debug (target, bytes, duration, and whether it
  ended normally, idle or at its lifetime). Each crew gets an Info summary at
  most every five minutes, with tunnels closed, bytes and tunnels open.
