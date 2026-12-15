# Security policy

Muninn is a portfolio project and reference implementation, not an operated
service (see the README's [Status](README.md#status)). Security reports are
welcome and are handled on a best-effort basis by a single maintainer, with
no response-time commitment.

## Supported versions

Fixes are made in the latest release only, and are not backported.

| Version | Supported |
|---|---|
| The [latest release](https://github.com/Garoze/Muninn/releases/latest) | Yes |
| Earlier releases and prereleases | No |

## Reporting a vulnerability

Report a suspected vulnerability privately, through GitHub's
[private vulnerability reporting](https://github.com/Garoze/Muninn/security/advisories/new)
(the repository's Security tab, then "Report a vulnerability"). Do not open
a public issue, discussion or pull request for it.

A useful report includes:

- the affected version (chart version or image tag) and the Kubernetes
  version;
- the component: the resolver's gRPC API, the admission webhook, secret
  delivery, the Helm chart, or the release pipeline;
- the steps to reproduce it, and what an attacker gains;
- a proposed fix, if there is one.

## Scope

In scope:

- the code in this repository;
- the Helm chart;
- the container image and chart published to GHCR, including their
  signatures and attestations;
- the workflows that build, sign and publish them.

Out of scope:

- vulnerabilities in dependencies, which belong with the upstream project;
  a pull request that updates the dependency in Muninn is welcome;
- the demonstration fixtures under `config/samples/` and the
  development-mode Vault used by the end-to-end tests.

Two behaviors are documented design decisions rather than vulnerabilities:

- The gRPC API performs no authentication or authorization of its callers:
  network reachability is its only access control, and it serves plaintext
  unless TLS is configured
  ([ADR-0003](docs/adr/0003-no-caller-auth-on-query-api.md)).
- Secret values never pass through Muninn's own process: configuration
  carries only references to them, and the Secrets Store CSI driver mounts
  the values ([ADR-0012](docs/adr/0012-csi-secret-delivery.md)).

A report showing that a secret value can reach the resolver's cache or API,
or that either decision does not hold as documented, is in scope.

## Disclosure

A confirmed vulnerability is fixed in a new release and disclosed in a
GitHub security advisory, which credits the reporter unless they prefer not
to be named.

## Verifying releases

Published images and charts are signed and carry build provenance;
[docs/verification.md](docs/verification.md) describes how to check them
before installing.
