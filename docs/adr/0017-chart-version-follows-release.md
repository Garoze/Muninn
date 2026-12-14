# ADR-0017: The chart's version follows the release

**Status:** Accepted

## Context

A Helm chart carries two versions: its own, and the version of the
application it deploys. The chart was versioned independently of the
application, so that a change to the chart alone could ship without a new
application version
([ADR-0014](0014-chart-as-single-install-path.md)). Publishing stamped the
application version from the release being published, so that the value
could not go stale.

The two decisions conflict. Every release changes the application version
the chart states, and therefore the chart's content. When nothing in the
chart's source had changed, the chart was republished under a version that
was already published, with a different digest. A published chart version
was therefore mutable, its stated application version named the release
that last republished it rather than the one that first did, and each
republication left the previous signature attached to a digest nothing
referenced.

The chart also deployed a floating image tag by default, so a chart version
did not determine which application it installed.

## Decision

The chart is published under the version of the release that publishes it,
and its application version is the same value. Both are stamped when the
chart is packaged; the chart's source holds placeholders. A chart version is
published once: publication stops before anything is pushed when that
version already exists in the registry.

The chart's default image tag is derived from its application version, so a
chart version deploys the image released alongside it. An explicit tag or
digest overrides the default.

## Alternatives considered

- **Keep an independent chart version, advanced by the release tooling.**
  Rejected: with one release line, the tooling advances the chart version on
  every release, which gives the same result through additional commits.
  Independent chart releases need a second release line with its own
  changelog, and the changelog consolidation and back-merge of the
  two-branch model ([ADR-0016](0016-two-branch-release-model.md)) assume
  one.
- **Keep the independent version, and refuse to overwrite a published one.**
  Rejected as the sole change: it turns the silent overwrite into a failure
  without removing the cause, and every official release would fail, since
  the prerelease before it publishes the same chart version.
- **Stop stamping the application version.** Rejected: a value maintained by
  hand goes stale the first time a release ships without it being updated.

## Consequences

A change to the chart alone ships as a release, with a new image tag built
from unchanged source. The release tooling already cuts a release for any
fix, so this adds no step.

The chart linter's version-increment check no longer applies, since the
chart's source holds no version to increment, and is disabled.

A chart's signature can be pinned to the one release that published it.
Chart versions published before this decision keep their republished
history, and their signatures still need checking against the workflow and
the tag shape.

An install that does not set an image tag follows the chart version, not the
floating tag: moving to a newer application release means upgrading the
chart.

Re-running publication for a tag whose chart is already published fails
before pushing anything, and completing a publication that stopped after its
chart was pushed is a manual step.
