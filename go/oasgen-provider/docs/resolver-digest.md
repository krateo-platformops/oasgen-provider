# The resolver digest and its key

A generated controller detects that a value it resolves from a referenced Secret has changed, so that a
change to a credential is pushed to the vendor and a change to nothing is not. It does that by recording
a fingerprint of the resolved values in `.status.resolvedResolversDigest` on each custom resource and
comparing it on the next pass.

## Why there is a key at all

The fingerprint is an HMAC, not a plain hash, and the key is per generated controller.

Without a key, the same value produces the same digest everywhere, so the digest on a CR is a
brute-forceable statement about the value it covers: a short or guessable credential can be confirmed by
anyone who can `get` that CR, and two controllers resolving the same Secret produce the same digest,
which correlates them. With a key, a digest is meaningful only to the controller that wrote it.

## Where the key lives

| | |
|---|---|
| Secret name | `<restdefinition-name>-controller-digest-key` |
| Namespace | the generated controller's namespace |
| Entry | `key`, 32 random bytes |
| Created by | the provider, **create-if-absent, never rewritten** |
| Read by | that one controller, `get` **by name** |

The digest is written as `v2:<key-id>:<hmac>`, where the key id is derived from the key itself. A
controller can therefore tell "a digest I wrote" from "a digest written under a different key" without
holding the other key.

## The two rights it needs, which are in two different files

Both halves are required, and granting only one leaves the feature inert in a way that looks healthy:

- the **provider** needs `get` and `create` on secrets (`helm/oasgen-provider/templates/clusterrole.yaml`).
  `create` cannot be narrowed by `resourceNames`, because the name is in the request body rather than the
  path, so the verb set is the only available narrowing — in particular it has no `update`, `patch` or
  `delete`, since a key the provider could overwrite is a key every resource would adopt again.
- the **controller** needs `get` on that one Secret by name
  (`helm/oasgen-provider/assets/rdc/rbac/role.yaml`).

1.22.0-rc1 shipped with the second grant and without the first. The provider's `Get` succeeded, its
`Create` was refused, and `Observe` failed before the Deployment was touched — so on an upgrade **every**
generated controller silently stayed on its previous image while the provider itself reported healthy.

## What an operator sees

| Condition `ResolverDigestRecorded` | Meaning |
|---|---|
| `DigestRecorded` | normal: the fingerprint is recorded and compared |
| `AdoptedWithoutComparison` | the recorded digest could not be compared with this controller's current one, so the current values were taken as the baseline without being compared. Changes from now on are compared |
| `DigestKeyUnavailable` | the controller cannot read its key, so a change to a referenced Secret will **not** be detected for this resource. Resolving, creating and updating are unaffected |
| `DigestFieldAbsent` | the CRD does not declare the status field, so nothing can be recorded |

`DigestKeyUnavailable` clears by itself once the key is readable again — restore the grant and the next
pass reports `DigestRecorded`. No restart and no spec edit is needed. It can only appear in a controller
process that has **never** read the key: the key is read once and kept for the process's life, so
revoking the grant on a running controller changes nothing until it restarts.

## If the key Secret is deleted, the provider recreates it

The provider treats an absent key Secret as drift and creates a new one. **The new key is not the old
key**, and that has a consequence worth knowing before you delete one:

- A controller already running **keeps the key it holds in memory** and carries on detecting changes
  normally. It never reads the Secret again while that process lives.
- At its next restart it reads the new key. Every digest recorded under the old key then fails to match
  and **every resource of that kind adopts once** — one adoption each, reported as
  `AdoptedWithoutComparison`, no vendor writes. From then on comparison resumes as usual.
- For the duration of that single adopting pass, a real change to a referenced value is taken as the new
  baseline rather than compared, so it is not pushed. One pass, per resource.

In other words: deleting the key Secret is recoverable and costs one adoption per resource, not a storm
of writes. It is not free either, so there is no reason to do it deliberately.

**The one change that can be missed.** A value that changes after the controller's last pass under the
old key, and before its first pass under the new one, is **adopted rather than sent**. The adoption takes
the current value as the baseline without comparing it, so that particular change never reaches the
vendor, and no later pass will send it either — from the vendor's point of view nothing happened.

This is not special to a deleted key: it is the cost of **any** adoption, including the one every resource
performs when upgrading from a version that recorded unkeyed digests. One pass, per resource, and only
for a change made inside that window.

If a referenced value was changed around the time of the upgrade or of the restart, do not rely on
detection for that change. Wait until the resource's `ResolverDigestRecorded` condition shows
`AdoptedWithoutComparison`, then set a value that **differs** from the current one. **Writing the same
value again is not a change and sends nothing.**

Both halves of that are easy to get wrong, and the first version of this paragraph got both:

- **`DigestRecorded` does not arrive on its own after an adoption.** A successful pass deliberately does
  not overwrite `AdoptedWithoutComparison`, because a skipped comparison is a fact about that resource
  rather than a transient state. Measured by a consumer: twenty minutes and many passes after an upgrade,
  resources still reported `AdoptedWithoutComparison`. Waiting for `DigestRecorded` means waiting forever.
  (`DigestRecorded` *does* arrive after a key outage that was actually reported — that episode supersedes
  an earlier adoption.)
- **Re-writing the same value is not a change.** The adoption already took that value as the baseline, so
  its fingerprint matches and nothing is sent. Up to 1.21.0 any write to the Secret would have pushed it,
  which is precisely what this release stops.

**For a credential, do not use the two-step.** Setting another value, waiting for it to be sent, and then
setting the one you want means **the vendor holds a password nobody intends** for as long as that takes —
which can lock someone out, or leave a working password that was never chosen. It is a correct way to
make the fingerprint differ and a poor way to treat a credential. Raised by a consumer session; it was in
an earlier version of this paragraph and should not have been.

A deliberate push is the right remedy when the value in the Secret is already the one you want: it sends
what is there without going through a value you do not want. Once the controller has restarted and the
resource is `Ready`:

```
kubectl patch <plural>.<group> <name> -n <namespace> \
  --subresource=status --type=merge \
  -p '{"status":{"resolvedResolversDigest":"v2:force"}}'
```

Exactly one write, with the value already in the Secret, and the correct digest stands in the field again
afterwards. It needs `patch` on the resource's **`/status`** subresource — `patch` on the resource alone
is refused, and that refusal looks like the feature not working. Measured on both 1.21.0 and 1.22.0, so
it is the same remedy on either side of the upgrade.

**What does NOT push, from 1.22.0 on.** On 1.21.0 the second row behaves differently -- a bare
64-digit hex that is not the computed digest IS a push there -- so do not use this table against a
cluster that has not been upgraded yet.

All three are adopted silently, with no write and no
error — the field is simply filled in again, which looks exactly like success:

| what you put in the field | what happens |
| --- | --- |
| empty, or the field removed | nothing is sent; the digest is refilled |
| a bare 64-digit hex value | nothing is sent; adopted |
| a well-formed `v2` digest under another key id | nothing is sent; adopted |

Clearing the field is the obvious thing to try — it is what the way-back script does — and it is one of
the three that does nothing. "`v2:force`" works because a value that is neither empty, nor a legacy
digest, nor keyed under a known id is read as a rotation.

Measured on resources in a steady state. Not measured during an outage or part-way through an upgrade.

This was found on a cluster: before it was fixed, a deleted key Secret was **never** recreated. Observe
dry-runs its create, which succeeds without creating anything, so the rendered output was identical with
the Secret present or absent and no drift was ever reported. A running controller kept working on its
cached key and nothing looked wrong until the next restart, at which point every resource of the kind
reported `DigestKeyUnavailable` pointing at a Secret nothing would ever bring back.

## The key Secret outlives its RestDefinition

Deleting a RestDefinition does **not** delete its key Secret. One Secret named
`<restdefinition-name>-controller-digest-key` is left behind per deleted RestDefinition.

That is deliberate. A CR of the kind can outlive its definition, and a RestDefinition recreated under the
same name must still be able to compare the digests already recorded under that key; deleting it would
turn every surviving CR into an adoption, and an adoption takes its baseline without comparing, so one
real change per CR would go undetected in that pass.

The leftover is a random 32-byte value that is no longer a key to anything. **It is safe to delete by
hand once you are sure no CR of that kind remains, and once the RestDefinition itself is gone** — while
the RestDefinition exists the provider will simply create a new one, with the consequences in the section
above. It is written down here because a namespace that
never looks empty is otherwise a small mystery for whoever cleans up.
