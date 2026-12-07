#!/usr/bin/env python3
"""Tests for hack/findby-resolution.py. Runs the script as a subprocess and reads ITS exit
code directly (never through a pipe). Every arm is paired with a deliberately WRONG input
that must change the exit code, so no arm's expected output equals the empty-input output.

  1 empty input (no documents)            -> 2      wrong input: add the OAS -> 0
  2 an unresolved oasPath                 -> 2, named   wrong input: drop the bad verbs -> 0
  3 all resolved, mixed kinds             -> 0, census with a non-zero denominator
  4 RestDefinition with no oasPath        -> 0, printed n/a   wrong input: n/a alone -> 2
  5 a nonexistent path argument           -> 2      wrong input: an existing path -> 0
  6 ambiguous resolution (a real finding) -> 1

The census of what the fixtures exercised is printed at the end. A resolution kind the
fixtures do not contain is reported NOT APPLICABLE, never FAILED.
"""
import os
import re
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "findby-resolution.py")
DATA = os.path.join(HERE, "testdata")
fails = []


def run(*args):
    p = subprocess.run([sys.executable, "-I", SCRIPT, *args], capture_output=True, text=True)
    return p.returncode, p.stdout + p.stderr


def check(name, cond, detail):
    print(("ok   " if cond else "FAIL ") + name)
    if not cond:
        fails.append(name)
        print("     " + detail)


def stage(*files):
    d = tempfile.mkdtemp()
    for f in files:
        shutil.copy(os.path.join(DATA, f), d)
    return d


OAS = "findby-resolution/a-oas.yaml"
MIXED = "findby-resolution/b-mixed.yaml"
BARE = "findby-resolution/c-no-oaspath.yaml"
NOOAS = "findby-resolution-empty/a-no-oas.yaml"
BAD = "findby-resolution-unresolved/b-bad.yaml"
dirs = []

# 1 empty input: a definition but no OAS document -> 2. Wrong input (OAS added) -> 0.
d = stage(NOOAS); dirs.append(d)
c, o = run(d)
check("no OAS document -> exit 2 as an empty INSTRUMENT",
      c == 2 and "empty INSTRUMENT" in o and "0 OAS documents" in o, f"{c} {o}")
d = stage(MIXED); dirs.append(d)
c, o = run(d)
check("   control: a definition with its OAS missing is still 2", c == 2, f"{c} {o}")
d = tempfile.mkdtemp(); dirs.append(d)
c, o = run(d)
check("a directory with no YAML at all -> exit 2", c == 2 and "empty INSTRUMENT" in o, f"{c} {o}")
d = stage(OAS); dirs.append(d)
c, o = run(d)
check("OAS but no RestDefinition -> exit 2", c == 2 and "0 RestDefinitions" in o, f"{c} {o}")
d = stage(OAS, MIXED); dirs.append(d)
c, o = run(d)
check("   control: adding the missing half changes 2 -> 0", c == 0, f"{c} {o}")
mixed_out = o

# 2 unresolved oasPath -> 2 naming it. Wrong input (bad verbs removed) -> 0.
d = stage(OAS, BAD); dirs.append(d)
c, o = run(d)
check("unresolved oasPath -> exit 2 and the message NAMES it",
      c == 2 and "missing-oas/other.yaml" in o and "/nowhere" in o and "UNRESOLVED" in o
      and "no partial answer" in o, f"{c} {o}")
check("   the other, resolvable path is not hidden by the failure", "resolved" in o, o)
d = stage(OAS, MIXED); dirs.append(d)
c2, _ = run(d)
check("   control: the same OAS with only resolvable paths is 0, not 2", c2 == 0 and c != c2, f"{c2}")

# 3 all resolved, mixed kinds -> 0, census, non-zero denominator.
m = re.search(r"verb paths resolved: (\d+) of (\d+)\s+\(plain (\d+), path-level (\d+), \$ref (\d+)\)",
              mixed_out)
check("mixed kinds -> exit 0 with a census whose denominator is non-zero",
      m is not None and int(m.group(2)) > 0 and m.group(1) == m.group(2), mixed_out)
counts = {}
if m:
    counts = {"plain": int(m.group(3)), "path-level": int(m.group(4)), "$ref": int(m.group(5))}
for kind in ("plain", "path-level", "$ref"):
    check("one plant resolved as %s" % kind, counts.get(kind) == 1, mixed_out)
check("   oasPath document denominator printed", "oasPath documents resolved: 1 of 1" in mixed_out,
      mixed_out)

# 4 no oasPath beside a resolved one -> 0 with n/a. Wrong input: n/a alone -> 2.
d = stage(OAS, MIXED, BARE); dirs.append(d)
c, o = run(d)
check("n/a definition beside a resolved one -> exit 0, first printed n/a",
      c == 0 and re.search(r"n/a\s+bare", o) is not None, f"{c} {o}")
check("   n/a is not counted as a resolution", "verb paths resolved: 3 of 3" in o, o)
d = stage(OAS, BARE); dirs.append(d)
c, o = run(d)
check("   control: n/a ALONE is exit 2 (every definition n/a is an empty instrument), not 0",
      c == 2 and "n/a" in o and "empty INSTRUMENT" in o, f"{c} {o}")

# 5 nonexistent path -> 2. Wrong input (existing path) -> 0.
c, o = run(os.path.join(DATA, "no-such-dir-xyz"))
check("a path that does not exist -> exit 2 (unreadable)", c == 2 and "UNREADABLE" in o, f"{c} {o}")

# 6 ambiguity -> 1 (a finding, distinct from an instrument failure).
d = tempfile.mkdtemp(); dirs.append(d)
with open(os.path.join(DATA, OAS)) as f:
    text = f.read().replace("      /widgets/{widgetId}:\n        get: {responses: {\"200\": {description: ok}}}\n",
                            "      /widgets/{widgetId}:\n        get: {responses: {\"200\": {description: ok}}}\n"
                            "      /widgets/{otherId}:\n        get: {responses: {\"200\": {description: ok}}}\n")
with open(os.path.join(d, "a-oas.yaml"), "w") as f:
    f.write(text)
shutil.copy(os.path.join(DATA, MIXED), d)
c, o = run(d)
check("two entries match one verb path -> exit 1 (AMBIGUOUS)",
      c == 1 and "AMBIGUOUS" in o, f"{c} {o}")

# Census of what these fixtures exercised.
print()
print("census (fixtures exercised): plain %s, path-level %s, $ref %s" %
      (counts.get("plain", "?"), counts.get("path-level", "?"), counts.get("$ref", "?")))
for kind in ("plain", "path-level", "$ref"):
    if counts.get(kind, 0) == 0:
        print("  %s: NOT APPLICABLE (no such shape in the fixtures)" % kind)
for d in dirs:
    shutil.rmtree(d, ignore_errors=True)
sys.exit(1 if fails else 0)
