# Security Policy

## Supported versions

During open beta we support `main` and the most recent published versioned
release, including a beta or release candidate. We publish fixes in a **new
version** and identify affected versions and upgrade steps in the advisory.
Older releases receive no backports. Nightlies are test builds outside this
support window. For a nightly finding, include the exact build and commit.

We use [GitHub Security Advisories](https://github.com/crewship-ai/crewship/security/advisories)
to coordinate disclosure. Subscribe to the repository's "Security alerts"
notification setting to be told when one is published.

## Reporting a vulnerability

Please do **not** open a public GitHub issue for security problems.

Preferred channel: open a private vulnerability report via
[GitHub Security Advisories](https://github.com/crewship-ai/crewship/security/advisories/new).
This gives both sides a private discussion thread tied to the repo.

You can also contact **info@unify.cz** to arrange a private exchange.
Keep credentials, personal data and unredacted logs out of the report.

Either way, include:

- A description of the issue and its impact.
- Steps to reproduce — a minimal proof-of-concept is ideal.
- The affected version / commit SHA.
- Any suggested fix or mitigation.

We aim to acknowledge reports within **3 business days**, give an initial
assessment within **7 days** and propose a fix or coordinated disclosure
plan for confirmed issues within **30 days**. If we expect a delay, we
will share a revised timeline privately.

## Scope

In scope:

- The `crewship start` server (`cmd/crewship/`)
- The crew-side sidecar (`cmd/crewship-sidecar/`)
- The web UI shipped from this repo (`app/`, `components/`)
- The credential vault and Keeper gatekeeper (`internal/keeper/`,
  encryption code in `internal/encryption/`)
- The IPC layer (Crewship Unix socket, X-Internal-Token auth)

Out of scope:

- Vulnerabilities in third-party LLM providers we connect to.
- Issues that require physical access or root on the host running
  Crewship.
- Findings in user-supplied skills / tool definitions — those are the
  responsibility of the skill author. (Sandboxing concerns at the
  Crewship layer are in scope.)

## What you can expect from us

- Acknowledgement of your report.
- A point of contact for the duration of triage.
- Credit in release notes (if you want it) when the fix lands.
- A clear timeline if the fix takes longer than 30 days.

We don't currently run a paid bug bounty.
