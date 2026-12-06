#!/usr/bin/env python3
"""Report oasgen 1.9.0 findby exposure by PARSING, not grepping.

1.9.0 stops auto-filling a findby's query parameters from same-named spec fields,
silently. An unsuppressed findby can therefore match loosely and adopt another
tenant's object. Four things suppress it -- but all four are plain strings that also
appear in prose, so `grep -c` counts comments and reports COVERED for a definition
that is exposed. That failure direction is the dangerous one, so this parses.

Exit 0 = no exposed findby. Exit 1 = at least one. Exit 2 = a file could not be read
(an unreadable file is NOT absence of a findby).
"""
import io, sys, os, glob
try:
    import yaml
except ImportError:
    print("needs PyYAML: python3 -m pip install pyyaml", file=sys.stderr)
    sys.exit(2)

FINDBY = "findby"

def verb_suppressors(verb):
    """Suppressors that live on the VERB itself. Returns a list of 'name@path'."""
    out = []
    if isinstance(verb.get("queries"), dict) and verb["queries"]:
        out.append("queries@verb")
    for fm in verb.get("fieldMapping") or []:
        if isinstance(fm, dict) and "inQuery" in fm:
            out.append("inQuery@verb.fieldMapping")
            break
    return out

def resource_suppressors(res):
    """Suppressors that live on spec.resource. Only this path counts."""
    out = []
    if res.get("configurationFields"):
        out.append("configurationFields@spec.resource")
    if res.get("excludedSpecFields"):
        out.append("excludedSpecFields@spec.resource")
    return out

def check(path):
    """-> (rows, wrong_path_notes). rows = (kind, verb_index, [suppressors])."""
    rows, notes = [], []
    raw = io.open(path, encoding="utf-8").read()
    # Parse FIRST, then explain a failure -- never the reverse. A rendered definition
    # may legitimately hold `{{ }}` inside a string VALUE (a static `queries` filter
    # often does), so presence of the delimiters says nothing on its own. Only a file
    # that fails to parse AND contains them is a Helm template, and naming that cause
    # matters: a consumer who reads a raw parser error as a broken tool falls back to
    # the grep, which is the outcome this script exists to prevent.
    try:
        docs = list(yaml.safe_load_all(io.StringIO(raw)))
    except yaml.YAMLError as exc:
        if "{{" in raw and "}}" in raw:
            raise ValueError(
                "does not parse as YAML and contains {{ }} -- this looks like an "
                "unrendered Helm template. Render it first, e.g. `helm template <rel> "
                "<chart> [--set ...] > rendered.yaml`, then check that.") from exc
        raise
    for doc in docs:
        if not isinstance(doc, dict) or doc.get("kind") != "RestDefinition":
            continue
        spec = doc.get("spec") or {}
        # The wrong path is plausible and SILENT: spec.configurationFields does not
        # exist, so reading it yields empty and looks like "not affected".
        for key in ("configurationFields", "excludedSpecFields"):
            if spec.get(key):
                notes.append("%s: `spec.%s` is declared, but the suppressor is read from "
                             "`spec.resource.%s` -- this one does NOT suppress" %
                             (os.path.basename(path), key, key))
        res = spec.get("resource") or {}
        kind = res.get("kind") or doc.get("metadata", {}).get("name") or "?"
        res_sup = resource_suppressors(res)
        for i, verb in enumerate(res.get("verbsDescription") or []):
            if not isinstance(verb, dict) or verb.get("action") != FINDBY:
                continue
            rows.append((kind, i, res_sup + verb_suppressors(verb)))
    return rows, notes

def main(argv):
    targets = []
    for a in (argv or ["."]):
        targets += sorted(glob.glob(os.path.join(a, "**", "*.yaml"), recursive=True)) \
                   if os.path.isdir(a) else [a]
    if not targets:
        print("no YAML files matched -- that is an empty INSTRUMENT, not an empty result")
        return 2
    total = exposed = 0
    bad_read = []
    for t in targets:
        try:
            rows, notes = check(t)
        except Exception as e:                      # noqa: BLE001
            bad_read.append("%s: %s" % (t, e)); continue
        for n in notes:
            print("  WRONG PATH  %s" % n)
        for kind, i, sup in rows:
            total += 1
            if sup:
                print("  covered     %-22s verb[%d]  by %s" % (kind, i, ", ".join(sup)))
            else:
                exposed += 1
                print("  EXPOSED     %-22s verb[%d]  no live suppressor" % (kind, i))
    print()
    print("  %d file(s) read, %d findby VERB(s) (not mentions), %d exposed, %d unreadable"
          % (len(targets) - len(bad_read), total, exposed, len(bad_read)))
    for b in bad_read:
        print("  UNREADABLE  %s" % b)
    if bad_read:
        return 2
    return 1 if exposed else 0

if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
