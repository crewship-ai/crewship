# Releasing Crewship

Internal runbook for cutting a release. The pipeline is fully automated —
this document explains *what* the steps do, *what* to check, and *how*
to recover when something goes wrong.

## Versioning

Crewship uses [Semantic Versioning](https://semver.org/). Pre-1.0
releases (`0.x.y`) treat **minor bumps as the breaking-change boundary**;
patch releases are backwards-compatible fixes only.

Pre-release suffixes follow semver: `-beta.1`, `-beta.2`, `-rc.1`. The
goreleaser config has `prerelease: auto`, so a tag with a suffix lands
as a GitHub pre-release; a clean `vX.Y.Z` tag becomes a stable release.

## Pre-flight checklist

Before tagging, verify:

- [ ] `main` is green: `go test ./... -count=1 && go vet ./...` and
      `pnpm lint && pnpm build && pnpm test --run`.
- [ ] `gofmt -l internal/ cmd/` is empty for files touched in the
      release window.
- [ ] Fragments are collected: on a release-prep branch run
      `python3 scripts/changelog-collect.py` (`--dry-run` first to preview).
      It moves every `changelog.d/<number>-<slug>.md` to the top of
      `## [Unreleased]`, highest number first, and deletes the fragment
      files; it refuses, changing nothing, on an empty fragment or a missing
      heading. If it stops partway (crash, kill, full disk), just rerun it:
      it records what it collects in `CHANGELOG.md.collect-journal`,
      installs `CHANGELOG.md` durably before deleting any fragment, and the
      rerun finishes from that journal, so no note is lost or added twice.
      If you edited `CHANGELOG.md` in between, it refuses and says what to
      check. Commit the result with
      the version bump below. Fragments
      merged after that commit wait for the next release.
- [ ] `CHANGELOG.md` has a populated `## [X.Y.Z]` section under
      `## [Unreleased]`. Move the entries down, leave `## [Unreleased]`
      empty; `changelog.d/` holds only its `README.md`.
- [ ] `package.json` `version` matches the target tag (without the `v`
      prefix; `0.1.0-beta.1` for tag `v0.1.0-beta.1`).
- [ ] No unresolved major review findings on the release PR; follow [Review before merge](CONTRIBUTING.md#review-before-merge).
- [ ] Review the [beta commitments](GOVERNANCE.md#commercial-direction),
      [redistribution checklist](#redistribution-review) and [reporting
      destinations](#telemetry-crash-reporting--sentry-setup) for this candidate.
      Confirm release notes and any required in-app privacy notice.
- [ ] Goreleaser dry-run passes:
      `goreleaser release --parallelism 2 --snapshot --clean --skip=publish,sign,sbom,homebrew`.
- [ ] The `release` branch is at most a few commits behind `main`
      (`git log --oneline origin/release..origin/main`). The dogfood
      prod VM tracks `release` and a stale branch means you ship from
      old code.

## Execution-authority rollout (#3068)

Before upgrading **each** stage or production instance to the Issue-operation
authority contract, run the new release's read-only doctor against that exact
instance's existing database. A report from a development or demo database is
not evidence for another target. The production owner performs the production
audit and rollout; development agents must not access production.

```bash
DATABASE_URL='file:/absolute/path/to/target/crewship.db' crewship doctor execution-origins --json
```

Review the blocked and uncertain records with the operator before deployment;
the report inventories possible impact, does not authorize work, and does not
certify an upgrade. Unknown legacy queued work requires fresh authenticated
admission. Retain the report privately with the target identity and release SHA.

After deploying the matching backend and sidecar artifacts, recycle each
affected crew's retained container to refresh its bind-mounted sidecar and
credentials. Coordinate a safe idle window first: account for running and
queued work and prevent new dispatch during that window. The command removes
the runtime container; it is not a graceful drain and must not interrupt active
work. Select the target server/workspace in the authenticated CLI, then run:

```bash
crewship crew restart-agents <slug-or-id>
```

The next agent execution recreates the container. Verify an authorized Issue
write before declaring the new authority guarantees active. After a restore,
web-origin recurring templates pause at their next firing until reviewed and
saved/re-enabled in a fresh full authenticated session; see
[restore authorization](docs/guides/backup.mdx#restore).

## Shared dev release build profile

`.env.production` is the single build profile and starts with
`CREWSHIP_BUILD_PROFILE`. On main it is `main`: every experimental artifact
surface is off and the Artifacts nav opens `/pages`. A shared dev release
(a `demo/release-*` branch with a draft PR for CI) changes only this file: set
`CREWSHIP_BUILD_PROFILE=release` and turn on the flags listed in
`RELEASE_FLAGS` in `e2e/build-profile.ts`; the sharing mock stays off.

The profile separates three things that must not be read as one:

| Surface | Production default (`main`) | Shared dev release | Accepted |
|---|---|---|---|
| Artifacts library (which also moves old Pages addresses to `/artifacts/<id>`), chat artifact context and projects, Craft lease, Design | off | on (`RELEASE_FLAGS`) | only on the exact release SHA whose `VALIDACE` records milestones A and B |
| Dashboard (milestone C) | off | off (`UNACCEPTED_FLAGS`) | no |
| Slides and Design System (milestone D) | off | off (`UNACCEPTED_FLAGS`) | no |

A surface moves into `RELEASE_FLAGS` after its milestone is accepted, not to make
it reachable for a demo; the unit test fails if a flag is listed in both, or if
either profile turns on an unaccepted flag. This table covers the build-time
`NEXT_PUBLIC_*` flags. Server-side flags (`crewship feature-flag`, environment
`CREWSHIP_*`) live with each environment and are verified on the deployed slot.

The feature-flag unit tests and the phone browser contract read the profile and
check either build, so CI of the exact release SHA is green without skipping
tests. Anything bound for main (a push to main or a merge-queue ref) must carry
the `main` profile; `lib/__tests__/feature-flags.test.ts` fails otherwise.

## Cutting the tag

```bash
# 1. Confirm you're on main and synced
git checkout main
git pull --ff-only origin main

# 2. Tag (signed if you have GPG configured, plain otherwise)
git tag -a v0.1.0-beta.1 -m "v0.1.0-beta.1: first public beta"
git push origin v0.1.0-beta.1
```

The push triggers `.github/workflows/release.yml`. The tagged commit must
have successful CI, Security and CodeQL main-push runs and belong to main's
history. The workflow builds a multi-platform image candidate, scans it,
boots both platforms and signs its digest. It then builds the final binary
assets once with GoReleaser publishing disabled, verifies checksums and
signatures are present, scans the artifacts and boots the Linux archive.

Only these verified assets are uploaded to a draft GitHub Release, which is
published after upload completes. Image aliases and the atomic stable
Homebrew update follow publication. Homebrew has a separate retryable job.
Package signing credentials are required; a missing key stops publication.
See [the CI/CD runbook](docs/runbooks/ci-cd-implementation-2026-09-11.md)
for exact identity checks and rollout requirements.

## Redistribution review

Review the exact files being distributed, including commercial bundles.
Record the commit, tag, platform, artifact hashes and image digests. A
matching manifest proves file integrity only. It cannot establish complete
coverage, source availability or permission to redistribute.

- [ ] Compare archives, DEB, RPM and each final image against their SBOMs,
      [NOTICE](NOTICE), [third-party notices](THIRD-PARTY-NOTICES.md) and
      shipped Go and frontend manifests. Check the actual embedded UI,
      companion binaries, base packages, third-party tools and any separately
      downloaded components. Distinguish build inputs from shipped files.
      Reconcile aliases, missing texts and every `EXCEPTION-NOTICE`.
- [ ] Record the selected license for each alternative, satisfy cumulative
      requirements and retain copyright and attribution notices. Follow
      [Apache-2.0 §4](LICENSE) for license copies, notices and marking changes.
      Verify that any additional terms preserve downstream rights.
- [ ] Check the Rust and native inventories in [Mooring](mooring/licenses/inventory.json)
      and [WordCraft](tools/wordcraft-mooring-native/license-inventory.json)
      against the bundled versions, patches and actual license texts.
      Review fonts, icons and avatar artwork separately. Retain the
      [OFL texts](https://openfontlicense.org/open-font-license-official-text/)
      and copyright notices with the fonts. Check reserved names when
      modifying fonts and keep the separate [Go Regular notice](public/fonts/go-regular/LICENSE.txt).
- [ ] For shipped [MPL-2.0](https://www.mozilla.org/en-US/MPL/2.0/) code,
      including covered modifications, preserve notices and tell recipients
      how to obtain the corresponding covered source under MPL terms.
      Check Lightning CSS and the license selected for DOMPurify.
- [ ] If shipping libvips, check corresponding source, notices, license
      copies, modification and relinking rights and installation information
      where required. For combined works, verify the applicable
      [LGPL-3.0 §4](https://spdx.org/licenses/LGPL-3.0-only.html) mechanism.
      A replaceable build dependency alone does not establish runtime
      replaceability.
- [ ] Inspect the restricted native image for the modified bubblewrap package
      and its [build recipe](cmd/crewship-restricted-native-runner/Dockerfile).
      Check LGPL-2.0-or-later notices, dated changes and that
      `/usr/share/doc/bubblewrap/crewship-source.tar.xz` contains the matching
      patched source, header, Debian packaging and build instructions.
      Verify the archive against the installed package before redistribution.

Resolve missing evidence with the applicable rights holders and legal
reviewers before distributing affected components. The Go notice generator
writes the whole file and omits manually maintained sections. Preserve those
sections and review the diff before accepting regenerated output.

## After the release lands

- [ ] Install the binary from the release artifact and run
      `crewship version` — confirm the tag, commit SHA, and build date
      look right.
- [ ] Compare the pinned installer, published archive and image with the
      same candidate tag, commit and digests. For stable releases also
      check GitHub's latest endpoint and both Homebrew formulas, including
      their archive hashes. For a beta or RC confirm that stable aliases
      did not move. Document any lag or unavailable channel.
- [ ] Promote the GitHub Release notes (auto-generated from the
      changelog block + commit history) — re-edit if anything reads
      poorly.
- [ ] Bump `## [Unreleased]` in `CHANGELOG.md` to the next planned
      version's heading, push the change.
- [ ] Sync `release` branch from `main` so the dogfood prod VM rolls
      forward: `git push origin main:release`.
- [ ] Announce: short post in the discussion forum + Discord/community
      channel; mention any breaking changes prominently.

## Recovery

**Wrong tag, commit or published asset.** Never move, delete or reuse a
published tag or replace its artifacts. Identify affected versions, state
the impact and publish a new version from a corrected, verified commit.
Give users upgrade instructions, including any backup or migration steps.
Coordinate security disclosures under [SECURITY.md](SECURITY.md).

**Interrupted build.** Check the release, assets and digests before retrying.
Retry an unpublished step only if it preserves published artifacts. Treat a
change in contents as a new version.

**Homebrew formula push fails (403 / permissions).** Check that the
`HOMEBREW_TAP_TOKEN` repo secret has not expired. The workflow publishes
both stable formulas together. Retry that job with the verified release
inputs and confirm the resulting URLs and hashes.

**Binary fails to start.** Check the target OS and architecture, archive
contents, platform signing status and checksums. Direct users to the
[installation guide](docs/guides/install.mdx) and collect a redacted
error report if the verified binary still fails.

## Hotfix workflow

When a P0 / data-loss bug lands in a released version, ship a patch
without waiting for the next planned release.

Land the smallest safe change through review and the merge queue. Choose
a corrected commit on `main` with the required successful main-push checks.
Review the full delta from the affected release, including any migrations.
Cut a new version following [the tag procedure](#cutting-the-tag).

Criteria for a hotfix (otherwise wait for the next regular release):

- Data loss, data corruption, or silent data divergence.
- Auth/authorisation bypass.
- Security vulnerability (CVE-grade or equivalent).
- Server fails to start on a version's own DB after a clean install.

If the hotfix needs a correction, publish another new version and update
the upgrade guidance.

## Distribution channels

| Channel | How to select it | What to check |
| --- | --- | --- |
| Stable | Clean `vX.Y.Z` release | Only stable tags update the Homebrew formulas and image aliases `:vX.Y` and `:latest`. The unpinned installer queries GitHub's latest stable release and can fail if none exists. |
| Beta or RC | Exact prerelease tag | Use the [pinned installer](docs/guides/install.mdx#pinning-a-version), release archive or matching versioned image. An existing tap formula can lag behind. |
| Nightly | Exact `nightly-YYYYMMDD-rN` prerelease | Test builds from main. The installer requires cosign for these tags. See the [security support policy](SECURITY.md#supported-versions). |

Check [image promotion](scripts/ci/release-image-tags.sh) and
[Homebrew publication](scripts/ci/publish-homebrew.py) against the release
workflow before announcing availability.

## Migration safety

Migrations are the highest-risk part of every release — they touch
production data and a bad one is hard to undo. Guardrails:

1. **`migration-lint` CI workflow** runs on every PR touching
   `internal/database/migrate.go`. Enforces append-only ordering
   (versions strictly increase, no rename of a version already in
   `main`). The Go test counterpart (`migrate_lint_test.go`) catches
   the same class of mistake locally.

2. **Auto-snapshot before apply** — `database.SnapshotBeforeMigrate`
   takes a `VACUUM INTO` copy of the live DB as
   `<dbpath>.pre-migrate-vN-to-vM-<UTC>.bak` whenever any migration is
   pending. Last 10 snapshots are retained per database; opt out with
   `CREWSHIP_SKIP_MIGRATION_BACKUP=1`.

3. **Forward-only schema changes**. Never `DROP COLUMN` in the same
   release that stops reading it: ship "stop reading" in vX, then
   `DROP COLUMN` in vX+1. The previous-release client must remain
   compatible with the next-release schema for at least one minor
   bump.

4. **Restore-from-backup tests** in `internal/backup/` exercise the
   `restoreBackfill` hook chain — when a customer restores an older
   bundle into a newer schema, every migration between source and
   target gets a chance to populate any new columns.

## Telemetry (crash reporting) — Sentry setup

The [telemetry guide](docs/guides/telemetry.mdx) describes defaults,
opt-out and residual risk. Verify the following for the build being shipped.

- **Server.** Release and nightly workflows pass `SENTRY_DSN` for Go. A
  nonempty `CREWSHIP_SENTRY_DSN` overrides that value at runtime. Check
  the endpoint host under the service environment without publishing DSNs.
- **Browser.** The workflows use `SENTRY_DSN_FRONTEND` for
  `NEXT_PUBLIC_SENTRY_DSN` during the frontend build. Check the embedded
  UI independently. The browser configuration reads the stored setting
  from `GET /api/v1/system/telemetry` before initialization. The response
  can be enabled even when Go has no DSN. Verify that the client entry
  loads the configuration. The embedded UI's `connect-src 'self'` blocks
  direct cross-origin reports. Check effective routing and browser
  policy before claiming delivery. Node and Edge configurations use the
  frontend DSN without that browser check.
- **Defaults.** Verify a fresh prerelease, fresh stable install and upgrade
  with an existing setting. Prerelease and development builds save an
  enabled default before onboarding. Stable builds default off only in the
  absence of a stored value. Test pre-start opt-out with the full binary
  against the service database, then check the server and a fresh page load.
- **Destinations.** With synthetic data, verify the actual recipients,
  client filters, server-side scrubbing, retention and access controls.
  Check error and breadcrumb text for unintended content. Review controller
  roles, lawful basis, processors and transfers with counsel and reconcile
  [PRIVACY.md](PRIVACY.md) with the resulting configuration.

## Branch protection

Changes to `main` go through a pull request and the merge queue. Follow
[Review before merge](CONTRIBUTING.md#review-before-merge),
[Review scaled by risk](CONTRIBUTING.md#review-scaled-by-risk) and
[Merge through the queue](CONTRIBUTING.md#merge-through-the-queue) for the
required aggregate checks, review evidence and exact-head submission procedure.
A formal approval count or a green PR run does not replace that procedure or
the queue's checks.

See the [CI/CD runbook](docs/runbooks/ci-cd-implementation-2026-09-11.md) for
exact-SHA release verification and the authorized repository-policy workflow.
When auditing live protection, inspect the branch's
[effective rules](https://docs.github.com/en/rest/repos/rules#get-rules-for-a-branch).
A missing classic branch-protection API response alone does not mean `main`
is unprotected: rulesets also enforce branch policy.

## Cadence

Target cadence in pre-1.0:

- **Beta minor (`v0.x.0-beta.1`)** — every 4–6 weeks while the API
  surface is still moving.
- **Beta patch (`v0.x.y-beta.N`)** — within 1 week of finding a P0/P1.
- **RC (`v0.x.0-rc.1`)** — once no open P0/P1 for 7 days.
- **Stable (`v0.x.0`)** — promote RC after 7-day soak.

## Stability tiers (per-feature, in addition to the version)

Inside a release, every documentation page carries one of five labels. The
label is stored as `stability` frontmatter and rendered beside the page title
through Mintlify's `tag` metadata:

- **stable** — frozen surface; only backwards-compatible changes in
  patches.
- **early** — available and supported, but the contract may shift in minor
  releases.
- **experimental** — research preview; do not build production
  workflows on it.
- **deprecated** — still available for compatibility, with a documented
  replacement and removal path.
- **roadmap** — planned or documented for orientation, but not part of the
  shipped product contract.

`early` replaces the former per-feature label `beta`; `beta` remains a valid
SemVer release-channel name, but is not a feature-stability label. The Crew
Journal, Paymaster, Lookout, Harbormaster, and Backup ship as **stable** in
v0.1.0-beta.1. Episodic memory and Consolidate ship as **experimental**
(packages exist, auto-wiring lands in v0.2). The full matrix and the policy for
pages that cover more than one feature are in
[docs/production-checklist.mdx](docs/production-checklist.mdx#stability-matrix).
