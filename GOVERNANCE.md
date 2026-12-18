# Project governance

Crewship is a company-led open-source project developed and maintained by
**Unify Technology, s.r.o.**, a Czech limited liability company
(Company ID: 17266637). Registered company details are in [NOTICE](NOTICE).

## Maintenance and decisions

Unify Technology, s.r.o. sets the roadmap, manages the official brand and
repository, decides which contributions to accept and publishes the official
editions and releases. Contributing does not confer a governance role or an
ownership interest in the company.

Use [CONTRIBUTING.md](CONTRIBUTING.md) for the contribution and review process,
[RELEASING.md](RELEASING.md) for releases, and [SECURITY.md](SECURITY.md) for
private vulnerability reports. Privacy information is in [PRIVACY.md](PRIVACY.md).

## Licensing and attribution

The open-source core is distributed under [Apache License 2.0](LICENSE), which
permits commercial use subject to its terms. Company stewardship does not
replace or add restrictions to that license. A change of project ownership
does not by itself revoke licenses already granted for released versions.

Contributors retain their rights. We accept [core contributions](CONTRIBUTING.md#license-and-contributor-terms)
under Apache-2.0 without a mandatory CLA or DCO sign-off. The reserved
[enterprise directory](ee/README.md) has separate licensing and requires
a signed contributor license agreement before acceptance. Neither stewardship
nor a repository notice transfers copyright. No new agreement applies
retroactively to past contributions.

Third-party code, fonts and artwork retain their own licenses. For
redistribution, see [NOTICE](NOTICE), [third-party notices](THIRD-PARTY-NOTICES.md)
and the [release checklist](RELEASING.md#redistribution-review).

Apache-2.0 section 6 allows customary use of names to describe the origin of
the work and reproduce notices. It grants no general trademark license.
Identify your own distribution clearly and avoid implying endorsement.
For warranty, liability and any additional obligations you offer, see
sections 7–9 of the [license](LICENSE). Applicable law and written
agreements may affect those terms.

## Commercial direction

**Open beta lasts until the first stable 1.0 release, including all release
candidates.** Throughout that period, all officially released Crewship software
features are free to use, including commercially. We will introduce no new
commercial quotas during beta. You cover your infrastructure and any third-party
services you use. Feedback, reviews and testimonials are voluntary.

**Self-hosted Community will remain free under Apache-2.0 after 1.0, including
for commercial use.** Starting with stable 1.0, we may offer optional paid Team
and Enterprise editions with higher capacity, organization-wide management,
enterprise integrations and support. We have set no prices, quotas or launch
date. We will publish terms and explain the impact on upgrades before they
take effect. We will never charge retroactively for beta use.

Operational settings such as concurrency limits still apply. The current
[edition checks](internal/license/enforce.go) do not enforce commercial quotas.
Any future product limits in official builds leave users free to modify and
redistribute Apache-covered code, including those checks, under the license.
Separate terms can apply to enterprise modules. Existing Apache-2.0 grants
remain in effect.
