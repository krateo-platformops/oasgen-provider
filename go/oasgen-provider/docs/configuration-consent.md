# Cross-namespace consent for `spec.configurationRef`

A resource's `spec.configurationRef` may name a namespace, and the generated controller follows it. The
controller resolves the Configuration with **its own** rights, not with the rights of whoever created the
resource, so a reference that leaves its namespace is followed whether or not the referring side was ever
meant to reach it. This is issue 1371. The check described here asks Kubernetes, before anything of the
Configuration is read, whether the resource's namespace is allowed to use that one Configuration.

It is **off by default** (`rdc.crossNamespaceConfigurationConsent`). Nothing changes on an existing install
until it is switched on, and switching it on without the grants below refuses cross-namespace references.

## What is and is not checked

| Reference | Reviewed? |
|---|---|
| no `namespace` -- the Configuration beside the resource | no, this is the ordinary case |
| `namespace` equal to the resource's own | no, same case written out |
| `namespace: ""` | no: the read it guards is a cluster-scoped request that no Configuration answers, while an empty namespace in a review means *every* namespace. Reviewing it would ask a wider question than the read |
| a different namespace, switch off | no |
| a different namespace, switch on | **yes** |

## The grant

In the **Configuration's** namespace, a Role granting `use` on that one Configuration, bound to the
consuming namespace's service accounts:

```yaml
kind: Role
metadata: { namespace: <configuration namespace> }
rules:
  - apiGroups: ["<your api group>"]
    resources: ["<kind-lowercase>configurations"]
    resourceNames: ["<configuration name>"]
    verbs: ["use"]
---
kind: RoleBinding
metadata: { namespace: <configuration namespace> }
subjects:
  - kind: Group
    name: system:serviceaccounts:<consuming namespace>
    apiGroup: rbac.authorization.k8s.io
```

`use` is not a verb the API server itself enforces on a custom resource -- nothing is refused by RBAC
because of it. It is read only by this check, which is why the check is what refuses, and why the switch
and the grant have to be rolled out together.

Verify one before switching over, from a namespace you administer:

```
kubectl auth can-i use <kind-lowercase>configurations/<name> -n <configuration namespace> \
  --as=system:serviceaccount:<consuming namespace>:default \
  --as-group=system:serviceaccounts:<consuming namespace>
```

## Three decisions worth knowing

**The subject is the namespace, not the person.** Almost every such resource is created by Krateo's own
machinery rather than by a person, so "may its creator use this?" would be a question about a service
account that already holds broad rights -- the same problem one level up. The namespace is the only subject
present on every path. The consequence is deliberate: the grant covers **every** service account of the
consuming namespace, and two people who can both create resources there are not told apart. The namespace
is the unit of consent.

**A right is checked, not a field on the Configuration.** A consent field would have to be read, so
"no such Configuration" and "it exists but has not consented" would arrive on different code paths and be
answered differently -- which tells a caller whether a Configuration they may not use exists. A
`SubjectAccessReview` never reads the object, so that cannot happen by construction rather than by
discipline.

**The review happens before the read, and that position is the property.** Below the read, the check would
still refuse the right references while the read's own `NotFound` started answering the question the
refusal withholds. A refusal therefore names neither the Configuration nor its namespace, and reads the
same whether it is absent, present without consent, or consented to somebody else. An operator who
administers the namespace gets the specific answer from `kubectl auth can-i` instead.

## It fails closed

If the review cannot be made at all -- the controller has no right to create one, the API server is
unreachable -- the reference is **refused**, not allowed. A consent check that opens on its own error is
not a consent check, because the cheapest way past it would be to break it. That error is deliberately
distinguishable from a refusal, because its fix is a grant on the **controller** rather than on the
namespace: the generated ClusterRole needs `create` on `subjectaccessreviews` in `authorization.k8s.io`,
which ships with this change.

## Rolling it out

1. Leave the switch off. Find which resources name a Configuration outside their own namespace.
2. Write a Role and RoleBinding per consuming namespace, as above.
3. Check each with `kubectl auth can-i`, which answers without the switch being on.
4. Switch on. A reference that was missed is refused, and reverting the value restores the previous
   behaviour without a restart of anything else.
