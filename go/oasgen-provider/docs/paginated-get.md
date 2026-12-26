# A `get` that mirrors a whole collection

A read-only kind whose status is a list of everything the caller may see — every repository, every request,
every permission — needs a `get` that reads **past the first page**. This describes how to declare one and,
more importantly, what it does when it cannot finish.

Issue 1379. **Available from 1.25.0.** On 1.23.0 and 1.24.0 a `pagination` block on a `get` is refused
by the CRD itself — their rule is `self.action == 'findby' || !has(self.pagination)` — so a definition
written against this page will not be admitted on those versions.

## Declaring it

```yaml
verbsDescription:
  - action: get
    method: GET
    path: /organizations/{id}/requests
    itemsPath: .requests            # REQUIRED for a paginated get
    pagination:
      type: continuationToken
      continuationToken:
        request:  { tokenIn: query,  tokenPath: "page[after]" }
        response: { tokenIn: body,   tokenPath: ".meta.after_cursor", hasMorePath: ".meta.has_more" }
        maxPages: 20                # REQUIRED for a paginated get
```

Two fields are required here that are not required for a `findby`:

- **`itemsPath`.** It is both where each page's items are read FROM and where the joined list is written
  BACK. A findby can infer an unambiguous array because it only needs something to compare against; a get
  *publishes* the shape, so inferring it would make the published envelope a guess.
- **`maxPages`.** Optional for a findby on `continuationToken`, because token absence ends that walk and a
  match ends it sooner. A collecting get has neither escape: it never exits early and it accumulates every
  item it reads.

Both are checked when the RestDefinition is processed, and refused again at runtime. They are **not** CRD
validations: pagination is embedded at two schema paths, so one rule there is instantiated several times,
and a rule of that shape once put the schema 1.043092x over the apiserver's CEL cost budget — which makes
the apiserver refuse the CustomResourceDefinition, so `helm install` fails and the provider never comes up.

`identifiersMatchPolicy` stays findby-only.

## What is published

The pages are joined into **one body**: the last page's envelope, with `itemsPath` holding every item in the
vendor's order. The items keep the vendor's shape — they are not reshaped per item, because that step
exists to compare an item against the CR, which is meaningless when the items *are* the payload.
`responseTransform`, if declared, runs **once** on the joined body.

An empty collection that ended is **an empty array**, not an error.

## What happens when the walk cannot finish

**Nothing is published.** The previously published list stays exactly as it was, and a first read that could
not finish leaves the status **absent** — which is a different state from an empty array, and deliberately
so. A short list that looks complete is worse than no list at all.

The walk is not finished if the page bound is reached, a later page errors, a body cannot be parsed, or a
declared end signal is missing. Two condition reasons say which:

| reason | situation |
| --- | --- |
| `PaginationIncompleteAtMaxPages` | the collection is longer than the declared `maxPages` |
| `PaginationPageUnreadable` | a page could not be read: an error, or a missing or unreadable end signal |

Both set `Ready=False` and **neither is terminal**: the evidence is one response, so a later pass may
succeed with nothing edited. A wait over either is slower to fail and never wrong.

A **404 on the first page** keeps its existing meaning for a `get` — the collection is not there. A **404 on
a later page** is an unfinished walk, because the collection demonstrably existed a page ago; it is
deliberately *not* reported as not-found, since the reconciler answers not-found by creating.

## What does not change

A `get` with **no** `pagination` block takes the identical code path it always has — not an equivalent one.
A get whose response body happens to be a JSON array is still projected as a single object, which is what
existing definitions rely on. `itemsPath` alone does not switch collecting on: the field is already accepted
on a get today, where it does nothing, so treating its presence as the trigger would change the meaning of
definitions that are already deployed.

## Limits worth knowing before you rely on it

- The whole collection is held in memory while the walk runs, and published in one object. A collection
  that does not fit in an etcd object will fail at the write, not at the read. `maxPages` is the bound you
  have; choose it against the object size, not only against patience.
- The envelope's non-item fields come from the **last** page. A vendor whose envelope carries a per-page
  number reports that page's value.
