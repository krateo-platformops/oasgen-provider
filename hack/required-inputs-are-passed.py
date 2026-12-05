#!/usr/bin/env python3
"""Fail when a `uses: <owner>/<repo>/.github/workflows/<file>@<ref>` call omits a REQUIRED input.

THE FAILURE THIS CATCHES. A reusable workflow in krateo-platformops/.github added a REQUIRED
`workflow_call` input (`index_channel`). A caller that bumps its `uses:` ref past that version without
passing the input gets a `startup_failure` with 0 jobs, no logs and no annotations: the tag exists,
every other check is green, and nothing is published. Another repo burnt a release this way. No PR
caught it because release-oci runs only on a tag push, so the PR that bumps the ref never fires it.

WHAT IT DOES. For each remote reusable call in .github/workflows/*.y*ml it resolves the ref to a COMMIT
(an annotated tag ref points at a tag OBJECT; contents read at one can fail or mislead, so the ref is
dereferenced through the commits API, which peels tags), fetches the callee at that commit, reads
`on.workflow_call.inputs` and compares every `required: true` input against the caller's `with:`.
Fetches are cached per (repo, file, ref).

DELIBERATE CHOICES, stated here and again in the output:
  * `required: true` WITH a `default:` is effectively optional -- NOT flagged.
  * SECRETS ARE SKIPPED ENTIRELY. They share the trap, but `charts_publish_token` is required only when
    `index_channel` is not `none`, and that conditional lives in the callee's steps, not its schema.
    Half-encoding it would be worse than saying plainly that secrets are not checked.
  * `./local` calls are not examined (same-repo; no ref to bump) and are counted separately.
  * Input NAMES are compared; a `with:` value that is an expression still counts as "passed".

EXIT 0 pass.  1 FAIL (call site + input named).  2 VOID, which fails the job and is never a pass:
the falsifier did not fire (nothing else is reported), a fetch failed / 404'd / was rate-limited, a
callee did not parse, zero `uses:` were examined, or the CONTROL PROBE failed: a fixed callee
(krateo-platformops/.github release-oci.yaml pinned at tag 2.0.0) must declare required `index_channel`.
The probe is independent of the repo, so a repo pinning only older callees that genuinely require
nothing PASSES (exit 0). The denominator -- how many `uses:` lines were examined and how many could not be read -- is
always printed.

Needs PyYAML (`on:` parses as the boolean True; both spellings are read) and a GITHUB_TOKEN/GH_TOKEN
(falls back to `gh auth token`). Run with `python3 -I`.
"""
import base64
import glob
import json
import os
import re
import subprocess
import sys
import urllib.error
import urllib.request

try:
    import yaml
except ImportError:
    print("VOID: PyYAML is not installed, so nothing was parsed. This is NOT a pass.", file=sys.stderr)
    sys.exit(2)

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
USES = re.compile(r"^([^/\s]+)/([^/\s]+)/(\.github/workflows/[^@\s]+\.ya?ml)@(\S+)$")
SECRETS_NOTE = ("secrets are NOT checked (charts_publish_token is required only when index_channel is "
                "not `none`, a conditional the schema cannot express)")


class FetchError(Exception):
    pass


def _token():
    tok = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN")
    if tok:
        return tok
    try:
        return subprocess.run(["gh", "auth", "token"], capture_output=True, text=True, timeout=20).stdout.strip()
    except (OSError, subprocess.SubprocessError):
        return ""


def api_get(path):
    """GET api.github.com/<path> -> parsed JSON. Any failure (404, 403/429 rate limit, network) is a
    FetchError, which the caller turns into VOID."""
    req = urllib.request.Request("https://api.github.com/" + path,
                                 headers={"Accept": "application/vnd.github+json", "User-Agent": "required-inputs-check"})
    tok = _token()
    if tok:
        req.add_header("Authorization", "Bearer " + tok)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        raise FetchError(f"HTTP {e.code} for {path}") from e
    except (urllib.error.URLError, OSError, ValueError) as e:
        raise FetchError(f"{type(e).__name__} for {path}: {e}") from e


def fetch_callee(owner, repo, file, ref):
    """Dereference ref to a commit, then read the file at that commit. Returns (commit, text)."""
    commit = api_get(f"repos/{owner}/{repo}/commits/{ref}").get("sha")
    if not commit or not re.fullmatch(r"[0-9a-f]{40}", commit):
        raise FetchError(f"{owner}/{repo}@{ref} did not resolve to a commit sha")
    doc = api_get(f"repos/{owner}/{repo}/contents/{file}?ref={commit}")
    if doc.get("encoding") != "base64" or "content" not in doc:
        raise FetchError(f"{owner}/{repo}/{file}@{commit} returned no base64 content")
    return commit, base64.b64decode(doc["content"]).decode("utf-8")


def workflow_on(doc):
    if not isinstance(doc, dict):
        return None
    on = doc.get(True)  # `on:` parses as the boolean True
    return on if on is not None else doc.get("on")


def required_inputs(text):
    """Names of inputs that are `required: true` and have NO default. Raises ValueError if unparseable."""
    try:
        doc = yaml.safe_load(text)
    except yaml.YAMLError as e:
        raise ValueError(f"does not parse as YAML: {e}") from e
    on = workflow_on(doc)
    if not isinstance(on, dict) or not isinstance(on.get("workflow_call"), dict):
        raise ValueError("has no on.workflow_call mapping")
    inputs = on["workflow_call"].get("inputs") or {}
    if not isinstance(inputs, dict):
        raise ValueError("on.workflow_call.inputs is not a mapping")
    out = []
    for name, spec in inputs.items():
        spec = spec if isinstance(spec, dict) else {}
        if spec.get("required") is True and "default" not in spec:
            out.append(str(name))
    return out


def missing_inputs(required, with_block):
    passed = set(with_block.keys()) if isinstance(with_block, dict) else set()
    return [n for n in required if n not in passed]


def falsify():
    """An in-memory caller omitting a known-required input must be flagged; one passing it, or one
    whose required input has a default, must not."""
    callee = ("on:\n  workflow_call:\n    inputs:\n      need:\n        required: true\n"
              "      soft:\n        required: true\n        default: x\n")
    try:
        req = required_inputs(callee)
    except ValueError:
        return False
    return (req == ["need"] and missing_inputs(req, {"soft": 1}) == ["need"]
            and missing_inputs(req, {"need": 1}) == [])


def collect_calls(files):
    """[(file, job, uses, with_block)] for every job-level `uses:`; plus count of local ./ calls."""
    calls, local = [], 0
    for f in files:
        with open(f, encoding="utf-8") as fh:
            doc = yaml.safe_load(fh.read())
        for job, spec in ((doc or {}).get("jobs") or {}).items():
            u = spec.get("uses") if isinstance(spec, dict) else None
            if not u:
                continue
            if str(u).startswith("./"):
                local += 1
            else:
                calls.append((os.path.relpath(f, ROOT), job, str(u), spec.get("with")))
    return calls, local


# CONTROL PROBE: a fixed, repo-independent callee known to declare a required input. It is pinned to a TAG
# (dereferenced to a commit by the fetch), never `main`: a control reading a moving ref could start failing
# for reasons unrelated to the repo under test.
PROBE = ("krateo-platformops", ".github", ".github/workflows/release-oci.yaml", "2.0.0")
PROBE_INPUT = "index_channel"


def control_probe(fetch):
    """Returns (ok, detail). Tests the FETCH + PARSE path, independent of the repo's own call sites."""
    try:
        commit, text = fetch(*PROBE)
        req = required_inputs(text)
    except (FetchError, ValueError) as e:
        return False, f"probe fetch/parse failed: {e}"
    if PROBE_INPUT not in req:
        return False, f"probe callee at {commit[:12]} did not declare required `{PROBE_INPUT}` (got {req})"
    return True, f"commit {commit[:12]}"


def run(files, fetch=fetch_callee, out=sys.stdout, err=sys.stderr):
    # Two different failure modes, both checked before any verdict: falsify() tests the COMPARISON
    # (an in-memory caller omitting a required input); control_probe() tests the FETCH AND PARSE path
    # against a fixed callee. Neither can stand in for the other.
    if not falsify():
        print("VOID: the falsifier did not fire -- a caller omitting a known-required input was not "
              "flagged, so this comparison cannot detect one. Nothing else is reported.", file=err)
        return 2
    probe_ok, probe_detail = control_probe(fetch)
    calls, local = collect_calls(files)
    cache, unread, fails, total_required, examined = {}, [], [], 0, 0
    for f, job, uses, with_block in calls:
        examined += 1
        m = USES.match(uses)
        if not m:
            unread.append(f"{f}:{job}: `{uses}` is not owner/repo/.github/workflows/file@ref")
            continue
        owner, repo, file, ref = m.groups()
        key = (f"{owner}/{repo}", file, ref)
        if key not in cache:
            try:
                commit, text = fetch(owner, repo, file, ref)
                cache[key] = (commit, required_inputs(text))
            except (FetchError, ValueError) as e:
                cache[key] = e
        got = cache[key]
        if isinstance(got, Exception):
            unread.append(f"{f}:{job}: {owner}/{repo}/{file}@{ref}: {got}")
            continue
        commit, req = got
        total_required += len(req)
        for name in missing_inputs(req, with_block):
            fails.append(f"{f}:{job}: {uses} omits required input `{name}` (callee commit {commit[:12]})")
    denom = (f"{examined} remote `uses:` line(s) examined, {len(unread)} could not be read, "
             f"{local} local ./ call(s) not examined; {len(cache)} distinct callee fetch(es); "
             f"{total_required} required input(s) found; control probe "
             f"{'passed' if probe_ok else 'FAILED'} ({probe_detail}); {SECRETS_NOTE}")
    if not probe_ok:
        print(f"VOID: {denom}. The control probe (krateo-platformops/.github release-oci.yaml@2.0.0 must "
              f"declare required `{PROBE_INPUT}`) failed, so the fetch/parse path is not trustworthy and no "
              f"verdict is readable. NOT a pass.", file=err)
        for x in unread:
            print("  " + x, file=err)
        return 2
    if fails:
        print(f"FAIL: {len(fails)} required input(s) not passed ({denom}):\n", file=err)
        for x in fails:
            print("  " + x, file=err)
        for x in unread:
            print("  also unreadable: " + x, file=err)
        print("\nA caller missing a required input gets a startup_failure with 0 jobs and no logs, and "
              "only when the workflow fires (a tag push for release-oci), so this PR looks green. Add "
              "the input under `with:`.", file=err)
        return 1
    if unread or examined == 0:
        print(f"VOID: {denom}. NOT a pass: an unreadable callee cannot be called clean.", file=err)
        for x in unread:
            print("  " + x, file=err)
        return 2
    print(f"OK: {denom}; all required inputs passed (zero required across this repo's call sites is a "
          f"legitimate pass: the control probe proved the parse path); `required` + `default` is treated "
          f"as optional. Falsifier and control probe ran before the verdict.", file=out)
    return 0


def main():
    # Optional file arguments replace the default scan (used to demonstrate FAIL/VOID on a seeded file).
    files = sys.argv[1:] or sorted(glob.glob(os.path.join(ROOT, ".github", "workflows", "*.y*ml")))
    return run(files)


if __name__ == "__main__":
    sys.exit(main())
