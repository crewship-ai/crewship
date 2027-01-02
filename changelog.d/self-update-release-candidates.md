- **`crewship self-update` on a release candidate finds the next one again.** It
  looked only at the newest entry on the releases page, which is nearly always a
  nightly build, and ended with `latest release tag "nightly-…" is not valid
  semver`. It now looks for the highest published version among the five highest
  version tags, however many nightly builds came since, and offers a stable
  release too. If none of the five is published, it says so and changes nothing.
  A stable installation is still never offered a release candidate.
  An installation on `v0.1.0-rc.5` does not have this fix yet: see
  [Move to a release candidate](/guides/upgrades#move-to-a-release-candidate).
