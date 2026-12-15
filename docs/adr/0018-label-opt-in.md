# ADR-0018: Pods opt in to injection through a label

**Status:** Accepted

## Context

The admission webhook injects configuration into Pods that opt in. The
opt-in was an annotation, read by the webhook after the API server had
already sent it the Pod. A webhook registration cannot be scoped by
annotations, so the registration matched every Pod create outside a fixed
set of excluded namespaces.

The webhook's failure policy is Fail, because a Pod that asked for its
configuration should not start without it. Combined with a registration
matching every Pod, an unavailable webhook blocked Pod creation across the
cluster, for workloads that never asked for injection. That included the
Pods of the certificate issuer the webhook's own serving certificate
depends on: a failed installation left the webhook registered with no
running backend, the issuer's Pods could not be recreated, and the webhook
could not recover without them.

## Decision

A Pod opts in with the label `muninn.io/inject: "true"`. The webhook's
registration selects on that label, so the API server sends the webhook
only Pods that carry it. The annotation is no longer read. The namespace
exclusions remain as a second layer.

## Alternatives considered

- **Exclude the certificate issuer's namespace by default.** Rejected: it
  breaks the cycle only where the issuer runs under its conventional
  namespace name, and leaves every other workload's Pod creation dependent
  on the webhook.
- **Default the failure policy to Ignore.** Rejected: it removes the blast
  radius by making injection best-effort, so an opted-in Pod can start
  without its configuration and nothing reports it.
- **Keep the annotation, matched by a CEL match condition the API server
  evaluates before calling the webhook.** This removes the blast radius
  without a breaking change, since a Pod without the annotation never
  reaches the webhook. Rejected: the opt-in stays invisible to label
  queries and selectors; an expression that fails to evaluate under the
  Fail policy rejects the request without calling the webhook, so a
  defect in it reaches every Pod create, the failure mode this decision
  removes; and match conditions are generally available only from
  Kubernetes 1.30. A label selector is also the established form for an
  injection opt-in.
- **Keep accepting the annotation during a transition, rejecting it with an
  admission policy evaluated by the API server.** Rejected: a second
  admission mechanism to maintain and later remove, with no known
  installations to migrate.

## Consequences

A Pod carrying only the annotation is no longer sent to the webhook, and
starts without its configuration. This is a breaking change for any
workload that opted in through the annotation.

Every request the webhook receives is for a Pod that opted in, so a Pod it
cannot decode, or one that arrives before its configuration cache has
synced, is denied rather than admitted without its configuration, as a
failed resolution already was. Admitting those Pods unchanged was only
justified while a denial reached every Pod in the cluster.

An unavailable webhook blocks only the creation of Pods that opted in.
That a Pod without the label is untouched, and that the failure policy
reaches no other Pod, follow from the registration itself, and are
asserted by tests rather than verified by hand.

A Pod create that does not carry the label no longer costs an admission
call.

The opt-in is queryable with an ordinary label selector, which an
annotation is not.
