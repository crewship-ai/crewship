# Privacy Policy

You run Crewship on infrastructure you control. The services you connect,
the tools agents can use and the build you install all affect where data
goes. **Prerelease builds can send crash reports before onboarding.**
See [how to opt out before first start](#crash-reporting).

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

## Crash reporting

Crewship can use Sentry to diagnose errors. On a fresh database, reporting
defaults to enabled for development and prerelease builds, including RCs
and nightlies.
Stable builds default to disabled. The server saves the enabled default
even without a destination. Saved settings carry across upgrades, including
an upgrade to stable. A saved enabled value alone does not establish that
a person opted in.

With the full binary and default local database, run the following as the
service user **before first start** or while the server is stopped.

```bash
crewship telemetry off
crewship telemetry status
```

Check that the reported database is the one the service uses and the state
is disabled. For custom paths, see the [telemetry guide](docs/guides/telemetry.mdx#opting-out).
Restart an existing server and reload browser tabs after changing the setting.
The web wizard and `crewship setup` can save a choice after startup.

The server can send reports to its compiled-in Sentry project or a destination
you set with `CREWSHIP_SENTRY_DSN`. This override affects only the Go process.
The browser configuration has a separate build-time destination. When
loaded, it checks the stored setting before initializing. The embedded UI's
default content security policy limits connections to the same origin,
blocking direct reports to external Sentry hosts. Check the actual bundle,
policy and destination when serving the UI another way.

Reports can contain stack traces, error messages, version and platform
information. Browser error handlers can attach a chat turn ID and role.
Go reports use a persistent random installation identifier
that can link events. The receiving service can see network metadata such
as IP addresses. Filters remove selected fields, but free text can still
include personal or confidential data. Review the recipient's access,
retention and processing terms before enabling reports.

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
