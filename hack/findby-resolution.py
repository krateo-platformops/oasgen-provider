#!/usr/bin/env python3
"""Report HOW each RestDefinition's `oasPath` and operation paths resolve against the OAS.

A SECOND script, not a mode of findby-exposure.py: that one is static and reads only
RestDefinition YAML; this one also needs the OAS documents, because resolving a path is
the whole point. Two input contracts, two scripts.

INPUT. RestDefinitions PLUS their OAS ConfigMaps, however your repo ships them (rendered
YAML files, or a directory of them). `helm template <chart>` is NOT a general recipe: for a
composition chart it yields ZERO RestDefinitions, and that run is exactly the empty-
instrument case below -- it would otherwise exit 0.

INPUT POSITIONS. `oasPath` is an input in three places, all walked: spec.oasPath,
spec.resource.verbsDescription[].oasPath (overrides spec.oasPath for that verb only) and
spec.resource.dependentLookups[].oasPath (overrides it for that lookup). Everything under a
top-level `status` is IGNORED: status.oasPath is an OUTPUT the controller wrote at the last
reconcile. It is set on every definition fetched from a cluster and goes stale after an
edit, so counting it would double the denominator and fail a healthy definition.

WHAT IS RESOLVED. Each input oasPath must name a supplied OAS document:
`configmap://<namespace>/<name>/<key>` against a ConfigMap (with metadata.namespace) whose
data key holds an OAS document. Each verb and lookup `path` + `method` is then looked up in
that document EXACTLY, because the controller resolves a path by exact string key
(`Paths.PathItems.Get(path)`); a miss is "path not found" at runtime. Kinds:
  plain  the exact path is a key of `paths` and defines the method directly
  $ref   the exact path is a key whose path item is a `#/...` $ref, and the method is found
         through it (libopenapi follows a path-item $ref; measured, not assumed)
A path that is not an exact key is UNRESOLVED, with a near-miss diagnostic when it differs
from a key only in parameter NAMES. There is deliberately no "close enough" kind.
An exact path that does not define the verb's method is a finding (WRONG METHOD).
An http(s) oasPath is NOT CHECKED: it is never fetched, so it is neither resolved nor
broken, and the run cannot be called clean.

Exit 0 = every oasPath and path resolved, census printed.
Exit 1 = at least one real finding (exact path present, method not defined on it).
Exit 2 = an empty or failed INSTRUMENT, not a clean result: nothing matched, a file could
         not be read, no RestDefinition, no OAS document, no `oasPath` at all (every
         definition n/a), any unresolved oasPath or path, or any NOT CHECKED remote
         document. All are listed; no partial answer is given.

A RestDefinition with no input `oasPath` is NOT APPLICABLE ("n/a"): the precondition is
absent from the data. That is neither resolved nor failed, and never fails the run.
"""
import io, sys, os, glob, re
try:
    import yaml
except ImportError:
    print("needs PyYAML: python3 -m pip install pyyaml", file=sys.stderr)
    sys.exit(2)

KINDS = ("plain", "$ref")

def find_oaspaths(node, where, out):
    """Deep walk: every `oasPath` key at any depth -> (location, value)."""
    if isinstance(node, dict):
        for k, v in node.items():
            here = "%s.%s" % (where, k) if where else k
            if k == "oasPath":
                out.append((here, v))
            find_oaspaths(v, here, out)
    elif isinstance(node, list):
        for i, v in enumerate(node):
            find_oaspaths(v, "%s[%d]" % (where, i), out)

def input_oaspaths(rd):
    """oasPath in input positions only: the whole definition EXCEPT top-level `status`."""
    out = []
    find_oaspaths({k: v for k, v in rd.items() if k != "status"}, "", out)
    return out

def load_docs(path):
    raw = io.open(path, encoding="utf-8").read()
    try:
        return list(yaml.safe_load_all(io.StringIO(raw)))
    except yaml.YAMLError as exc:
        if "{{" in raw and "}}" in raw:
            raise ValueError("does not parse as YAML and contains {{ }} -- this looks like "
                             "an unrendered Helm template. Render it first.") from exc
        raise

def norm(p):
    return re.sub(r"\{[^}/]*\}", "{}", p)

def pointer(doc, ref):
    cur = doc
    for part in ref[2:].split("/"):
        part = part.replace("~1", "/").replace("~0", "~")
        if not isinstance(cur, dict) or part not in cur:
            return None
        cur = cur[part]
    return cur

def resolve_path(oas, path, method):
    """-> (outcome, detail). outcome: plain | $ref | wrong-method | unresolved."""
    paths = oas.get("paths") if isinstance(oas, dict) else None
    if not isinstance(paths, dict):
        return "unresolved", "the document has no `paths`"
    if path not in paths:
        near = sorted(k for k in paths if norm(k) == norm(path))
        if near:
            return "unresolved", ("no exact key; `%s` differs only in a parameter name, and the "
                                  "controller resolves by exact string, so this is `path not "
                                  "found` at runtime" % near[0])
        return "unresolved", "no exact key in the OAS document"
    item = paths[path]
    if isinstance(item, dict) and isinstance(item.get("$ref"), str) and item["$ref"].startswith("#/"):
        tgt = pointer(oas, item["$ref"])
        if isinstance(tgt, dict) and method in tgt:
            return "$ref", ""
        return "wrong-method", "path item is a $ref; it does not define %s" % method.upper()
    if isinstance(item, dict) and method in item:
        return "plain", ""
    return "wrong-method", "the exact path exists but does not define %s" % method.upper()

def doc_for(val, oas_index):
    """-> ('doc', parsed) | ('remote', None) | ('missing', None)."""
    if isinstance(val, str) and re.match(r"^https?://", val):
        return "remote", None
    m = re.match(r"^configmap://([^/]+)/([^/]+)/(.+)$", val) if isinstance(val, str) else None
    d = oas_index.get(m.groups()) if m else None
    return ("doc", d) if d is not None else ("missing", None)

def check(rd, oas_index):
    """-> (state, rows). state is 'na' (no input oasPath) or 'checked'.
    rows = (kind, location, label, detail). kind: document | remote | unresolved |
    wrong-method | plain | $ref. label 'oasPath' marks a document row; others are operations."""
    found = input_oaspaths(rd)
    if not found:
        return "na", []
    rows = []
    for loc, val in found:
        what, _ = doc_for(val, oas_index)
        if what == "doc":
            rows.append(("document", loc, "oasPath", val))
        elif what == "remote":
            rows.append(("remote", loc, "oasPath", "%s is a remote document, not fetched" % val))
        else:
            rows.append(("unresolved", loc, "oasPath", repr(val)))
    spec = rd.get("spec") or {}
    res = spec.get("resource") or {}
    ops = [("verb[%d]" % i, v) for i, v in enumerate(res.get("verbsDescription") or [])]
    ops += [("lookup[%d]" % i, v) for i, v in enumerate(res.get("dependentLookups") or [])]
    for tag, op in ops:
        if not isinstance(op, dict) or "path" not in op:
            continue
        method = str(op.get("method", "GET" if tag.startswith("lookup") else "")).lower()
        label = "%s %s %s" % (tag, method.upper(), op["path"])
        what, doc = doc_for(op.get("oasPath", spec.get("oasPath")), oas_index)
        if what == "remote":
            rows.append(("remote", tag, label, "remote document, not fetched"))
        elif what == "doc":
            kind, detail = resolve_path(doc, op["path"], method)
            rows.append((kind, tag, label, detail))
        # 'missing' is already listed as an unresolved oasPath row.
    return "checked", rows

def main(argv):
    targets = []
    for a in (argv or ["."]):
        targets += sorted(glob.glob(os.path.join(a, "**", "*.yaml"), recursive=True)) \
                   if os.path.isdir(a) else [a]
    if not targets:
        print("no YAML files matched -- that is an empty INSTRUMENT, not a clean result")
        return 2
    rds, oas_index, bad = [], {}, []
    for t in targets:
        try:
            docs = load_docs(t)
        except Exception as e:                      # noqa: BLE001
            bad.append("%s: %s" % (t, e)); continue
        for d in docs:
            if not isinstance(d, dict):
                continue
            if d.get("kind") == "RestDefinition":
                rds.append(d)
            elif d.get("kind") == "ConfigMap":
                md = d.get("metadata") or {}
                for key, text in (d.get("data") or {}).items():
                    try:
                        parsed = yaml.safe_load(text) if isinstance(text, str) else None
                    except yaml.YAMLError:
                        continue
                    if isinstance(parsed, dict) and ("openapi" in parsed or "swagger" in parsed):
                        oas_index[(md.get("namespace", ""), md.get("name", ""), key)] = parsed
    counts = dict((k, 0) for k in KINDS)
    ops = wrong = unresolved = remote = docs_ok = docs_total = 0
    for rd in rds:
        name = (rd.get("metadata") or {}).get("name", "?")
        state, rows = check(rd, oas_index)
        if state == "na":
            print("  n/a         %-14s no oasPath anywhere -- check not applicable" % name)
            continue
        for kind, loc, label, detail in rows:
            is_doc = label == "oasPath"
            if is_doc:
                docs_total += 1
            else:
                ops += 1
            if kind == "document":
                docs_ok += 1
                print("  resolved    %-14s %s -> %s" % (name, loc, detail))
            elif kind == "remote":
                remote += 1
                print("  NOT CHECKED %-14s %s %s (remote document, not fetched)"
                      % (name, loc, "" if not is_doc else detail.split(" is ")[0]))
            elif kind == "unresolved":
                unresolved += 1
                print("  UNRESOLVED  %-14s %s %s (%s)" % (name, label, loc if is_doc else "", detail))
            elif kind == "wrong-method":
                wrong += 1
                print("  WRONG METHOD %-13s %s: %s" % (name, label, detail))
            else:
                counts[kind] += 1
                print("  %-11s %-14s %s" % (kind, name, label))
    print()
    print("  %d file(s) read, %d unreadable, %d RestDefinition(s), %d OAS document(s) supplied"
          % (len(targets) - len(bad), len(bad), len(rds), len(oas_index)))
    print("  oasPath documents resolved: %d of %d" % (docs_ok, docs_total))
    print("  operation paths resolved: %d of %d  (plain %d, $ref %d), %d wrong method"
          % (sum(counts.values()), ops, counts["plain"], counts["$ref"], wrong))
    print("  not checked (remote document, never fetched): %d" % remote)
    for b in bad:
        print("  UNREADABLE  %s" % b)
    rc = 2 if bad else 0
    if not rds:
        print("  0 RestDefinitions -- that is an empty INSTRUMENT, not a clean result. Check you "
              "passed RestDefinitions (`helm template` of a composition chart yields none).")
        rc = 2
    if rds and docs_total == 0:
        print("  0 oasPath keys across %d RestDefinition(s) -- that is an empty INSTRUMENT, not a "
              "clean result: every definition is n/a." % len(rds))
        rc = 2
    if not oas_index:
        print("  0 OAS documents -- that is an empty INSTRUMENT, not a clean result. Supply the "
              "OAS ConfigMaps alongside the RestDefinitions.")
        rc = 2
    if unresolved:
        print("  %d unresolved path(s) listed above -- an instrument failure, not a clean "
              "result; no partial answer is given." % unresolved)
        rc = 2
    if remote:
        print("  %d remote document(s) NOT CHECKED: this tool fetches nothing, so those are "
              "neither resolved nor broken -- exit 2 because the run cannot be called clean." % remote)
        rc = 2
    if rc:
        return rc
    return 1 if wrong else 0

if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
