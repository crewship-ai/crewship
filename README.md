<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/banner-dusk.png" />
    <img src="docs/assets/readme/banner-day.png" width="100%" alt="Crewship: All hands on your deck. A sailing ship with its crew heads for an island with a lighthouse." />
  </picture>
</p>

<h1 align="center">Build a team of AI agents. Keep what they learn.</h1>

<p align="center">
  Crewship is an open-source, self-hosted platform where people and AI agents
  work together. Start with one assistant in chat. Bring in teammates, give
  agents recurring work, and keep their memory, files and work history on
  your own infrastructure.
</p>

<p align="center">
  <a href="#quickstart"><strong>Quickstart</strong></a> ·
  <a href="https://crewship.ai">Website</a> ·
  <a href="docs/README.md">Documentation</a> ·
  <a href="docs/features.mdx">Features and status</a> ·
  <a href="https://github.com/crewship-ai/crewship/discussions">Discussions</a>
</p>

<p align="center">
  <a href="https://github.com/crewship-ai/crewship/actions/workflows/ci.yml"><img src="https://github.com/crewship-ai/crewship/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI" /></a>
  <a href="https://github.com/crewship-ai/crewship/actions/workflows/security.yml"><img src="https://github.com/crewship-ai/crewship/actions/workflows/security.yml/badge.svg?branch=main" alt="Security" /></a>
  <a href="https://github.com/crewship-ai/crewship/blob/main/LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-blue.svg" alt="License" /></a>
  <a href="https://golang.org/doc/devel/release.html"><img src="https://img.shields.io/badge/go-1.26-00ADD8.svg?logo=go" alt="Go 1.26" /></a>
</p>

> **Open beta.** All official software features are free for commercial and
> personal use through the release candidates, until the first stable 1.0.
> Self-hosted Community will stay free after 1.0. [License and editions](#license)

<!-- DEMO: replace with an animated GIF (VHS) or a YouTube thumbnail once recorded, e.g.
<p align="center"><a href="https://youtube.com/@crewshipai"><img src="docs/assets/demo.gif" alt="Crewship demo" width="760" /></a></p>
-->

## Quickstart

```bash
# macOS / Linux. Replace the example tag with the release you want.
curl -fsSL https://raw.githubusercontent.com/crewship-ai/crewship/main/scripts/install.sh | CREWSHIP_VERSION=v0.1.0-rc.5 bash
crewship doctor                         # checks container runtime, ports, deps
crewship start                          # boots the daemon on :8080
open http://localhost:8080              # first-run wizard (Claude Code)
```

You need a container runtime: Docker, Podman, Colima, OrbStack or Apple
Containers. `crewship doctor` finds it, tells you what is missing and names
the known gaps of that runtime. The first-run wizard requires Claude Code and
a CLI token from `claude setup-token`. Want demo data to explore?
Run `crewship seed`. Server panic reporting is off on every build; see
[local diagnostics](docs/guides/telemetry.mdx).

[Installation guide](docs/guides/install.mdx) (Homebrew, Docker Compose,
air-gapped) · [Quickstart with the CLI](docs/quickstart.mdx) ·
[Install a ready-made crew](docs/cli/recipe.mdx)

## From your own workflow to the whole company

You already have an AI workflow that works. Every Friday your assistant drafts
the marketing report. Then you go on vacation. Who runs it next Friday? Who
checks it? Where does sales find it?

| Step | What happens in Crewship |
|---|---|
| **Ask** | You write to your agent in chat. It works in its own Linux workspace with your files and tools. |
| **Remember** | With memory turned on, it keeps your format, sources and past decisions on your server, across sessions and model changes. |
| **Repeat** | You turn it into a routine: every Friday at 3 PM. |
| **Own** | The report becomes an issue with a person and an agent assigned. |
| **Check** | The routine waits for a teammate to sign off before the report goes out. |
| **Share** | The finished report lands in Artifacts, where sales can open it. `beta` |

Then do the same for the next team. Each department gets a crew: a lead agent,
specialists, a shared workspace and the people who review its work.

## Features

Features marked `beta` work but may still change. Every feature and its
current limits are listed in [Features and status](docs/features.mdx).

### Your workspace

- **Chat**: your own AI assistant at work, with conversations you can pick up later. [Guide](docs/guides/chat-sessions.mdx)
- **Inbox**: messages, mentions and events that need your attention, in one place. [Guide](docs/guides/inbox.mdx)
- **Issues**: projects, milestones and triage rules for work shared by people and agents. @mention an agent to put it to work. [Guide](docs/guides/issue-mentions.mdx)
- **Routines**: workflows on a schedule, from a signed webhook or from a slash command in chat, with human checkpoints. [Guide](docs/guides/routines.mdx)
- **Activity**: a live feed of what your agents are doing and why. [Guide](docs/guides/activity.mdx)
- **Artifacts** `beta`: dashboards, documents and apps your agents create and your team reviews. [Guide](docs/guides/artifacts.mdx)

### Your AI team

- **Agents**: assistants with their own role, instructions, tools and credentials. [Guide](docs/guides/cli-adapters.mdx)
- **Memory**: change models, keep what your agents learn. Turn it on per agent; it is plain markdown on your server, private per agent or shared per crew. [Guide](docs/guides/agent-memory.mdx)
- **Crews**: a lead plans the work and delegates to specialists, including ones hired for a single job. [Guide](docs/guides/orchestration.mdx)
- **Dev containers**: one Linux container per crew, where agents install tools, keep files and run services. [Guide](docs/guides/devcontainers.mdx)
- **Skills**: `SKILL.md` playbooks that teach agents how your company works. [Guide](docs/guides/skills.mdx)
- **AI providers** `beta`: Claude Code, Codex CLI or OpenCode per agent; OpenCode can use a local model through Ollama. [Guide](docs/guides/multi-provider-llm.mdx)

### Your infrastructure and control

- **Integrations** `beta`: connect agents to your tools through MCP and Composio. [Guide](docs/guides/integrations.mdx)
- **Vault** `beta`: encrypted credentials; for proxied API keys the agent never sees the key. [Guide](docs/guides/credentials.mdx)
- **Permissions**: OWNER, ADMIN, MANAGER, MEMBER and VIEWER, enforced on every route. [Guide](docs/guides/auth.mdx)
- **Approvals** `beta`: a person signs off on starting a run or completing a task. [Guide](docs/guides/harbormaster.mdx)
- **Audit journal**: an append-only, signed record of every model call, tool use and decision. [Guide](docs/guides/crew-journal.mdx)
- **Self-hosting**: one binary with the UI built in, SQLite and encrypted backups. [Guide](docs/guides/backup.mdx)

Every API resource has a matching `crewship` command, so anything you can do
in the UI you can script. [CLI overview](docs/cli/overview.mdx)

## Why Crewship

**Memory outlives the model.** An agent learns your work and your decisions.
Move it to another provider and it keeps what it knew. The model is compute
you rent. The memory is the asset.

**You host the work.** You control the database, workspace files and backups.
Models and tools you connect receive prompts, code and results, so review
[data flows and access](PRIVACY.md) before connecting an account.

**The bet.** Local models get good enough that routine work stops needing the
strongest one. Then the frontier model is something you reach for on purpose,
and what matters is what surrounds it: the memory, the environment, the
permissions and the record. [Philosophy](docs/philosophy.mdx)

## What's ready

Big concept, one person, **pre-1.0**. Claude Code is the production-tested
runtime and the only one that completes the web wizard; Codex CLI and OpenCode
are labelled experimental. Crewship runs on one host with SQLite today, and
APIs may change between minor versions, so pin a tag for production.
[Features and status](docs/features.mdx) lists what is finished.

Found a beta-blocker? [Open an issue](https://github.com/crewship-ai/crewship/issues/new/choose).
The `beta-blocker` label gets priority triage.

## Security

**The trust boundary is the crew.** Agents in one crew share a container and
can read each other's files, environment variables and tokens. Put only agents
you would trust with the same secrets in the same crew.

Crews are isolated from the host, but every crew joins one Docker network, so
treat one instance as one network trust domain. Outbound traffic goes through
a domain allowlist for clients that honour `HTTP_PROXY`; it is a guardrail,
not network-level containment. [Threat model](docs/security/threat-model.mdx) ·
[Report a vulnerability](SECURITY.md)

## Contributing

PRs welcome. See [CONTRIBUTING.md](CONTRIBUTING.md) for the workflow, local
development and commit conventions, and open an issue first to discuss larger
changes. Architecture and stack: [architecture](docs/architecture.mdx) ·
[repository layout](docs/development/repository-layout.md). Community conduct:
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).

## Community

[Discussions](https://github.com/crewship-ai/crewship/discussions) ·
[Reddit](https://reddit.com/r/Crewship) ·
Discord (invite on [crewship.ai](https://crewship.ai)) ·
[X](https://twitter.com/crewshipai) ·
[Bluesky](https://bsky.app/profile/crewship.ai) ·
[YouTube](https://youtube.com/@crewshipai)

## License

The [Apache-2.0 core](LICENSE) permits commercial use, modification and
redistribution under its terms. Third-party components retain their
[own licenses](THIRD-PARTY-NOTICES.md). Future [enterprise modules](ee/README.md)
will have separate terms.

Until the first stable 1.0 release, including all release candidates, all
official Crewship software features are free to use, including commercially.
There will be no new commercial quotas during beta and no retroactive fees
for beta use. You pay for your infrastructure and third-party services.
Feedback is voluntary.

Self-hosted **Community will remain free under Apache-2.0 after 1.0**,
including for commercial work. Starting with stable 1.0, we may offer
optional paid Team and Enterprise editions. We have set no prices, quotas
or launch date. We will [publish terms and explain upgrade impacts](GOVERNANCE.md#commercial-direction)
before they take effect. Existing Apache-2.0 grants remain in effect.

Copyright 2025-2026 Unify Technology, s.r.o.

Crewship is developed and maintained by **Unify Technology, s.r.o.**, a Czech
company (Company ID: 17266637). See [project governance](GOVERNANCE.md) for
maintenance responsibilities and licensing scope, and [NOTICE](NOTICE) for
company identification and third-party attributions.
