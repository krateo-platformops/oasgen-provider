# Condition reasons: the machine-readable table

`ready-reasons.json` lists every condition reason `rest-dynamic-controller` and its runtime
(`unstructured-runtime`, pinned in `go.mod`) can write, with the condition `type` and `status` it is
written with, who writes it, and what a parent should conclude from it.

It exists so a consumer can test its handling against the code instead of against a hand-kept list.
`docs/rdc-ready-reasons.md` (repo root `docs/`) is the prose companion; this file is the data.

## The staleness test owns it

`TestReadyReasonsTableIsComplete` (`internal/controllers/condition/ready_reasons_table_test.go`)
enumerates the reasons from the code and fails when the table disagrees: a reason added, removed, or
written with a different `type`, `status` or `writer`. `verdict` and `terminal` are judgements, not
derivable from code; the test checks their shape and pins the verdicts the maintainers have decided.

Do not edit the JSON by hand to "fix" a failure without reading what the test says the code does.

The table opens with a `_census` block, the denominator: `files_eligible` (every non-test `.go` file of
this module, and of the runtime's `pkg/`, as `go list` counts them, including files excluded by build
tags) and `files_searched` (what the census arms parsed). The test fails when they differ and when
either disagrees with the table, so adding any `.go` file to those trees requires re-confirming the
table and updating the two numbers.

## Fields

| field | meaning |
|---|---|
| `reason` | the literal string in the condition |
| `type` | the condition Type it is written on |
| `status` | `True`, `False`, or `Unknown` (two runtime rows) |
| `verdict` | `healthy`, `converging`, `failed`, or `unevaluated` |
| `terminal` | true when only a definition change clears it |
| `clearsBy` | what clears a reason that is not `True`: `controller`, `spec`, `outside` or `deliberate` (see below). ABSENT on a `True` row, and absent on the rows listed in `_undetermined` |
| `writer` | `RDC` if the literal is defined here, `runtime` if in `unstructured-runtime` |

`writer` says who DEFINES the reason, not who calls it: this controller also sets the runtime's
`Unavailable`, `Creating`, `Available` and `Deleting` itself.

## Shape (migrated to the v1 shape, pending validation by the authn session)

* The top level carries `writer` (`RDC`: whose file this is), `reasons`, `_nonReadyRows`, `_census`,
  `_fields`, `_undetermined`. A reader ignores every `_`-prefixed key.
* `reasons` is **Ready-only by definition**: a consumer may reject any row in it whose `type` is not `Ready`
  (28 rows). Every other row (`Synced`, `Observed`, `ResolverDigestRecorded`, `UpdateBodyComplete`; 17 rows)
  lives in `_nonReadyRows` with the same key shape and its real `type`, so that a later schema version that
  admits non-Ready types is a move and not a rewrite. The census test reads both sections.
* `clearsBy` is present if and only if `status != "True"` (37 rows across both sections), with one exception
  stated below. The vocabulary is shared with every other writer's file:
  * `controller`: a later pass can clear it with nothing else changing (retries, backoff, convergence).
  * `spec`: needs an edit to a Krateo object's spec, this object or one it is defined by (a RestDefinition
    edit counts for a reason written on a generated CR).
  * `outside`: needs a change outside Krateo objects: the remote API's state, a credentials Secret's content,
    network, DNS, cert, an external system's permission.
  * `deliberate`: the intended resting state; nothing should clear it.
* **`_undetermined`** lists the rows (19) whose `clearsBy` the code that writes the reason does not settle,
  each with one sentence on why. They carry no `clearsBy` rather than a guess, so for them "present iff not
  `True`" does not hold; the test asserts that exact set. Typical causes: one reason with two real remedies
  in different classes (`CreateFailed`: change the allowlist, which is `outside`, or name a permitted host
  in the definition, which is `spec`), a cause the reason does not constrain (`ObserveFailed`,
  `ReconcileError`), and a remedy that is an annotation edit, which the `spec` definition does not cover.
* `Unavailable` is `controller` (converging) although plumbing's terminal table still lists it as terminal
  until the switch ships.

## `type` must be `Ready` for a parent rollup to see the reason

A parent rolling up child health reads the child's `Ready` condition. A reason on any other type is
invisible to it, whatever it says. `Observed` (`ResponseObtained`, `NoResponseBody`),
`ResolverDigestRecorded` (`DigestRecorded`, `DigestFieldAbsent`), `UpdateBodyComplete` (the update-body prune report, issue 972: deliberately NOT on `Ready`, because a prune is a steady state and an unmapped not-True `Ready` reason holds a parent at Creating indefinitely) and every `Synced` row therefore have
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
  endpoint, so `terminal` is false.

* `Unknown` is the one status for which `unevaluated` is legitimate on a `Ready` row: it means the
  controller has no information about readiness, and asserting `converging` would claim progress. A
  `Ready` row with status `True` or `False` must carry a verdict; the test enforces both halves.
* `Ready/ObserveFailed` (`unevaluated`) and `Ready/ReconcilePaused` (`healthy`) are shared with a
  downstream consumer's own table. `ObserveFailed` was settled there by the repo owner; `ReconcilePaused`
  was independently confirmed against it and matches. Both are pinned in the test. Neither is ours alone
  to change. `Synced/ReconcilePaused` is `unevaluated` and informational: the consumer reads `Ready` only.

## `Pending` is ambiguous

`Pending` is `converging` in the table, and that is the verdict for the paths that do clear. It is set
on four code paths and two of them never clear on their own, so a parent cannot distinguish a wait from
a stall by the reason alone. See issue 323 (relates to #323). The verdict was not changed to reflect it.
