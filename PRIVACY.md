# Privacy Policy

Last reviewed on 2026-12-17.

Crewship is self-hosted. You choose where it runs and which services and
accounts it may use. **Crewship sends no usage analytics, product metrics
or automatic crash reports to Unify Technology, s.r.o.** This applies to
development, nightly, beta, release candidate and stable builds.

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

## Storage and credentials

Workspace records, conversations, journal entries and encrypted credentials
are stored on your infrastructure. SQLite files, container volumes, logs and
backups can contain sensitive data. [Credential encryption](docs/security/encryption.mdx)
does not encrypt the entire database. Control access to storage and keys,
and set retention periods for logs and backups.

The sidecar adds supported proxied keys to provider requests. Other modes,
including OAuth, CLI login files and direct keys, can expose credentials
through files or environment variables to processes in the crew. Review
[delivery by credential type](docs/specs/credentials-vault.md#supported-credential-types).
Use dedicated accounts, grant only the access needed and rotate credentials
if exposure is suspected. Agents sharing a crew can access a common
environment. Review file mounts and tool access before sharing data.

## Network activity

- **Models and tools.** Providers can receive prompts, history, retrieved
  memory, code, document contents and tool results. MCP servers, webhooks,
  agents and third-party CLIs can also communicate with external services.
  Review the services you enable, their terms, retention, processing
  locations and the permissions you grant.
- **Updates and downloads.** Startup, doctor and version checks can contact
  GitHub Releases. Set `CREWSHIP_SKIP_UPDATE_CHECK=1` on the relevant
  processes to skip passive checks. Explicit self-update requests still
  contact the release service. Installers, component downloads and container
  builds can access registries and repositories. Those hosts can see IP
  addresses and request metadata.
- **Browser and observability.** Connector logos and embedded pages can load
  external resources. Local [chat events](docs/guides/chat-telemetry.mdx)
  and audit records are separate from crash reporting. Configured
  [OpenTelemetry collectors](docs/guides/tracing.mdx) can receive traces.
  Review any custom sinks and exporters separately.

## Privacy requests

For data held by a self-hosted deployment, contact its operator. For data
you supplied directly to us, including support requests, contact
**Unify Technology, s.r.o.** (IČO 17266637), Korunní 2569/108, Vinohrady,
101 00 Praha 10, Czech Republic, at **info@unify.cz**. The Czech supervisory
authority is Úřad pro ochranu osobních údajů (ÚOOÚ). Report security issues
[privately](SECURITY.md).
