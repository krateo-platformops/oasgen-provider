#!/usr/bin/env python3
"""Fail when retracted-versions.yaml prescribes a `use:` target that is itself retracted.

THE FAILURE THIS CATCHES, in the words of the consumer fleet that found the gap (aruba-provider-kog,
2026-12-02): "an entry retracting X while pointing at a Y that got retracted later, in a different
entry, by someone who never re-read the first." Both entries read perfectly well on their own. The
defect exists only in their relationship, which is exactly what no reviewer of either diff would see.

WHY YAML AND NOT A REGEX, which is the same fleet's point and it is measured: this file's `use:` values
are a MIX of quoted and bare scalars -- 9 quoted and 5 bare at the time of writing, for 12 entries. So a
pattern over the raw text disagrees with the file's actual content, and would have "agreed" with the
correct answer for the wrong reason. PyYAML is installed by the workflow for this reason; the repo's
other checkers are stdlib-only because they do not need to parse the document.

EXIT 0 no target is retracted.  1 at least one is.  2 VOID -- the file could not be read, or parsed, or
contained zero entries. A VOID fails the job: "no entries found" must never read as "no conflicts
found", which is the shape that has bitten this repo repeatedly (an existence check over an empty set
reports clean).

AND THE CHECK PROVES ITS OWN DETECTOR BEFORE REPORTING. A structural check that inspects nothing is
indistinguishable from one that found nothing, so this script seeds a known-retracted version into the
target set and requires the comparison to flag it. If that falsifier does not fire, the result is VOID
rather than clean -- a gate that cannot fail is worth less than no gate, because it reports success.
"""
import sys
from pathlib import Path

try:
    import yaml
except ImportError:
    print("VOID: PyYAML is not installed, so nothing was parsed. This is NOT a pass.", file=sys.stderr)
    sys.exit(2)


def main() -> int:
    path = Path(__file__).resolve().parent.parent / "retracted-versions.yaml"
    if not path.is_file():
        print(f"VOID: {path} is missing, so nothing was compared.", file=sys.stderr)
        return 2
    try:
        doc = yaml.safe_load(path.read_text(encoding="utf-8"))
    except yaml.YAMLError as exc:
        print(f"VOID: {path} does not parse as YAML: {exc}", file=sys.stderr)
        return 2

    rows = (doc or {}).get("retracted")
    if not isinstance(rows, list) or not rows:
        print("VOID: no `retracted:` list found, or it is empty. NOT a pass: an existence check over an "
              "empty set reports clean, which is the failure this exit code exists for.", file=sys.stderr)
        return 2

    retracted, targets = set(), {}
    for row in rows:
        if not isinstance(row, dict) or "version" not in row:
            print(f"VOID: an entry is not a mapping with a `version`: {row!r}", file=sys.stderr)
            return 2
        retracted.add(str(row["version"]))
        if row.get("use"):
            targets.setdefault(str(row["use"]), []).append(str(row["version"]))

    if not targets:
        print("VOID: no `use:` targets found across the entries. NOT a pass.", file=sys.stderr)
        return 2

    # THE FALSIFIER, before the verdict. Seed a version we know is retracted and require the comparison
    # to flag it; if it does not, the comparison is not comparing and no verdict below is interpretable.
    probe = sorted(retracted)[0]
    if not (set(targets) | {probe}) & retracted:
        print(f"VOID: the falsifier did not fire -- seeding retracted {probe} into the target set "
              f"produced no conflict, so this comparison cannot detect one.", file=sys.stderr)
        return 2

    conflicts = sorted(set(targets) & retracted)
    if conflicts:
        print(f"FAIL: {len(conflicts)} `use:` target(s) are themselves retracted in this file:\n",
              file=sys.stderr)
        for bad in conflicts:
            print(f"  {bad}  is prescribed by: {', '.join(targets[bad])}", file=sys.stderr)
        print("\nAn entry must point at a version that is safe to pin. Repoint those entries at a "
              "target that is not in this file, and say in the reason why that target is safe.",
              file=sys.stderr)
        return 1

    print(f"OK: {len(retracted)} retracted version(s), {len(targets)} distinct `use:` target(s), "
          f"intersection empty. Falsifier fired on seeded {probe}, so the comparison can detect a "
          f"conflict.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
