---
type: API
title: rest-dynamic-controller condition reasons
description: Every condition rest-dynamic-controller sets on a generated kind's CR, with its wire value, its parent-composition verdict and whether it clears on its own. Shares core-provider's seven-column shape so one vendoring parser reads both, and records why a condition message never carries the vendor's response body.
resource: oci://ghcr.io/krateo-platformops/charts/oasgen-provider
tags: [kog, conditions, ready, synced, reference]
timestamp: 2026-11-21T00:00:00Z
---

# rest-dynamic-controller condition reasons

Every condition `rest-dynamic-controller` sets on a generated kind's CR, with what each one means for
a parent composition and whether it is expected to clear on its own.

The table's shape matches core-provider's `docs/ready-reasons.md` so the same vendoring parser reads
both. **The `parent verdict` column is not decided here.**
`go/rest-dynamic-controller/docs/ready-reasons.md` is the data file, it is parsed by
`TestReadyReasonsTableIsComplete` (via `readyVerdictsFromMarkdown`), and it wins on any
disagreement with this page. The two documents disagreed about `CreateRefusedPersistently` and
`DriftNotConverging` from 1.8.3 until 2026-12-09, and nothing failed.

**The `reason` column is the WIRE VALUE** — the string that appears in
`.status.conditions[].reason` — not the Go identifier, and two of them differ:
`ReasonResolverDigestRecorded` is `DigestRecorded` and `ReasonResolverDigestFieldAbsent` is
`DigestFieldAbsent`.

`Ready` and `Synced` are `unstructured-runtime`'s types. `Observed` and `ResolverDigestRecorded` are
this controller's own, so a consumer that reads only `Ready` and `Synced` sees nothing from them.

**A condition message never carries the vendor's response body.** `StatusError.Error()` carries only
this controller's words plus the HTTP status code; the vendor's text lives in a `BodySnippet` field
that no caller passes into a condition. That is deliberate: `.status` is readable by every subject
with `get` on the CR, and a 4xx body routinely echoes the submitted request. **The body is logged at
Info** by the layer that holds a logger — deliberately not Debug, because a default install passes no
`-debug` — so an operator can read it while a namespace viewer cannot. A tooltip built from a
condition message can show the status code and this controller's wording, and must not promise the
vendor's explanation.

| condition | reason | status | writer | parent verdict | expected to clear | written by |
|---|---|---|---|---|---|---|
| Ready | `Pending` | False | rest-dynamic-controller | converging | `next pass`: a referent the spec names has not resolved yet | `Pending`, `PendingReferent` |
| Ready | `Updating` | False | rest-dynamic-controller | converging | `next pass`: an update was issued; the next observe decides whether it took | `Updating` |
| Ready | `CreateRefusedPersistently` | False | rest-dynamic-controller | failed | `indefinite`: re-sent on every resync until the vendor accepts the create; `Synced=False/ReconcileError` carries the vendor's error | `CreateRefusedPersistently` |
| Ready | `DriftNotConverging` | False | rest-dynamic-controller | failed | `indefinite`: the same difference has been reported and the same update issued repeatedly; it will not clear without a spec or vendor change | `DriftNotConverging` |
| Ready | `SpecChangeNoUpdateVerb` | False | rest-dynamic-controller | failed | `until the spec is reverted or an update verb is declared`: a spec field was edited after the spec was last applied and this kind declares NO update verb, so it can never be sent; the message names the `spec.` field(s) and the generation. Remedy: declare an update verb in the RestDefinition, or revert. Edits dropped before the digest existed (first observe after upgrade) are not detected | `SpecChangeNoUpdateVerb` |
| Ready | `SpecChangeOutsideCompareScope` | False | rest-dynamic-controller | failed | `until the spec is reverted or compareScope is widened`: a spec field was edited after the spec was last applied and the field sits outside this kind's compareScope, so the change is never compared and never sent; the message names the `spec.` field(s) and the generation. Remedy: widen compareScope, or revert. Edits dropped before the digest existed (first observe after upgrade) are not detected | `SpecChangeOutsideCompareScope` |
| Ready | `CreateUnreachable` | False | rest-dynamic-controller | failed | `never`: create is the resource's only write verb and its findby cannot resolve, so no pass can reach the create | `CreateUnreachable` |
| Ready | `AuthorizationDenied` | False | rest-dynamic-controller | failed | `never`, without a credential change: the API answered 403 and the response carried no retryable signal | `AuthorizationDenied` |
| Ready | `PaginationNotWalkable` | False | rest-dynamic-controller | failed | `never`, without a RestDefinition edit: the findby's `pagination` block is misdeclared (no declared end signal, or a `response.body` declaring neither total path), so the search is refused on every pass. Not written for a header missing from one response or an exhausted `maxPages`, nor, since issue 1266, for a declared total the pages contradicted. | `PaginationNotWalkable` |
| Ready | `PaginationTotalContradicted` | False | rest-dynamic-controller | converging | `next pass, or a RestDefinition edit`: the declared total equalled the first page's item count and the next page came back non-empty, so the total is a per-page count. The evidence is a RESPONSE, not the declaration -- a server that clamps the page size produces it from a correct declaration -- so it may clear with nothing edited. Deliberately not terminal (issue 1266). | `PaginationTotalContradicted` |
| Ready | `CreateFailed` | False | rest-dynamic-controller | failed | `never`: the create was attempted and cannot succeed as declared, so it is not retried | `CreateFailed` via `permanentVerbFailure` |
| Ready | `UpdateFailed` | False | rest-dynamic-controller | failed | `never`: the update was attempted and cannot succeed as declared, so it is not retried | `UpdateFailed` via `permanentVerbFailure` |
| Ready | `NoCreateVerbDeclared` | False | rest-dynamic-controller | failed | `never`: the OAS declares no create verb for this kind, so an absent resource cannot be created | `NoCreateVerbDeclaredConditions` |
| Ready | `NoIdentifierRecorded` | False | rest-dynamic-controller | failed | `never`, without a spec change: the create reported success but the response carried none of the identifiers the kind needs to find it again | `NoIdentifierRecorded` |
| Ready | `AssumedUpToDate` | True | rest-dynamic-controller | healthy | `steady` | `AssumedUpToDate` |
| Synced | `NoCreateVerbDeclared` | False | rest-dynamic-controller | — | `never`: set alongside the `Ready` row above, so a consumer reading only `Synced` still sees the fault | `NoCreateVerbDeclaredConditions` |
| Observed | `ResponseObtained` | True | rest-dynamic-controller | — | `steady`: the last observe got a response body | `Observed` |
| Observed | `NoResponseBody` | False | rest-dynamic-controller | — | `next pass`: the last observe got no body to compare against | `NotObserved` |
| UpdateBodyComplete | `UpdateBodyComplete` | True | rest-dynamic-controller | — | `steady`: the last update inspected N request-body paths and the update-body prune dropped none ("0 of N") AND `RequestBodyAddressable` found no spec field the update has no destination for (otherwise this row is replaced by `UpdateBodyFieldsUnsendable`) | `UpdateBodyComplete` |
| UpdateBodyComplete | `UpdateBodyPathsPruned` | False | rest-dynamic-controller | — | `until the CR or the update schema changes`: the last update dropped K of N request-body paths because the update schema does not list them; the message NAMES them. Remedy: add them to the update schema, or set `spec.resource.pruneUpdateBody=false` if the vendor accepts unlisted keys. Written on its own type, never `Ready`: a prune is not unhealthy | `UpdateBodyPruned` |
| UpdateBodyComplete | `UpdateBodyPruneDisabled` | Unknown | rest-dynamic-controller | — | `until pruneUpdateBody is removed or set true`: the kind opted out of the prune, so the whole body was sent and no path was checked | `UpdateBodyPruneDisabled` |
| UpdateBodyComplete | `UpdateBodyNothingInspected` | Unknown | rest-dynamic-controller | — | `next update`: the prune ran but examined no path (empty body or a schema that enumerates nothing), so "0 pruned" says nothing | `UpdateBodyNothingInspected` |
| UpdateBodyComplete | `UpdateBodyFieldsUnsendable` | False | rest-dynamic-controller | — | `until the CR or the update schema changes`: the update body was not complete because K top-level spec fields have no destination in the update request (the same fields `RequestBodyAddressable` names); the prune counts only the assembled body, so "0 pruned" would have read clean. Written INSTEAD of `UpdateBodyComplete`=True while `RequestBodyAddressable` is set, on the same never-`Ready` type, so no parent is held at Creating | `UpdateBodyFieldsUnsendable` |
| RequestBodyAddressable | `SpecFieldNotSendable` | False | rest-dynamic-controller | — | `until the CR or the update schema changes`: K of N top-level spec fields the CR sets are in no destination of the update request (not a path, query, header or cookie parameter, not in the update request body schema, and no fieldMapping reads them), so they are never assembled and never pruned; the message NAMES them. Remedy: list them in the update schema or give each an explicit inBody fieldMapping. Written on its own type, never `Ready`: the state is steady and not unhealthy, and a not-True `Ready` reason a parent does not map holds it at Creating indefinitely. Not a reason on `UpdateBodyComplete`: that one changes per request, this one holds until the document changes (but see `UpdateBodyFieldsUnsendable`: while this is set, `UpdateBodyComplete` does not read True) | `SpecFieldNotSendable` |
| ResolverDigestRecorded | `DigestRecorded` | True | rest-dynamic-controller | — | `steady`: a resolver digest was recorded for this pass | `ResolverDigestRecorded` |
| ResolverDigestRecorded | `DigestFieldAbsent` | False | rest-dynamic-controller | — | `next pass`: the field a digest would be taken from is absent | `ResolverDigestFieldAbsent` |

## How `Ready=False/CreateRefusedPersistently` reaches the cluster, and why it has never arrived yet

**IT DOES NOT WORK IN ANY RELEASED VERSION, INCLUDING 0.86.0.** An earlier revision of this section
said "it works from 0.86.0". That was wrong, and the way it was wrong is the point of keeping it:
**the fix has two halves, and 0.86.0 shipped only the half that was not ours.**

| Half | What it does | Where it is |
|---|---|---|
| The runtime applies a handler's conditions on the **failed**-create path | `unstructured-runtime` #124 | **Released**, v1.32.1, pinned by 0.86.0 |
| This handler **returns** the condition instead of writing it | RDC's create paths | **Merged, unreleased** — see the PR that carries this line |

**So on 0.86.0 the runtime dutifully applies `created.Conditions`, which this handler left empty, and
the report still does not arrive.** A consumer pre-registered the row INVERTED against 0.86.0 for
exactly that reason. **Do not read "v1.32.1 is pinned" as "the report works"** — that is the whole
mistake this table exists to prevent.

**Measured on a live cluster** by the `azuredevops-provider-kog` session, run 0852 at **0.85.2**: a CR
whose create the vendor refused with a 400 sat **198 minutes** against a **1-hour** deadline, and the
reason never changed. It read `Ready=False/Creating` with the runtime's own message throughout.
**Exactly one Ready condition, and its `lastTransitionTime` held** — so the anchor the report depends
on worked; the report did not arrive.

**THE RULE, CORRECTED. An earlier revision of this section said *"conditions reach the cluster only
through a returned result."* THAT IS FALSE, and believing it would mislead you about 24 other sites
in this controller.** The correction is worth more than the original claim, so here is what is
actually true, measured against `unstructured-runtime` v1.32.1 and this module's own source.

**This controller persists most of its own conditions, and they arrive.** `SetConditions(mg, …)`
alone only edits an in-memory object — but RDC pairs it with `tools.UpdateStatus`, an unconditional
status API write, at **24 non-test call sites**: 10 in `Observe`, 3 each in `CreateWithResult`,
`Update` and `observeDispatch`, and the rest in the async and stop-path helpers. **Those conditions
are not dead.** The immediately neighbouring create path shows the working shape:

```go
if err := unstructuredtools.SetConditions(mg, condition.Creating()); err != nil { … }   // 1699
if _, err := tools.UpdateStatus(ctx, mg, tools.UpdateOptions{…}); err != nil { … }      // 1702
```

**So the defect was narrow, and it was ours.** `reportPersistentCreateRefusal` called `SetConditions`
and **no** `UpdateStatus` — the only site of the 25 that wrote without persisting. **The write never
left the process.** That alone explains the measured 198 minutes.

**AND PERSISTING WOULD NOT HAVE BEEN ENOUGH ON THIS ONE PATH**, which is the part worth keeping.
After `CreateWithResult` returns, `handleCreate` **re-fetches** (worker.go:1565) and writes its own
conditions (1595). `Upsert` replaces a condition of the **same type** and adds other types — and both
the handler's `CreateRefusedPersistently` and the runtime's `Creating` are on `Ready`. **So the
runtime's Ready would have replaced a persisted one too.**

**THE CAVEAT THAT BELONGS BESIDE THAT RULE**, raised by the `core-provider` session as the runtime's
#258: a handler's own status write is a real apiserver write, so it **bumps the object's
resourceVersion** — and the runtime's in-memory copy from before the call is then stale. The
runtime's next write in the same pass can lose a 409.

**Measured: it does not bite this controller. But it holds by a conjunction of three facts, two ours
and one the runtime's, and no single one of them looks load-bearing on its own.**

| Leg | Fact | Measured |
|---|---|---|
| 1 | Every `UpdateStatus` site that **discards** the returned object returns before any further status write | 14 of 24 sites discard; all terminal |
| 2 | `Delete` never persists at all | 0 `UpdateStatus` calls in it |
| 3 | The runtime re-fetches before its own write on every path **except** the failed-delete branch (`worker.go:1875-1883`) | that one exception lands on exactly the path covered by leg 2 |

**Remove any one leg and a silent 409 appears** — which the runtime then requeues quietly (#359), so
the symptom is a retry that reports nothing, not an error.

**Legs 1 and 2 are ours and are pinned by `stale_resourceversion_invariant_test.go`. Leg 3 is now
pinned on the runtime's side too** — `unstructured-runtime#125` asserts that a failed delete persists
`Ready=False/Deleting` *carrying the vendor error*, with `Synced=ReconcileError` and the finalizer
kept, and kills a mutant that writes a plain `Deleting`. **It is MERGED** — squash `7aa0cc8`, which
is `unstructured-runtime` main's head, verified against the server rather than taken from the message
that announced it. **It is test-only, so there is no release to bump to: the gate lives in that
repo's CI from here on, and a version-bump reviewer no longer has to check `worker.go:1875-1883` by
hand.**

**Which half of leg 3 is pinned matters, and it is not the obvious half.** #125 pins that the branch
**writes** its own `Deleting`-with-message; it deliberately does **not** pin whether that branch
re-fetches first. **A re-fetch there would change nothing for us** — it would discard our five plain
`Deleting` writes, which the runtime replaces anyway with one carrying more information. **But if the
branch ever stopped writing its own `Deleting`, we would silently lose the delete-failure message
entirely, because we never persist ours.**

**That test is a source-shape test, which is a weak instrument, and it is chosen deliberately:** the
property is a **non-event** — a conflict that never happens — and our two fakes disagree about
whether a no-op update even bumps `resourceVersion`, so asserting the non-event against a fake would
prove nothing. **Its first version was in fact vacuous** (it found the `return` inside the
`if`-statement's own body, so every site read as terminal) and only a positive control that compiled
revealed it.

**Hence the rule, stated so it is true:** *a handler's condition survives unless the runtime writes
the same condition TYPE after the handler returns.* On the failed-create path it does, so there the
only durable channel is the **returned** `CreateResult.Conditions`, which v1.32.1 applies **after**
its own. Everywhere else in this controller, `SetConditions` + `UpdateStatus` is correct and works.

**What was missing was narrower than that:** `CreateResult.Conditions` were applied only **on a nil
error**, and both refusals its contract named were `Requested=false`. A *failed* create had no
channel at all — neither the argument (discarded) nor the result (not applied on that path).

**`unstructured-runtime` v1.32.1 extends it.** On a failed create the handler's
`CreateResult.Conditions` are upserted by Type onto the object that gets written, **after** the
runtime's own, so a handler `Ready` **replaces** `Ready=False/Creating` and any other type is
**added**. **A handler `Synced` is ignored on that path by design**, because it would hide
`Synced=False/DeletionPolicyInvalid` — which *can* coexist with a create. (**Not**
`ManagementPolicyInvalid`: an invalid management policy is observe-only, so `worker.go`
short-circuits the Create event at `!ManagementDecision(el).May(managementpolicy.Create)` and
`handleCreate` is never reached at all.)

**AND THAT ALONE WAS NOT ENOUGH.** The runtime can only apply what a handler RETURNS. This handler
wrote the condition onto its argument until the PR named in the table above, so the extended contract
had nothing to act on. **Bumping a dependency is not the same as using it.**

**So from 0.86.0 the row above is a plain row.** On 0.85.2 and earlier it never fired, and a consumer
whose pill never lit was reading a correct integration against a release that could not deliver.

## "drift check N of 5" counts checks, not writes

**The `N` in a `ResourceNotUpToDate` message — `drift check 3 of 5; the same difference as the previous
check` — is how many times the drift CHECK has reported this same difference. It is not the number of
update calls sent to the vendor.** The three strings are at `drift.go:153-158`, and the count behind
them is the `krateo.io/drift-repeats` annotation (`drift.go:35`), which is raised on every observe that
reports the same signature, whether or not anything was written (`restResources.go:954-959`).

**What a reader may NOT conclude: that `3 of 5` means three updates were issued.** `N` is a check count
by construction — `recordDriftRepeat` raises it on every observe that reports the same signature,
without reference to whether an update was issued or what it returned (`restResources.go:954-959`).
While unlatched the two numbers do coincide, because a reported difference is what makes the reconciler
call Update; but that is an artefact of the path, not a property of the counter, and nothing in the code
maintains the write count that would make it a guarantee.

**What a reader MAY conclude: an upper bound, and it is `N` itself.** On `drift check 3 of 5` at most
three updates were issued for this difference. **That the writes stop at 4 is MEASURED, by two fleets.**
`github-provider-kog` (BranchProtection, RDC 0.90.0, a `bypass_pull_request_allowances` difference no
update could fix) read the controller's outgoing HTTP log: the create, then updates 1-4 one per
3-minute resync, then three further resyncs with no PUT at all, while their harness read `repeats 5`
and then `repeats 7` against the same four updates. `openstack-nova-operator-kog` reproduced it
independently (ComputeQuota, oasgen 1.5.1, a stand-in that made drift report every pass):
`writes_total=4`, the latch seen, and a control with the object populated gave 0 writes and no latch.

**That `N` is only ever 1 to 4, never 5, has two warrants, and they are kept apart.**

- **From the code:** `N` cannot reach 5 because `driftProgress` has one non-test call site,
  `restResources.go:995`, below the latch at `:944` (`driftLatched`, `drift.go:163`,
  `repeats >= maxDriftRepeats`, `drift.go:42`), which returns `ResourceUpToDate: true` at `:989` so no
  update is queued. That is a proof from the code's structure, not an induction from samples. The
  check that reaches the ceiling never prints `5 of 5`; the message changes instead. The denominator is
  printed so a reader can see the count climbing toward something (`drift.go:142-143`), not because `N`
  can reach it.
- **From one cluster window:** at oasgen 1.5.1, over a 1260s window (run 46442099418), the progress
  string read `drift check 1 of 5` at +0s, `2 of 5` at +125s, `3 of 5` at +311s and `4 of 5` at +482s,
  with no `5 of 5`, and the post-latch message appeared in its place at +669s. That is **measured over
  one window**; four values in one window do not prove the claim for all windows, and the measurement is
  consistent with the code claim, not a proof of it. The same arm at 1.5.2 returned identical numbers
  (4 writes, latch seen, sequence 1 to 4, no ceiling), so nothing in 1.5.2 couples to the drift path,
  and the measurement holds across those two releases.

**From 5 on the reason is `DriftNotConverging` and the count has no ceiling.** Its detail prints "the
same difference has been reported on %d consecutive checks" (`drift.go:121-125`), and the number keeps
climbing — 5, 6, 7 — while writes stay fixed at 4. **That is the checks-versus-writes distinction stated
by the controller itself.** In the 1.5.1 run above, the first message after the last progress string, at
+669s, read verbatim:

> field quota_set: object is set in the custom resource but empty on the remote; the same difference has
> been reported on 5 consecutive checks and the update did not resolve it, so it will not be issued again
> for this difference. The usual cause is a request/response shape divergence in the API description,
> fixable with responseTransform on the observe verb

while the stand-in vendor's own request log recorded **4 writes**. An operator reading `describe` sees 5
and an operator counting PATCHes sees 4. The message is also actionable, not only descriptive: it names
its remedy. Event occurrence counts from that arm are unmeasured: the `count` field was absent on every Event
object at that runtime, so occurrences were assumed equal to objects, not read, and an absent field
and a field equal to 1 are different readings. The code comment that records the measurement says
"4 update PUTs; the message's count read 5 at the latch and 7 two resyncs later, with no further PUTs"
(`restResources.go:958-959`). **A number above 5 on that string is not a bug.**

**The progress string exists from 1.1.0 and later, and below that its absence is a fact about the version,
not about the resource.** Counting the literal `drift check %d of %d` in `drift.go` per tag: 1.0.0 has 0
(6895 bytes), 1.1.0 has 3 (10042 bytes), and 1.2.0 and 1.5.1 read the same 3 and 10042. Everything it
describes predates it: at 1.0.0 `maxDriftRepeats = 5` is at `drift.go:42`, the repeat counting and the
latch are at `restResources.go:924` and `:929`, and the reasons `DriftNotConverging` and
`ResourceNotUpToDate` are set at `restResources.go:951` and `:979`. So on a provider older than 1.1.0 the
latch and both reasons work while a search for the string returns a zero that reads as "no drift was
ever detected". **A check that looks for it should report VOID, not zero, on an older provider.** The
byte sizes are why the boundary is easy to get wrong: `drift.go` stops changing at 1.1.0, so every tag
from 1.2.0 on reads the same, and a sample that skips 1.1.0 lands on whichever tag it happened to
test; a boundary claim needs the tag immediately below it.

**The doc can state a bound and must not state a figure.** Updates-issued is, in the code's own words,
"a DIFFERENT quantity that nothing tracks", and the controller "does not try to report it"
(`restResources.go:961-964`). A consumer fleet measured `drift-repeats=1` across 131 samples, so the
distinction only bites when a difference is genuinely stuck.

## Where there is deliberately NO condition

**A spec edit the update SENDS but the comparison cannot confirm has no signal at all.** A top-level spec
field the update body carries, which the vendor's response does not return (a write-only or masked value),
produces no condition and no event: drift on it cannot be detected and the edit cannot be confirmed. An
event for this shape was added in #1069 and removed: it was unreachable on the normal edit path (the
successful Update records the sent spec, so the next Observe sees no change) and false where it was reachable
(an edit that was never sent). When the kind has no update verb the situation is the Ready reason
`SpecChangeNoUpdateVerb`, because there the edit was never sent.

**Deletion of a CR whose existence is permanently unanswerable reports through an `unstructured-runtime`
Warning EVENT, and sets no condition.**

This is stated rather than left as a gap, because a reader who finds no row for it will assume one is
missing. **The reason it cannot be a condition is structural:** that path releases the object's
finalizer, so a condition written there disappears with the object it was written on. An event
outlives the CR; a condition does not.

**The event's reason literal is `ExternalResourceKeptExistenceUnanswerable`**, with action
`DeleteExternalResource`, written by `unstructured-runtime`.

**NOT YET SHIPPED, and that distinction is the point:** it comes from `unstructured-runtime` PR 121,
which is **open and unmerged**, and it ships in **v1.32.0**, which is **not tagged** — this module
pins v1.30.0. So the literal is recorded here as what the PR declares, not as something observable
in any released version. **Do not map it in a consumer until that tag exists**; if the PR renames it
before merging, this line is wrong and the PR is right.

**The NOT-being-deleted path is different and DOES carry a condition:** the existing
`Ready=False/CreateOutcomeUnknown`, with no new reason, whose message names why the existence check
can never be answered and the two ways out (write the id into status if the external resource exists;
clear `krateo.io/external-create-pending` if it does not). **The marker is deliberately kept — there
is no duplicate risk in staying stopped**, and skipping it would trade a definite strand for a silent
duplicate on exactly the kinds that cannot detect one.

See `krateo-platformops/unstructured-runtime` issue 119 for the measurements and the decision.

## Reasons written by the runtime, not by this controller

`Ready=False/Creating`, `Ready=True/Available`, `Synced=True/ReconcileSuccess` and
`Synced=False/ReconcileError` come from `unstructured-runtime` and `provider-runtime`, so they are
documented in those repositories. **Two are worth stating here because a consumer will see them
beside the rows above:**

- **`Synced=False/ReconcileError` is what carries the vendor's error.** It is not what decides the
  parent verdict, and the age of a `Ready` condition is not an input to one either:
  `CreateRefusedPersistently` reads `failed` from the first pass that writes it, because plumbing's
  terminal table lists it. An earlier version of this bullet argued the opposite from this file's
  own stale `converging` value; the verdict column is not derived here, and
  `go/rest-dynamic-controller/docs/ready-reasons.md` is where it is pinned.
- **`Ready=False/Creating` does not mean a create is in flight.** `handleCreate` returns without
  enqueueing an observe, so a healthy resource can read `Creating` until the next resync.

## How to regenerate the wire values

```
git show origin/main:go/rest-dynamic-controller/internal/controllers/condition/condition.go
```

The reason constants are a single `const` block near the top; `ReasonNoCreateVerbDeclared`,
`TypeObserved` and `TypeResolverDigestRecorded` are standalone `const` declarations elsewhere in the
package. **Read the string literal, not the identifier** — the two Digest reasons are why.
