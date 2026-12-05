#!/usr/bin/env python3
"""Tests for hack/required-inputs-are-passed.py. Each case fails for a DIFFERENT, stated reason, so a
red result names its cause. Network-free: fetch is injected. Standard library + PyYAML.

  FAIL case   caller omits a required input            -> exit 1, names input AND call site
  VOID case   fetch raises (404/rate limit)             -> exit 2, NOT 0
  PASS case   required:true + default:                  -> not flagged
  CONTROL     probe callee lacks index_channel           -> exit 2 (repo-independent control probe)
  NO-REQ PASS repo pins only callees requiring nothing   -> exit 0, not VOID
  PROBE+FAIL  probe ok, call site misses an input        -> exit 1, probe does not mask it
  FALSIFIER   comparison broken                         -> exit 2 and NOTHING else printed
"""
import importlib.util
import io
import os
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("rip", os.path.join(HERE, "required-inputs-are-passed.py"))
rip = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rip)

SHA = "a" * 40
REQ = "on:\n  workflow_call:\n    inputs:\n      index_channel:\n        required: true\n        type: string\n"
SOFT = "      soft:\n        required: true\n        default: x\n"
OPT = "on:\n  workflow_call:\n    inputs:\n      x:\n        required: false\n"


def caller(with_block):
    body = "name: c\non: push\njobs:\n  j:\n    uses: o/r/.github/workflows/w.yaml@1.2.3\n"
    if with_block:
        body += "    with:\n" + "".join(f"      {k}: v\n" for k in with_block)
    p = os.path.join(tempfile.mkdtemp(), "c.yaml")
    with open(p, "w") as fh:
        fh.write(body)
    return [p]


def go(files, fetch):
    o, e = io.StringIO(), io.StringIO()
    return rip.run(files, fetch=fetch, out=o, err=e), o.getvalue(), e.getvalue()


def boom(*a):
    raise rip.FetchError("HTTP 403 rate limited")


fails = []


def check(name, cond, detail):
    print(("ok   " if cond else "FAIL ") + name)
    if not cond:
        fails.append(name)
        print("     " + detail)


c, o, e = go(caller([]), lambda *a: (SHA, REQ))
check("missing required input -> exit 1 naming input and call site",
      c == 1 and "index_channel" in e and "c.yaml:j" in e and "o/r/.github/workflows/w.yaml@1.2.3" in e, f"{c} {e}")

c, o, e = go(caller(["index_channel"]), lambda *a: (SHA, REQ))
check("input passed -> exit 0 with denominator",
      c == 0 and "1 remote `uses:` line(s) examined, 0 could not be read" in o, f"{c} {o} {e}")

c, o, e = go(caller([]), boom)
check("fetch failure -> VOID exit 2, not a pass", c == 2 and "VOID" in e and "1 could not be read" in e, f"{c} {e}")

c, o, e = go(caller(["index_channel"]), lambda *a: (SHA, REQ + SOFT))
check("required + default beside a passed required input -> exit 0, `soft` not flagged",
      c == 0 and "soft" not in o + e, f"{c} {o} {e}")

c, o, e = go(caller([]), lambda *a: (SHA, REQ + SOFT))
check("required + default, required one omitted -> only the real one flagged",
      c == 1 and "index_channel" in e and "`soft`" not in e, f"{c} {e}")

c, o, e = go(caller([]), lambda *a: (SHA, OPT))
# NOT "zero required inputs -> VOID": that behaviour was REMOVED, and the case below asserts the
# opposite. Here the fake fetch serves the no-required-inputs callee to the CONTROL PROBE too, so
# the probe cannot read back `index_channel` and the verdict is VOID for the probe's reason. Named
# for what it measures, because the previous name contradicted the case that follows it -- and a
# reader resolving that contradiction by deleting the other case would restore the regression.
check("the probe's own callee declares no required input -> VOID (probe, not repo scan)",
      c == 2 and "control" in e, f"{c} {e}")

orig = rip.missing_inputs
rip.missing_inputs = lambda r, w: []
c, o, e = go(caller([]), lambda *a: (SHA, REQ))
rip.missing_inputs = orig
check("broken comparison -> falsifier VOID, nothing else reported",
      c == 2 and o == "" and "falsifier" in e and "examined" not in e, f"{c} {o} {e}")

PROBE_KEY = rip.PROBE


def split_fetch(probe_text, callee_text):
    """Serve the fixed probe callee separately from the repo's own callee."""
    return lambda o, r, f, ref: (SHA, probe_text) if (o, r, f, ref) == PROBE_KEY else (SHA, callee_text)


c, o, e = go(caller([]), split_fetch(REQ, OPT))
check("caller pinned at a callee with NO required inputs -> exit 0 PASS, not VOID",
      c == 0 and "control probe passed" in o and "0 required input(s) found" in o, f"{c} {o} {e}")

c, o, e = go(caller([]), split_fetch(OPT, OPT))
check("control probe lacks index_channel while repo scan would pass -> VOID exit 2",
      c == 2 and "control probe" in e and "VOID" in e and o == "", f"{c} {o} {e}")

c, o, e = go(caller([]), split_fetch(REQ, REQ))
check("control probe passes AND call site omits required input -> exit 1 FAIL",
      c == 1 and "index_channel" in e and "c.yaml:j" in e, f"{c} {o} {e}")

sys.exit(1 if fails else 0)
