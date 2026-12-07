#!/usr/bin/env python3
"""Tests for hack/findby-resolution.py. Runs the script as a subprocess and reads ITS exit
code directly (never through a pipe). Every arm is paired with a deliberately WRONG input
that must change the exit code, so no arm's expected output equals the empty-input output.

  1 empty input (no documents)             -> 2      control: add the missing half -> 0
  2 an unresolved oasPath / path           -> 2, each one NAMED
      incl. a parameter-NAME mismatch: an EXPECTED failure (the controller resolves by exact
      string), exit 2 because the path cannot be resolved; control: the exact spelling -> 0
  3 all resolved, mixed kinds              -> 0, census with a non-zero denominator, and a
      populated status.oasPath is NOT counted (denominator 1 document, 4 operation paths)
  4 RestDefinition with no oasPath         -> 0, printed n/a; n/a ALONE -> 2
  5 a nonexistent path argument            -> 2
  6 exact path, method not defined         -> 1 (a finding, distinct from instrument failure)
  7 an http(s) oasPath                     -> 2 as NOT CHECKED, never labelled UNRESOLVED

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


dirs = []


def stage(*files):
    d = tempfile.mkdtemp()
    dirs.append(d)
    for f in files:
        shutil.copy(os.path.join(DATA, f), d)
    return d


OAS = "findby-resolution/a-oas.yaml"
MIXED = "findby-resolution/b-mixed.yaml"
BARE = "findby-resolution/c-no-oaspath.yaml"
NOOAS = "findby-resolution-empty/a-no-oas.yaml"
BAD = "findby-resolution-unresolved/b-bad.yaml"
WRONG = "findby-resolution-finding/b-wrong-method.yaml"
REMOTE = "findby-resolution-remote/b-remote.yaml"

# 1 empty input.
c, o = run(stage(NOOAS))
check("no OAS document -> exit 2 as an empty INSTRUMENT",
      c == 2 and "empty INSTRUMENT" in o and "0 OAS documents" in o, f"{c} {o}")
c, o = run(stage(MIXED))
check("   control: a definition with its OAS missing is still 2", c == 2, f"{c} {o}")
c, o = run(stage())
check("a directory with no YAML at all -> exit 2", c == 2 and "empty INSTRUMENT" in o, f"{c} {o}")
c, o = run(stage(OAS))
check("OAS but no RestDefinition -> exit 2", c == 2 and "0 RestDefinitions" in o, f"{c} {o}")
c, mixed_out = run(stage(OAS, MIXED))
check("   control: adding the missing half changes 2 -> 0", c == 0, f"{c} {mixed_out}")

# 2 unresolved: each named; the parameter-name near miss is an expected failure.
c, o = run(stage(OAS, BAD))
check("unresolved oasPath -> exit 2 and the message NAMES it",
      c == 2 and "missing-oas/other.yaml" in o and "UNRESOLVED" in o and "no partial answer" in o,
      f"{c} {o}")
check("   an absent path is NAMED", "/nowhere" in o and "no exact key in the OAS document" in o, o)
check("   a parameter-name mismatch is UNRESOLVED, with the near miss named, not resolved",
      re.search(r"UNRESOLVED.*/widgets/\{id\}.*differs only in a parameter name", o) is not None
      and "/widgets/{widgetId}" in o, o)
check("   it is not counted as a resolution", "operation paths resolved: 0 of" in o, o)
# control: the same definition with the exact spelling resolves.
d = stage(OAS)
with open(os.path.join(DATA, BAD)) as f:
    fixed = f.read().replace('"/widgets/{id}"', '"/widgets/{widgetId}"') \
                    .replace("/nowhere", "/widgets") \
                    .replace('/widgets, oasPath: "configmap://demo/missing-oas/other.yaml"',
                             '/widgets, oasPath: "configmap://demo/widget-oas/widget.yaml"') \
                    .replace("method: DELETE", "method: POST")
with open(os.path.join(d, "b.yaml"), "w") as f:
    f.write(fixed)
c2, o2 = run(d)
check("   control: the exact spellings of the same definition exit 0, not 2", c2 == 0, f"{c2} {o2}")

# 3 all resolved, mixed kinds -> 0, census, non-zero denominator; status excluded.
m = re.search(r"operation paths resolved: (\d+) of (\d+)\s+\(plain (\d+), \$ref (\d+)\)",
              mixed_out)
check("mixed kinds -> exit 0 with a census whose denominator is non-zero",
      m is not None and int(m.group(2)) > 0 and m.group(1) == m.group(2), mixed_out)
counts = {}
if m:
    counts = {"plain": int(m.group(3)), "$ref": int(m.group(4))}
check("plain plants resolved as plain (3: two verbs and a lookup)", counts.get("plain") == 3, mixed_out)
check("one plant resolved as $ref", counts.get("$ref") == 1, mixed_out)
check("a lookup is resolved like a verb", "lookup[0] GET /widgets" in mixed_out, mixed_out)
check("a populated, stale status.oasPath is NOT a subject (1 of 1 documents, no UNRESOLVED)",
      "oasPath documents resolved: 1 of 1" in mixed_out and "UNRESOLVED" not in mixed_out
      and "status" not in mixed_out, mixed_out)

# 4 no oasPath beside a resolved one -> 0 with n/a. Wrong input: n/a alone -> 2.
c, o = run(stage(OAS, MIXED, BARE))
check("n/a definition beside a resolved one -> exit 0, printed n/a",
      c == 0 and re.search(r"n/a\s+bare", o) is not None, f"{c} {o}")
check("   n/a is not counted as a resolution", "operation paths resolved: 4 of 4" in o, o)
c, o = run(stage(OAS, BARE))
check("   control: n/a ALONE is exit 2 (every definition n/a is an empty instrument), not 0",
      c == 2 and "n/a" in o and "empty INSTRUMENT" in o, f"{c} {o}")

# 5 nonexistent path -> 2.
c, o = run(os.path.join(DATA, "no-such-dir-xyz"))
check("a path that does not exist -> exit 2 (unreadable)", c == 2 and "UNREADABLE" in o, f"{c} {o}")

# 6 exact path, method missing -> 1.
c, o = run(stage(OAS, WRONG))
check("exact path without the verb's method -> exit 1 (WRONG METHOD), not 2",
      c == 1 and "WRONG METHOD" in o and "DELETE" in o, f"{c} {o}")

# 7 remote document -> NOT CHECKED, exit 2, never UNRESOLVED.
c, o = run(stage(OAS, REMOTE))
check("http(s) oasPath -> exit 2, labelled NOT CHECKED and not UNRESOLVED",
      c == 2 and "NOT CHECKED" in o and "UNRESOLVED" not in o
      and "not checked (remote document, never fetched): 2" in o, f"{c} {o}")

# Census of what these fixtures exercised.
print()
print("census (fixtures exercised): plain %s, $ref %s" %
      (counts.get("plain", "?"), counts.get("$ref", "?")))
for kind in ("plain", "$ref"):
    if counts.get(kind, 0) == 0:
        print("  %s: NOT APPLICABLE (no such shape in the fixtures)" % kind)
for d in dirs:
    shutil.rmtree(d, ignore_errors=True)
sys.exit(1 if fails else 0)
