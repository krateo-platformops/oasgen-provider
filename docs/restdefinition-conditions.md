---
type: API
title: RestDefinition conditions
description: The one condition type oasgen-provider declares itself on a RestDefinition (ExistenceAnswerable, with two reasons), what it predicts about how rest-dynamic-controller treats a stuck create or a delete, why that prediction can be trusted, what has and has not been measured on a cluster, and which conditions on a RestDefinition are not ours.
resource: oci://ghcr.io/krateo-platformops/charts/oasgen-provider
tags: [kog, conditions, restdefinition, existence, reference]
timestamp: 2026-11-30T00:00:00Z
---

# RestDefinition conditions

Every condition type `oasgen-provider` declares on a `RestDefinition`, with its wire values, what each
means for the kind it describes, and what it predicts about the generated kind's runtime behaviour.
The generated kind's own conditions (`rest-dynamic-controller`'s) are in
[rdc-ready-reasons](./rdc-ready-reasons.md).

**Provenance, stated once.** The scope enumeration, the reconcile-branch map and the shared-fixture
pinning below are **code-derived**: read from this repository at `origin/main` and from
`unstructured-runtime` v1.38.1 (the version `go/rest-dynamic-controller/go.mod` pins). The cluster
measurements are **a consumer fleet's** (`github-provider-kog`, on 1.4.0), attributed as such, and are
not this repository's own test results.

## What this controller declares

`oasgen-provider` declares **exactly one** condition type of its own, with two reasons. Measured by
enumerating every `rtv1.ConditionType = "..."` and `rtv1.ConditionReason = "..."` constant in the
non-test `.go` files under `go/oasgen-provider`:

| condition | reason | status | meaning for the kind | expected to clear |
|---|---|---|---|---|
| ExistenceAnswerable | `ExistenceAnswerable` | True | the kind can read whether its external resource exists, so a lost create response is recoverable | `steady` |
| ExistenceAnswerable | `ExistenceUnanswerable` | False | the get path needs a server-assigned identifier mapped from `status.*`, and the kind declares no findby, so existence cannot be read before status exists | `never`, without a document change: declare a findby verb, or source the parameter from spec |

Declared in `go/oasgen-provider/internal/controllers/restdefinition/unanswerable_existence.go`: the
`ExistenceUnanswerable` reason at `:16`, the type at `:43`, the `ExistenceAnswerable` reason at `:184`,
the False condition built at `:157`/`:160` and the True condition at `:176`/`:179`.

**`False` / `ExistenceUnanswerable` is a declaration property, not a failure.** It is expected and
stable for every kind whose OpenAPI document is shaped that way, it does not change with time or load,
and nothing is broken. The name reads like an error; it describes the kind. The RestDefinition is
generated and the kind works; the condition says what would happen if a create's response were ever
lost.

The predicate is deliberately narrow: it fires only where a get-path parameter is **explicitly** mapped
from `status.*` and the same name is not a generated spec property (a parameter that resolves from spec
by name makes the GET answerable). A false negative is possible; a false positive is not by design.

## What it predicts about the reconcile branch

This is the part no single file shows. `ExistenceAnswerable=False` is not only a label: it determines
which branch `rest-dynamic-controller` and `unstructured-runtime` take.

`rest-dynamic-controller` computes the same predicate independently
(`go/rest-dynamic-controller/internal/controllers/unanswerable_existence.go`,
`markIfPermanentlyUnanswerable`) and wraps the existence error with
`ucontroller.ExistenceUnanswerable(...)`. In `unstructured-runtime` v1.38.1,
`pkg/controller/worker.go`, that wrapping selects the branch:

```
:872  if IsExistenceUndetermined(obsErr)   -> escalation call at :878, then returns
:920  if IsExistenceUnanswerable(obsErr)   -> returns at :922 (deleting) / :943 (not deleting)
:947  the create-outcome escalation for the plain, unmarked refusal
```

`Undetermined` and `Unanswerable` are different error classes, so for an unanswerable error **neither
escalation call site is reachable**: `:872` requires `Undetermined`, and `:920` returns before `:947`.
The consequences, all code-derived from that map and then measured as described below:

- **A CR of a kind whose RestDefinition has `ExistenceAnswerable=False` never shows
  `CreateOutcomeUnresolved` or `DeletionWaitsOnCreateOutcome`** (reasons on the CR, written by the
  runtime; `ExistenceAnswerable` is on the RestDefinition), both of which are produced by the
  escalation. The converse is the useful diagnostic: observing either reason on a CR is positive
  evidence that the kind was *answerable*.
- **A stuck create stays at `Ready=False/CreateOutcomeUnknown`** with the permanent message
  ("and never will"), the create-pending marker kept, no create retried and so no duplicate possible.
- **A delete releases the finalizer without calling the handler's Delete**, and the runtime records one
  `ExternalResourceKeptExistenceUnanswerable` Warning event. This is the
  `krateo.io/deletion-policy: orphan` shape, reached without anyone having to annotate.

## Why a reader can trust that prediction

The condition (`oasgen-provider`) and the runtime behaviour (`rest-dynamic-controller`) are computed by
**two independent implementations in two Go modules**: neither imports the other, both live under
`internal/`, and both use the same path-parameter regex `\{([^{}/]+)\}`. The risk is silent drift, and
a comment asking someone to keep them in step would not prevent it. They are **pinned by one shared
fixture**:

```
testdata/unanswerable-existence-cases.json                                  (repo root, 12 cases)
go/oasgen-provider/internal/controllers/restdefinition/shared_unanswerable_table_test.go
go/rest-dynamic-controller/internal/controllers/shared_unanswerable_table_test.go
```

**A single file, with a test in each module asserting its own predicate against every row** -- not two
copies kept in step. The RDC test's comment states the consequence: a change in one module that the
other does not follow turns the *other* module's suite red. So `ExistenceAnswerable` is a contract
between the two halves, enforced by a test, and a reader can read it off a RestDefinition to know which
path a stuck CR will take. (Row count read from the file's `cases` array; the file also carries a
`_comment` array of 28 lines.)

## Measured on a real cluster

Measured by `github-provider-kog` (a consumer fleet; **not this repository's tests**) on **1.4.0**, on
kind, with a positive control. Evidence on the reporting fleet:
`durable/unans140/out-1.4.0-20261130T090019Z`.

```
Label      (control, ExistenceAnswerable=True)  CreateOutcomeUnresolved 1 s after apply,
                                                pendingAge=20m0s bound=15m0s; 1+1 Warning events
Issue      (ExistenceAnswerable=False)
  not deleting  Ready=False/CreateOutcomeUnknown from apply, `and never will` on all 33 phase-1
                snaps across 8 min with the create-pending marker 20-28 min old;
                0 escalation lines, 0 events with either new reason
  deleting      gone within the first 10 s poll, exactly 1
                ExternalResourceKeptExistenceUnanswerable
```

**Without the Label control, two CRs sitting at `CreateOutcomeUnknown` would prove nothing.** A CR
can sit there because the escalation has not fired *yet*, or because its bound is longer than the
observation window. The control is a kind that **does** escalate, given a marker already older than the
bound: it shows the escalation path is live under the same conditions, so its absence on the other kind
is a result rather than a silence. The precondition (the pending marker is the only one of the four
create stamps present, so it is the newest) was checked three times by the reporter. To test this
yourself, run the answerable control first and read what it does.

**One earlier claim is withdrawn, and the mistake is worth keeping.** An earlier statement that the
delete half had been measured was wrong: the run it cited used PullRequest, which is
`ExistenceAnswerable=True`, so its stuck delete took the *escalation* path and reported
`DeletionWaitsOnCreateOutcome`. That reason is produced only by the escalation, so seeing it was
evidence the kind was answerable, not a measurement of an unanswerable one. Nothing in this section
rests on that run.

## The version boundary: when the prediction did not hold

**On 1.4.0 through 1.5.1, `ExistenceAnswerable=False` predicted the branch except while client-info
resolution was failing.** In that window a CR whose RestDefinition had `ExistenceAnswerable=False` could
transiently show `CreateOutcomeUnresolved`, then revert to `CreateOutcomeUnknown` on the next successful pass. The
consumer's third arm (Milestone) escalated on its first pass because the credential Secret was
unreadable, and reverted 169 s later.

The mechanism: in 1.5.1, `Exists` wrapped the error as `ExistenceUnanswerable` at exactly one place
(`exists.go:166`, the not-addressable path), and several returns reached the caller unwrapped before
it. The first of them is the getter call, where the RestDefinition's static spec and the credential are
resolved together, so a Secret error denied the very data that would have answered "never will". Such an
unwrapped error falls through to `:947` and can escalate.

**Fixed on `main`, UNRELEASED as of `1.5.1`.** The fix is `284a422` (issue #1019, PR #1024). At the time
of writing it is on `origin/main` and in **no** release tag: `git tag --contains 284a422` is empty and
`1.5.1` is the latest tag. Until a release carries it, the caveat applies to every released version.
On `main`, the getter-stage error is wrapped when the getter returned a Resource, and a `fail` closure
routes the later builder-stage errors through the same decision (a getter that failed before decoding
the RestDefinition returns no Resource, so there is nothing to decide on and the error stays bare). The
`ExistenceUndetermined` returns are deliberately not routed through it, because a double mark reads as
transient. **When a release containing `284a422` exists, replace this paragraph with the first such
tag.**

## What would be a bug

Seeing `CreateOutcomeUnresolved` or `DeletionWaitsOnCreateOutcome` on a **CR** whose **RestDefinition**
reports `ExistenceAnswerable=False` is **reportable, not expected**, outside the credential window above
(a released version, with the credential Secret unreadable, reverting on a later successful pass). The
two conditions live on different objects: `ExistenceAnswerable` on the RestDefinition, the other two on
the CR. Check first that the RestDefinition's condition really is `False` *at that moment* (see
"Reading it across a fleet"), and that the RestDefinition was not edited since (the condition is cleared
when a document is fixed). If it persists after a successful pass, or appears on a build that includes
`284a422`, file it with the RestDefinition's conditions, the CR's conditions and the RDC log.

## Which conditions on a RestDefinition are not ours

`Ready` and `Synced`, and their reasons (`Available`, `Creating`, `ReconcileSuccess`, `ReconcileError`,
`ReconcilePaused`, `ReconcileDeferred`, `ManagementPolicyInvalid`, `DeletionPolicyInvalid`), are
**declared** by `provider-runtime`. Nothing in this repository declares them, so grep
`provider-runtime` for those constants, not this repo. The measured fact that only
`ExistenceAnswerable` is declared locally is what keeps this list short and definite.
`oasgen-provider` also does **not** put this signal on `Synced`: a provider's own `Synced=False` does
not survive a pass, because every path sets `Synced` itself first.

**DECLARED THERE IS NOT WRITTEN THERE, and for `Ready=False/Creating` the difference is the whole of
the next section.** This controller writes that condition at five sites and supplies its MESSAGE on eleven call
paths -- the ten drift checks below, which all funnel through one site, plus one in `Observe` for a
CRD the apiserver is not serving yet. The message is the part a consumer reads. An earlier version of this section said only "nothing
in this repository declares them", which sent a reader looking for *why is my RestDefinition
`Creating`* to the wrong repository (issue 1267).

## `Ready=False/Creating` on a RestDefinition: the ten drift windows (issue 1267)

A RestDefinition that was `Ready=True` can go `Ready=False` with reason `Creating` and come back on its
own, with nothing wrong. **This happens on ordinary operations, including deleting the last CRs of its
generated kind**, and a post-cleanup gate that reads the RestDefinition's `Ready` will fail if it does
not expect it.

`Observe` detects ten kinds of drift. Each one returns `ResourceUpToDate: false` with a message, the
runtime then calls `Update`, and `Update` performs the repair. **All ten are self-resolving**: the
controller itself does the work, including both RBAC ones, whose Role and RoleBinding sync runs from
`Update` as well as from `Create`. Nothing here waits for a person.

The messages, by the prefix up to the first format verb (pinned by
`TestDriftMessagePrefixesArePinned`, so a reword fails the build):

| message prefix | what drifted |
|---|---|
| `the OpenAPI document changed; regenerating the CRD` | the document's hash moved |
| `spec.resource changed; regenerating the CRD` | the generated schema's other input moved |
| `the provider that generated this CRD has been upgraded; regenerating the CRD` | the generator is the fifth input and nothing hashed it |
| `the Configuration's authentication secret references changed; redeploying the controller` | a usernameRef/passwordRef/tokenRef moved |
| `the auth-secret RBAC ` | the Role that lets the controller read its credential is missing in some namespace |
| `the secretRef resolvers of this kind's instances reference a different set of Secrets; reprovisioning their RBAC` | the instances' secretRef targets changed |
| `the secretRef RBAC ` | the Role for those targets is missing in some namespace |
| `retiring served CRD versions that are no longer declared: ` | superseded served versions with no instances are being pruned |
| `the rendered resources changed; redeploying` | the rendered manifest set differs from the last deploy |
| `the deployed resources drifted from the render; redeploying` | what is deployed differs from the render |

### Two things about this that are not obvious, and both change how you should read it

**1. The message is usually EMPTY while the window is open.** `provider-runtime` v1.27.0 performs
exactly **one status write per reconcile pass**, and on the drift path there is **no** write between
`Observe` and `Update`. `Update` then replaces `Ready` with a **bare** `Creating()` — no message —
before the pass's only write. So `observeDrift`'s message lives on the in-memory object and reaches the
API server on just two kinds of path, both of which are passes that do **not** complete the `Update`:
`Update` returning an error, or the credential-use gate deferring the pass.

A consumer polling a window that resolves normally therefore sees `Ready=False`, reason `Creating`,
**message `""`** — at any poll rate. That is the ordinary healthy reading and needs its own row in any
classifier. **A non-empty prefix means something is holding the window open**, which is exactly when
the label is worth having.

**2. The window is not as long as the work.** Because the pass's only status write happens after
`Update` returns, the object still reads with its **previous** `Ready` while the repair runs. The
observable not-`Ready` window starts when `Update`'s write lands and ends at the next `Observe` that
finds no drift. **Its length is how many passes convergence takes** — one requeue if it settles in a
single pass, N if the drift re-detects — not the duration of the repair.

### How long, and what to do about it

**No test or document in this repository states a duration**, and the two figures that exist are
relayed field observations rather than this repository's own measurements:

| window | observed | source |
|---|---|---|
| the served-version prune, across five kinds | **1–2 minutes** | relayed, a consumer fleet |
| a secretRef-RBAC reprovision | **≤6 seconds** (`Ready=False` at T, `Ready=True` at T+6s, 5s polling) | relayed, a consumer fleet on 1.11.0 |

**Do not average them, and do not derive a timeout from either.** They are different amounts of work —
retiring a CRD version, writing a Role and RoleBinding per namespace, re-rendering the whole manifest
set — and whether the Deployment rolls differs between them. An earlier ~3 minute figure was measured
on 0.98.0 and says nothing about current behaviour.

**The guidance a gate should follow: wait for `Ready`, do not time out on a wall clock.** If a bound is
unavoidable, make it generous and treat it as a liveness check rather than a correctness one — a
consumer settled on ten minutes, chosen for headroom and not from measurement, which is about 100x the
one measured window. Classify by the message when it is there, treat an empty message as "still
converging", and treat an unrecognised non-empty message as worth a look rather than as a failure.

## Why a condition rather than `status.schemaWarnings`

`unanswerable_existence.go` explains it in its own comment on the type:

> NOT status.schemaWarnings, WHICH IS WHERE THIS WOULD OTHERWISE GO. That field is a plain []string
> and issue 708 measured it non-empty on 23 of 25 HEALTHY RestDefinitions -- a new entry there is a
> warning nobody reads, because 92% of working objects already carry something in it. A condition is
> visible in `describe`, greppable by reason, and the same channel the management-policy fault uses,
> so one kind of "this is misconfigured" has one shape.

**The channel was chosen to be greppable by reason**, which is what you need to use it.

## Reading it across a fleet

```
kubectl get restdefinitions -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{.status.conditions[?(@.type=="ExistenceAnswerable")].status}{"\t"}{.status.conditions[?(@.type=="ExistenceAnswerable")].reason}{"\n"}{end}'
```

To list only the unanswerable kinds, pipe through `grep ExistenceUnanswerable`. A kind that is
`False/ExistenceUnanswerable` on its RestDefinition and has a CR at `Ready=False/CreateOutcomeUnknown` is the stable,
expected shape described above; the same CR at `CreateOutcomeUnresolved` is the case under "What would
be a bug".

## The condition's own message (corrected, #1027)

The `False` condition's message used to say a stranded CR "cannot be deleted without first annotating
krateo.io/deletion-policy=orphan". The reconcile-branch map above says that, with the runtime pinned
here, a delete of such a CR releases the finalizer without the annotation (measured on 1.4.0 by the
consumer). The message was corrected in the change that relates to #1027: it now says the CR strands
until someone verifies by hand, that a delete still releases the finalizer, and that the external
resource is kept, not deleted. The behaviour it now asserts belongs to `unstructured-runtime`, so
`TestFakeClusterDeleteOfAStructurallyUnanswerableCRReleasesTheFinalizerWithoutTheOrphanAnnotation`
(`go/rest-dynamic-controller/internal/controllers`) drives the pinned runtime and fails if a bump
removes the release.

**The message was false on arrival, and stayed false for every release that carried it.** It is not a
string a dependency bump falsified later. Measured per tag, the clause `cannot be deleted without`
anywhere in the tree, beside that tag's pinned `unstructured-runtime`:

```
0.83.0   clause=0   pinned v1.27.1
0.84.0   clause=0   pinned v1.27.1
0.85.0   clause=0   pinned v1.28.1
0.85.2   clause=0   pinned v1.30.0
0.86.0   clause=1   pinned v1.32.1      <- first appearance
0.87.0 .. 1.5.1   clause=1
```

The marking that makes the runtime's release path reachable arrived in the same release:
`markIfPermanentlyUnanswerable` reads 0 at 0.85.2 and 4 at 0.86.0, and `ExistenceAnswerable` reads 0 at
0.85.2 and 13 at 0.86.0. The runtime half, measured in the module cache with a control
(`externalResourceExists` is present in every tree searched, so the grep reached each one):

```
releaseUnanswerableOnDelete in unstructured-runtime:
  v1.30.0   ABSENT
  v1.32.0   PRESENT          (also present in v1.35.1 and v1.36.0)

oasgen pins (go/rest-dynamic-controller/go.mod at each tag):
  1.1.0 -> v1.35.1    1.2.0, 1.3.0 -> v1.36.0    1.4.0, 1.5.0, 1.5.1 -> v1.38.1
```

So the clause first appeared in a release whose runtime already had the release path, and that same
release added the marking that makes it fire. The release path is gated on `IsExistenceUnanswerable`
(worker.go:920) and nothing produced that marking before 0.86.0: the capability existed upstream and was
unreachable from here. The "annotate first" behaviour recorded in issue 740 was measured at 0.84.0, where
there was no marking, so the wait was real; it describes a version that did not yet carry this clause.

**An earlier draft of this page said the opposite** (true when written, falsified by a bump). It read the
branch in the runtime and not the condition that guards it. The correction was prompted by a consumer's
measurement of 0.84.0 that contradicted it, and that measurement was right.

**A guard evaluated at authoring time would have caught this.** The text was false against the runtime
that shipped with it, in the same release. The test named above is that guard, and it also catches the
later case where a runtime bump removes the release. It copies the runtime's finalizer name
(`composition.krateo.io/finalizer`) because it is unexported there; if the runtime renames it, the test
fails as a `SETUP:` failure, not a `BEHAVIOUR:` one, so a rename is not misread as the release being lost.

## How to regenerate the facts on this page

```
grep -rnE 'rtv1\.Condition(Type|Reason) *= *"' go/oasgen-provider --include='*.go' | grep -v _test
python3 -c "import json;print(len(json.load(open('testdata/unanswerable-existence-cases.json'))['cases']))"
sed -n '868,950p' "$(go list -m -f '{{.Dir}}' github.com/krateo-platformops/unstructured-runtime)/pkg/controller/worker.go"
```

Run the last from `go/rest-dynamic-controller`. The three line numbers `:872`, `:920` and `:947` are
v1.38.1's and move with the pin; re-read them on a bump.
