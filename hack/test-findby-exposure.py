#!/usr/bin/env python3
"""Tests for hack/findby-exposure.py. Runs the script as a subprocess and reads ITS exit code
directly (never through a pipe). Both arms of the zero-subject guard:

  EMPTY arm    YAML files, no findby verb        -> exit 2 (empty instrument), NOT 0
  EXPOSED arm  fixtures with a naked findby      -> exit 1
  COVERED arm  only a suppressed findby          -> exit 0
  N/A          a definition with no findby verb  -> reported n/a, and does not mask EXPOSED
"""
import os
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "findby-exposure.py")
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


c, o = run(os.path.join(DATA, "findby-exposure-empty"))
check("no findby verb in readable files -> exit 2, not 0",
      c == 2 and "empty INSTRUMENT" in o and "0 findby VERB(s)" in o, f"{c} {o}")
check("the definition without findby is reported n/a", "n/a" in o, o)

c, o = run(os.path.join(DATA, "findby-exposure"))
check("naked findby present -> exit 1", c == 1 and "EXPOSED" in o, f"{c} {o}")

tmp = tempfile.mkdtemp()
shutil.copy(os.path.join(DATA, "findby-exposure", "b-right-path.yaml"), tmp)
c, o = run(tmp)
check("only a suppressed findby -> exit 0", c == 0 and "1 findby VERB(s)" in o, f"{c} {o}")

shutil.copy(os.path.join(DATA, "findby-exposure-empty", "a-no-findby.yaml"), tmp)
c, o = run(tmp)
check("n/a definition beside a covered findby -> still exit 0", c == 0 and "n/a" in o, f"{c} {o}")

c, o = run(os.path.join(tmp, "nonexistent-dir-xyz"))
check("a path that does not exist -> exit 2 (unreadable)", c == 2, f"{c} {o}")
shutil.rmtree(tmp)
sys.exit(1 if fails else 0)
