# Condition reasons: the machine-readable table

`ready-reasons.json` lists every condition reason `rest-dynamic-controller` and its runtime
(`unstructured-runtime`, pinned in `go.mod`) can write, with the condition `type` and `status` it is
written with, who writes it, and what a parent should conclude from it.

It exists so a consumer can test its handling against the code instead of against a hand-kept list.
`docs/rdc-ready-reasons.md` (repo root `docs/`) is the prose companion; this file is the data.

## The staleness test owns it

`TestReadyReasonsTableIsComplete` (`internal/controllers/condition/ready_reasons_table_test.go`)
enumerates the reasons from the code and fails when the table disagrees: a reason added, removed, or
written with a different `type`, `status` or `writer`. The completeness arm checks this controller's own
reasons against `reasons` plus `_inheritedFrom`; the runtime's Ready reasons are owned by the runtime's file.
`verdict` is a judgement, not derivable from code, and lives in this file (see below); the test checks its
shape and pins the verdicts the maintainers have decided.

Do not edit the JSON by hand to "fix" a failure without reading what the test says the code does.

The table opens with a `_census` block, the denominator: `files_eligible` (every non-test `.go` file of
this module, and of the runtime's `pkg/`, as `go list` counts them, including files excluded by build
tags) and `files_searched` (what the census arms parsed). They are recorded metadata: the test fails
when the two differ from each other (two instruments disagreeing), but does not compare them to the
numbers stored here, so adding a `.go` file needs no edit to this file. Completeness is asserted as an
identity in both directions between the reasons the code emits and the rows here, over a discovered set
that must clear a declared non-empty floor.

## Fields

| field | meaning |
|---|---|
| `reason` | the literal string in the condition |
| `type` | the condition Type it is written on |
| `status` | `True`, `False`, or `Unknown` (two runtime rows) |
| `clearsBy` | what clears a reason that is not `True`: one of six values (see below). ABSENT on a `True` row, present on every other row |
| `writer` | `rest-dynamic-controller` on every row in the file; rows another writer defines are named in `_inheritedFrom`, not held as rows |

`writer` says who DEFINES the reason, not who calls it: this controller also sets the runtime's
`Unavailable`, `Creating`, `Available` and `Deleting` itself. Those, and the other runtime-owned Ready
reasons, are named under `_inheritedFrom.reasons`, and the runtime's non-Ready rows under `_inheritedFrom.nonReadyReasons` (names only; one file per writer, whichever section the validator reads) and not as rows.

## Shape (migrated to the v1 shape, pending validation by the authn session)

* The top level is exactly `schemaVersion` (1), `writer` (`rest-dynamic-controller`: the repo name of the
  constructing code), `reasons`, plus `_`-prefixed keys (`_census`, `_fields`, `_undetermined`,
  `_nonReadyRows`, `_inheritedFrom`). A reader ignores every `_`-prefixed key.
* `_inheritedFrom` names the rows the runtime owns and this controller emits
  (`krateo-platformops/unstructured-runtime` at the version `go.mod` resolves, whose own file carries their
  rows; `tag` is asserted against that resolved version, not typed, so it cannot drift from the pin):
  `reasons` is the
  14 Ready reason names and `nonReadyReasons` the 7 non-Ready rows as `Type/Reason` (`Synced/ReconcileSuccess`,
  `Synced/ReconcileError`, `Synced/ReconcilePaused`, `Synced/ReconcileDeferred`,
  `Synced/ManagementPolicyInvalid`, `Synced/DeletionPolicyInvalid`, `Synced/NotObserved`). The two sets are separate on purpose, so
  the completeness test can tell a missing Ready row from a missing Synced row. Ownership is one file per
  writer, not a property of which section the validator reads, so `_nonReadyRows` (still outside v1) holds
  only this repo's 13 rows. The completeness
  test needs them to compare against the code, and a cross-repo registry ignores them, so they are not
  counted twice under two writers.
* **A NAME IN `_inheritedFrom` CAN STAND FOR MORE THAN ONE ROW.** The identity of a row is the
  `(type, status, reason)` **triple**, not `Type/Reason`: `unstructured-runtime` emits
  `Ready/ReconcilePaused` at **both** `True` (paused, nothing pending) and `Unknown` (paused while a spec
  change waits behind the pause, so nothing has judged the current spec), and its own file carries those as
  two rows. So the 14 names here stand for 15 triples. The lists stay keyed by **name** because this file is
  parsed by other repos and re-keying it would be a breaking read for every one of them; the triple set is
  asserted in `ready_reasons_table_test.go` (`statusSplitReasons`), where the precision costs a consumer
  nothing. A reader that needs to tell the two apart reads the runtime's own file, which is what `repo` and
  `tag` point at. **If you add a reason emitted at two statuses, the census fails and names it** — the
  pair-keyed count here will not change, so the test is the only thing that can tell you.
* `reasons` is **Ready-only by definition**: a consumer may reject any row in it whose `type` is not `Ready`
  (17 rows, all constructed here). Every other row (`Synced`, `Observed`, `ResolverDigestRecorded`, `UpdateBodyComplete`, `RequestBodyAddressable`; 13 rows)
  lives in `_nonReadyRows` with the same key shape and its real `type`, so that a later schema version that
  admits non-Ready types is a move and not a rewrite. The census test reads both sections.
* `clearsBy` is present if and only if `status != "True"` (26 rows across both sections). Six values, anything
  else is rejected; the first four and `deliberate` are shared with every other writer's file:
  * `controller`: a later pass can clear it with nothing else changing (retries, backoff, convergence).
  * `spec`: needs an edit to a Krateo object's spec, this object or one it is defined by (a RestDefinition
    edit counts for a reason written on a generated CR). Bumps `metadata.generation`.
  * `metadata`: needs an edit to the object's annotations or labels. Does NOT bump `metadata.generation`.
    It is separate from `spec` on purpose: a reader expecting a `spec` row to clear through a generation
    change would never see one for an annotation edit. Do not simplify it back into `spec`.
  * `outside`: needs a change outside Krateo objects: the remote API's state, a credentials Secret's content,
    network, DNS, cert, an external system's permission.
  * `deliberate`: the intended resting state; nothing should clear it.
  * `undetermined`: the code that writes the reason does not settle it.
    Its routes (in `_undetermined`, sorted, at least two) come from four values: `controller` (a later pass
    clears it), `spec` (edit this object's spec or one it is defined by; a RestDefinition edit counts for a
    reason written on a generated CR), `metadata` (edit annotations or labels) and `outside` (a change
    outside Krateo objects).
* **`_undetermined`** names every row (11) whose `clearsBy` is `undetermined`, with its possible routes in one
  sentence. The relation is both ways: `clearsBy == "undetermined"` if and only if the row is listed there.
  Typical causes: one reason with two real remedies in different classes (`CreateFailed`: change the
  allowlist, which is `outside`, or name a permitted host in the definition, which is `spec`), and a cause the
  reason does not constrain (`ObserveFailed`, `ReconcileError`).
* `Unavailable` is `controller` (converging). It was removed from plumbing's terminal table in v1.132.0
  (plumbing#281); a plumbing older than that still lists it as terminal.

## `verdict` (no longer a JSON key on a `reasons` row)

A verdict is a READER's classification (the composition rollup's), not the writer's fact, so it is not in a
writer's file. `healthy`, `converging`, `failed`, or `unevaluated`; a `Ready` row with status `True` or `False`
always has one of the first three. These are the verdicts of the 17 rows in `reasons`; a test parses this
table and pins it. The rows in `_nonReadyRows` are outside the v1 contract and keep theirs in the JSON (every
one is `unevaluated`: a rollup reads `Ready` only).

| row | verdict |
|---|---|
| `Ready/Pending` | converging |
| `Ready/Updating` | converging |
| `Ready/CreateRefusedPersistently` | failed |
| `Ready/DriftNotConverging` | failed |
| `Ready/SpecChangeNoUpdateVerb` | failed |
| `Ready/SpecChangeOutsideCompareScope` | failed |
| `Ready/CreateUnreachable` | failed |
| `Ready/CreateFailed` | failed |
| `Ready/UpdateFailed` | failed |
| `Ready/AuthorizationDenied` | failed |
| `Ready/PaginationNotWalkable` | failed |
| `Ready/PaginationTotalContradicted` | converging |
| `Ready/PaginationIncompleteAtMaxPages` | converging |
| `Ready/PaginationPageUnreadable` | converging |
| `Ready/NoIdentifierRecorded` | failed |
| `Ready/AssumedUpToDate` | healthy |
| `Ready/NoCreateVerbDeclared` | failed |
| `Ready/ResourceNotUpToDate` | converging |
| `Ready/CorrelationTokenMissing` | failed |
| `Ready/DispatchedButNotObserved` | failed |

## `terminal` (no longer a JSON key)

v1 rows have exactly four keys (`reason`, `type`, `status`, `writer`) plus `clearsBy` on non-True
rows, so `terminal` was removed from the JSON and lives here.

**Definition: terminal is a CLASSIFICATION, and the consumer that acts on it has not been identified.** A reason
is classified terminal when no retry, reconcile or passage of time clears the condition: it takes a human, a
change to the definition, the host policy or the API, so waiting for Ready is waiting for nothing. It does NOT
mean the controller stops requeueing, and "a retry succeeds after someone fixes the cause" does not make a
reason non-terminal: the person fixing it is what cleared it.

**What is measured about a consumer, and what is not.**

* **`kubectl wait` is unchanged by it. Measured**, `kubectl wait --for=condition=Ready --timeout=120s` on a CR
  held in a terminal reason:

  ```
  1.8.7 : 120 s elapsed, rc=1     (timed out, did NOT fail early)
  1.8.6 : 120 s elapsed, rc=1     (identical)
  ```

  Both versions wait the full timeout. A terminal reason does not make `kubectl wait` fail early.
* **No waiter in this tree or in plumbing is known to consume it.** At plumbing v1.129.0
  `conditions.IsTerminalReadyReason` is defined in `conditions/terminal.go` and has no caller outside its own
  tests; `conditions.TerminalReadyReasons()` is read here only by `TestTerminalAgreesWithPlumbing`. The condition
  `Stalled`, which a kstatus-based waiter would read, appears nowhere in plumbing or in this tree. Helm 3's
  `--wait` does not watch custom resources at all. What Helm 4 does with a custom resource's Ready condition was
  not measured.
* **The likeliest consumer is a composition readiness rollup, and that is UNMEASURED.** Plumbing's own changelog
  (`docs/log.md`) says the table was copied from a composition controller's child-health rollup, and also
  describes a Helm 4 wait reader, in a separate `plumbing/helm4` module that the root module pinned here does not
  contain, that would treat these reasons as failed. Neither was exercised for this document, so both are
  descriptions in a changelog, not observed behaviour.

Until a consumer is identified and measured, treat a `terminal` value as a statement about how the reason
clears, not as a promise about what any waiter does with it. Do not cite a wait failing early as the reason a
value is right or wrong.

**Who owns the authoritative list: plumbing, `conditions/terminal.go` (`conditions.TerminalReadyReasons()`).**
The `ours` column below must agree with it row by row;
`TestTerminalAgreesWithPlumbing` imports the table at the pinned module (v1.135.0) and fails on any
disagreement it does not know about. **When the two disagree, do not edit one to match the other by reflex:
decide which is wrong from how the reason clears (`clearsBy`), fix that side, and if the disagreement is
deliberate, record it in the exceptions list in that test and in the paragraph below, with the reason.** The
test also fails if a listed exception stops disagreeing, so an exception cannot go stale.

Rows tabulated are those where either side said `true` at v1.129.0, plus the two that have since left plumbing's table and stay as `false`/`false` (`DispatchedButNotObserved`, `Unavailable`, see below). `plumbing` is the table at v1.135.0 (Ready rows).

| row | ours | plumbing |
|---|---|---|
| `Ready/DriftNotConverging` | true | true |
| `Ready/CreateUnreachable` | true | true |
| `Ready/CreateFailed` | true | true |
| `Synced/CreateFailed` | true | n/a (Synced) |
| `Ready/UpdateFailed` | true | true |
| `Ready/AuthorizationDenied` | true | true |
| `Synced/AuthorizationDenied` | true | n/a (Synced) |
| `Ready/NoIdentifierRecorded` | true | true |
| `Ready/NoCreateVerbDeclared` | true | true |
| `Ready/DispatchedButNotObserved` | false | false |
| `Ready/CreateNotDeclared` | true | true |
| `Ready/CreateRefusedPersistently` | true | true |
| `Ready/SpecChangeNoUpdateVerb` | true | true |
| `Ready/SpecChangeOutsideCompareScope` | true | true |
| `Ready/CorrelationTokenMissing` | true | true |
| `Ready/CreateOutcomeUnanswerable` | false | true |
| `Ready/CreateOutcomeUnresolved` | false | true |
| `Ready/DeletionWaitsOnCreateOutcome` | false | true |
| `Ready/Unavailable` | false | false |

**Changed for issue 1144: four rows flipped `false` to `true`** (`CorrelationTokenMissing`,
`SpecChangeNoUpdateVerb`, `SpecChangeOutsideCompareScope`, `CreateRefusedPersistently`), matching plumbing and
the deployed composition rollup. **For a consumer: the classification of these four states changed. Whether any
waiter's behaviour changed with it is unmeasured (see the definition above; `kubectl wait` is measured unaffected).**

**`CreateRefusedPersistently` is terminal by DECISION, not by derivation.** Its `clearsBy` is NOT `spec`: its
retry budget resets every resync, so the controller keeps re-sending and a vendor that starts accepting clears
it with no spec change (a consumer saw the state oscillate between `Creating` and `CreateRefusedPersistently`).
Deriving `terminal` from `clearsBy` would make it non-terminal. The repo owner considered exactly that argument
and chose a uniform flip of all four rows this repo writes. **Do not "fix" it back, and do not derive the
expectation from `clearsBy`**: the test compares against plumbing's table.

**Still differing, on purpose, in three rows:**

* `CreateOutcomeUnanswerable`, `CreateOutcomeUnresolved` and `DeletionWaitsOnCreateOutcome` are written by
  `unstructured-runtime`, not this repo (they belong to `_inheritedFrom` in the JSON). They are not this
  repo's to flip; the column is shown only for completeness.

**No longer terminal, and now agreeing with plumbing:**

* `DispatchedButNotObserved` was `true` here and in plumbing at v1.129.0. It is `false` in both at v1.135.0. The
  reason is recoverable: the observe keeps running after the escalation (`maxDispatchObserveMisses` only picks
  the condition), and a later pass that finds the correlation token clears it with no edit. A terminal
  classification made a Helm wait fail an install that would have recovered.
* `Unavailable` left plumbing's terminal table in v1.132.0 and is `clearsBy: controller` here, so the two agree.
  Its exception in the test was removed.

## `type` must be `Ready` for a parent rollup to see the reason

A parent rolling up child health reads the child's `Ready` condition. A reason on any other type is
invisible to it, whatever it says. `Observed` (`ResponseObtained`, `NoResponseBody`),
`ResolverDigestRecorded` (`DigestRecorded`, `DigestFieldAbsent`), `RequestBodyAddressable` (`SpecFieldNotSendable`, issue 1213: a spec field the update has no destination for; a steady state, so likewise never on `Ready`), `UpdateBodyComplete` (the update-body prune report, issue 972: deliberately NOT on `Ready`, because a prune is a steady state and an unmapped not-True `Ready` reason holds a parent at Creating indefinitely) and every `Synced` row therefore have
verdict `unevaluated`. The same reason string can appear on two types with different meanings
(`NoCreateVerbDeclared` and `AuthorizationDenied` are on both `Ready` and `Synced`; `ReconcilePaused` is
`Ready=True` and `Synced=False`), so look up by `type` and `reason` together.

## What is deliberately not a row

* `PendingReferent` is not a reason. It is `Pending` with a message: identical Type, Status and Reason.
* `PartialFieldMergeUnavailable` is an EVENT reason (`event.Warning`), not a condition.
* `ZeroEvidence` is defined by the runtime but nothing in this controller or the runtime's `pkg/`
  references it, so this process cannot write it.
* `Installed` is a runtime constant with no constructor and no caller.
* Event reasons in general (`ResourceCreated`, `UnmodelledKeysPresent`, ...) and the `Reason` field of
  `CreateResult`, which is only logged.

## Notes on individual rows

* `CreateFailed`, `UpdateFailed`: an endpoint-allowlist refusal (`hostpolicy.ErrEndpointNotPermitted`),
  the only cause and the only call site (`stopOnEndpointRefusal`). Cleared by an operator changing the
  allowlist (operator configuration, not the definition) or by the definition naming a permitted
  endpoint, so it is not a single-remedy reason (`_undetermined`).

* `Unknown` is the one status for which `unevaluated` is legitimate on a `Ready` row: it means the
  controller has no information about readiness, and asserting `converging` would claim progress. A
  `Ready` row with status `True` or `False` must carry a verdict; the test enforces both halves.
* `Ready/ObserveFailed` (`unevaluated`) and `Ready/ReconcilePaused` (`healthy`) are shared with a
  downstream consumer's own table. `ObserveFailed` was settled there by the repo owner; `ReconcilePaused`
  was independently confirmed against it and matches. Both are pinned in the test. Neither is ours alone
  to change. `Synced/ReconcilePaused` is `unevaluated` and informational: the consumer reads `Ready` only.

* `PaginationNotWalkable` (issue 1251): a findby refused because its `pagination` block is misdeclared --
  `NewPaginator` refusing a block, a `pageNumber` block with no declared end signal, or a `response.body`
  declaring neither total path. `clearsBy: spec` and `failed`, written as `Ready=False` so a rollup does not
  read the refusal as the `ObserveFailed` it would otherwise get, which is converging. It is written only
  for declaration errors, never for a header missing from one response or an exhausted `maxPages`. The name
  names a situation, not a verdict, as the other reasons do. It is not in the `terminal` table: plumbing's
  table, which that table must agree with, does not list it.

  **NARROWED BY issue 1266.** It used to cover the declared-total contradiction as well; that case is now
  `PaginationTotalContradicted`.

* `PaginationTotalContradicted` (issue 1248, split out by issue 1266): the declared total equalled the
  first page's item count and the **next page came back non-empty**, so the "total" is a per-page count and
  cannot end the walk. `converging`, and `clearsBy: undetermined` with routes `[controller, outside, spec]`.
  **Its evidence is a response, not a declaration**, which is the whole reason it is not its sibling: a
  server that CLAMPS the page size below the requested one produces this contradiction from a correct
  RestDefinition, so the next observe can clear it with nothing edited. A `failed`/terminal row that is
  sometimes wrong fails an install that would have worked, so this one is deliberately kept off plumbing's
  terminal table -- slower to fail a wait, never wrong, which is the right trade for a string a generic
  consumer keys on. Its message does not say "this will not clear on its own", and its sibling's does.

## `Pending` is ambiguous

`Pending` is `converging` in the table, and that is the verdict for the paths that do clear. It is set
on four code paths and two of them never clear on their own, so a parent cannot distinguish a wait from
a stall by the reason alone. See issue 323 (relates to #323). The verdict was not changed to reflect it.
