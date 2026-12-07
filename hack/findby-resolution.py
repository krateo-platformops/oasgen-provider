#!/usr/bin/env python3
"""Report HOW each RestDefinition's `oasPath` and verb paths resolve against the OAS.

A SECOND script, not a mode of findby-exposure.py: that one is static and reads only
RestDefinition YAML; this one also needs the OAS documents, because resolving a path is
the whole point. Two input contracts, two scripts.

INPUT. RestDefinitions PLUS their OAS ConfigMaps, however your repo ships them (rendered
YAML files, or a directory of them). `helm template <chart>` is NOT a general recipe: for a
composition chart it yields ZERO RestDefinitions, and that run is exactly the empty-
instrument case below -- it would otherwise exit 0.

WHAT IS RESOLVED. Every `oasPath` key found ANYWHERE in a RestDefinition (deep walk, no
hardcoded shape) must name a supplied OAS document: `configmap://<namespace>/<name>/<key>`
against a ConfigMap (with metadata.namespace) whose data key holds an OAS document. Then
every verb in spec.resource.verbsDescription[] (using its own `oasPath` if it has one, else
spec.oasPath) has its `path` + `method` resolved inside that document. Kinds, in order:
  plain       the literal path is a key of `paths` and defines the verb's method
  path-level  the path item matches only after ignoring template-variable NAMES
              ({id} vs {thingId}); the same entry, spelled differently
  $ref        the path item is a `$ref` (to `#/...`) and the method is found through it
A path matching more than one distinct entry is AMBIGUOUS -- a real finding (exit 1).

Exit 0 = every oasPath and verb path resolved, census printed.
Exit 1 = at least one real finding (ambiguous resolution).
Exit 2 = an empty or failed INSTRUMENT, not a clean result: nothing matched, a file could
         not be read, no RestDefinition, no OAS document, no `oasPath` at all (every
         definition n/a), or ANY unresolved oasPath / verb
         path (all are listed). The script never guesses and never reports a partial map.

A RestDefinition with no `oasPath` anywhere is NOT APPLICABLE ("n/a"): the precondition is
absent from the data. That is neither resolved nor failed, and never fails the run.
"""
import io, sys, os, glob, re
try:
    import yaml
except ImportError:
    print("needs PyYAML: python3 -m pip install pyyaml", file=sys.stderr)
    sys.exit(2)

KINDS = ("plain", "path-level", "$ref")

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

def resolve_verb(oas, path, method):
    """-> (kind|None, ambiguity note|None). kind None = unresolved."""
    paths = oas.get("paths") if isinstance(oas, dict) else None
    if not isinstance(paths, dict):
        return None, None

    def defines(item):
        if not isinstance(item, dict):
            return None
        if isinstance(item.get("$ref"), str) and item["$ref"].startswith("#/"):
            tgt = pointer(oas, item["$ref"])
            return "$ref" if isinstance(tgt, dict) and method in tgt else None
        return "direct" if method in item else None

    if path in paths:
        d = defines(paths[path])
        return ({"direct": "plain", "$ref": "$ref"}.get(d), None)
    hits = [k for k in paths if norm(k) == norm(path) and defines(paths[k])]
    if len(hits) > 1:
        return "path-level", "matches %d entries: %s" % (len(hits), ", ".join(sorted(hits)))
    if hits:
        return ("$ref" if defines(paths[hits[0]]) == "$ref" else "path-level"), None
    return None, None

def doc_for(val, oas_index):
    m = re.match(r"^configmap://([^/]+)/([^/]+)/(.+)$", val) if isinstance(val, str) else None
    return oas_index.get(m.groups()) if m else None

def check(rd, oas_index):
    """-> (state, rows). state is 'na' (no oasPath anywhere) or 'checked'.
    rows = (kind, location, label, detail); kind in KINDS, 'document', 'unresolved', 'ambiguous'."""
    found = []
    find_oaspaths(rd, "", found)
    if not found:
        return "na", []
    rows = []
    for loc, val in found:
        if doc_for(val, oas_index) is None:
            rows.append(("unresolved", loc, "oasPath", repr(val)))
        else:
            rows.append(("document", loc, "oasPath", val))
    spec = rd.get("spec") or {}
    for i, verb in enumerate((spec.get("resource") or {}).get("verbsDescription") or []):
        if not isinstance(verb, dict) or "path" not in verb:
            continue
        doc = doc_for(verb.get("oasPath", spec.get("oasPath")), oas_index)
        if doc is None:
            continue            # already listed as an unresolved oasPath, or no oasPath
        method = str(verb.get("method", "")).lower()
        label = "verb[%d] %s %s" % (i, method.upper(), verb["path"])
        kind, note = resolve_verb(doc, verb["path"], method)
        if note:
            rows.append(("ambiguous", "verb[%d]" % i, label, note))
        elif kind is None:
            rows.append(("unresolved", "verb[%d]" % i, label, "not in the OAS document"))
        else:
            rows.append((kind, "verb[%d]" % i, label, ""))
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
    verbs = ambiguous = unresolved = docs_ok = docs_total = 0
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
                verbs += 1
            if kind == "document":
                docs_ok += 1
                print("  resolved    %-14s %s -> %s" % (name, loc, detail))
            elif kind == "unresolved":
                unresolved += 1
                print("  UNRESOLVED  %-14s %s %s (%s)" % (name, label, loc if is_doc else "", detail))
            elif kind == "ambiguous":
                ambiguous += 1
                print("  AMBIGUOUS   %-14s %s: %s" % (name, label, detail))
            else:
                counts[kind] += 1
                print("  %-11s %-14s %s" % (kind, name, label))
    print()
    print("  %d file(s) read, %d unreadable, %d RestDefinition(s), %d OAS document(s) supplied"
          % (len(targets) - len(bad), len(bad), len(rds), len(oas_index)))
    print("  oasPath documents resolved: %d of %d" % (docs_ok, docs_total))
    print("  verb paths resolved: %d of %d  (plain %d, path-level %d, $ref %d), %d ambiguous"
          % (sum(counts.values()), verbs, counts["plain"], counts["path-level"],
             counts["$ref"], ambiguous))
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
    if rc:
        return rc
    return 1 if ambiguous else 0

if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
