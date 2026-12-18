# Privacy Policy

Last reviewed on 2026-12-17.

Crewship is self-hosted. You choose where it runs and which services and
accounts it may use. **Crewship sends no usage analytics, product metrics
or automatic crash reports to Unify Technology, s.r.o.** This applies to
development, nightly, beta, release candidate and stable builds.

## Where data lives

The server stores workspace records, conversation history, journal entries
and encrypted credentials in SQLite. Work files, memory, logs and backups
can also live in local files and container volumes. Credential encryption
at rest does not encrypt the whole database. Restrict access to the host,
storage, encryption keys, logs and backup copies, and set retention policies
for each. Check what a backup includes before relying on it.

## What providers and tools can receive

You choose the model provider, endpoint and accounts. A request can include
prompts, conversation history, retrieved memories, selected files, source
code and tool results. The provider processes these inputs and the response.
Tools, MCP servers, webhooks and integrations can receive data and act on
the connected account. Even with a local model, tools can contact external
services.

Before granting access, review each service's terms, processing locations,
retention, training policy and subprocessors. Check whether you have
permission to share the data, including other people's information.
Consider where the provider routes requests beyond its first endpoint.

## Credentials and shared environments

For supported proxied API keys, the sidecar adds the key to outbound
provider requests. An agent can still exercise the granted access. OAuth
access tokens, CLI login files, direct API keys and other secrets can be
readable by processes in the crew through files or environment variables.
See the [delivery table](docs/specs/credentials-vault.md#supported-credential-types)
for differences by credential type.

- Use dedicated accounts with the minimum permissions needed. Review each
  agent's tools, file mounts, provider routes and credential grants.
- Agents in one crew share a container and OS user. Group only mutually
  trusted workloads. Separate crews can still share a network. Use separate
  installations and network controls where stronger isolation is required.
- Treat tool output, prompts and logs as potentially sensitive. Filters and
  approval gates cannot guarantee against disclosure. If you suspect exposure,
  revoke access, rotate credentials at the provider and review activity.
  Report suspected product vulnerabilities [privately](SECURITY.md).

## Network activity

| Activity | Destination and controls |
| --- | --- |
| Version information | `crewship version` prints local build information. `crewship version --remote` also contacts the configured Crewship server. |
| Update checks | Startup, `crewship doctor` and the server's version endpoint can check GitHub Releases. GitHub can see the source IP and user agent. Successful checks are cached, normally for 24 hours or one hour for nightly builds. Set `CREWSHIP_SKIP_UPDATE_CHECK=1` on the relevant processes to skip passive checks. Explicit `crewship self-update` bypasses this setting. |
| Installation and runtime downloads | Installers, component downloads, image pulls and crew builds can contact release hosts, registries and package repositories. They can see request metadata and the resources requested. |
| Web content | Connector logos can load from `logos.composio.dev`. An embedded page can contact a site allowed by the operator. Those hosts can see browser requests. |
| Diagnostics | Chat interaction events use a local [buffer](docs/guides/chat-telemetry.mdx) without a built-in network transport. Review any custom sink. [OpenTelemetry tracing](docs/guides/tracing.mdx) can export spans to a configured collector independently of crash reporting. |

These are common paths. Review agent tools, third-party CLIs and network
policy separately if your deployment must operate offline.

## Diagnostics and support

Local diagnostics are available before you enable any reporting. Crewship
counts recovered HTTP panics by product area in server memory until restart.
Instance administrators can preview and save a limited JSON file in
**Admin → Runtime → Diagnostics** or with `crewship diagnostics`. No archive
is kept on the server. You decide whether and with whom to share the file.
Review it first and use a private channel. When you contact us for support,
we receive the information you choose to send.

Optional crash reporting is **off by default**. The host operator must
configure a customer Sentry destination and an administrator must approve
it. Only future recovered server panics can generate reports. A report
contains a fixed code, coarse area, sanitized release, platform, severity,
time and a random per-event reference. The recipient also sees network
metadata such as the source IP. The browser has no Sentry client. Reports
exclude installation identifiers, exception text, stacks and customer
content. Disable with `crewship diagnostics off`. This cannot recall data
already delivered. A historical enabled setting alone does not grant consent.
See [fields and verification](docs/guides/telemetry.mdx).

## Privacy contacts and rights

For data in a self-hosted workspace, contact the organization operating
that installation. For data processed by Unify Technology, s.r.o. as
controller, including reports sent to its project, contact **info@unify.cz**.
The company's registered office is Korunní 2569/108, Vinohrady, 101 00
Praha 10, Czech Republic (Company ID 17266637). See [NOTICE](NOTICE).

Depending on the processing and applicable law, you may request access,
rectification, erasure, restriction or portability, or object to processing.
You may lodge a complaint with the Czech supervisory authority (Úřad pro
ochranu osobních údajů, ÚOOÚ) or your local data protection authority.

## Changes to this policy

This policy is versioned in the repository. Material changes trigger a
[CHANGELOG](CHANGELOG.md) entry and an in-app notice in the next release.
