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

`DigestKeyUnavailable` clears by itself once the key is readable again — restore the Secret or the grant
and the next pass reports `DigestRecorded`. No restart and no spec edit is needed. It can only appear in
a controller process that has **never** read the key: the key is read once and kept for the process's
life, so revoking the grant on a running controller changes nothing until it restarts.

## The key Secret outlives its RestDefinition

Deleting a RestDefinition does **not** delete its key Secret. One Secret named
`<restdefinition-name>-controller-digest-key` is left behind per deleted RestDefinition.

That is deliberate. A CR of the kind can outlive its definition, and a RestDefinition recreated under the
same name must still be able to compare the digests already recorded under that key; deleting it would
turn every surviving CR into an adoption, and an adoption takes its baseline without comparing, so one
real change per CR would go undetected in that pass.

The leftover is a random 32-byte value that is no longer a key to anything. **It is safe to delete by
hand once you are sure no CR of that kind remains.** It is written down here because a namespace that
never looks empty is otherwise a small mystery for whoever cleans up.
