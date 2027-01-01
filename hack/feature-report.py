#!/usr/bin/env python3
"""Run the tests that carry t.Attr("okf-feature", ...) and write `go test -json` results for the feature report.

Usage: feature-report.py OUT_DIR, or feature-report.py --check to compare the ids only, without running a test.

It prints COUNTS ONLY, never a test name or a test's output, and OUT_DIR must not be uploaded or printed: this
repository names tests after the defect they pin, so those names are kept out of artifacts and logs. To see which
test failed, look at the `test` workflow, which runs the same suites.

A failing test does not fail this script: the report shows it. It exits 1 when the report would be incomplete:
a package didn't compile, a tagged test didn't run, or a tag counts toward nothing because its id isn't in
docs/features.yaml or it isn't written directly in a test function.
"""
import json, os, re, subprocess, sys

MODULES = ["oasgen-provider", "rest-dynamic-controller"]
KEY = re.compile(r'"okf-feature"')
ATTR = re.compile(r'\bt\.Attr\("okf-feature", "([^"]*)"\)')
# Any top-level function or method, so that a tag in a helper isn't credited to the test above it.
FUNC = re.compile(r"^func (?:(\([^)]*\)) )?(\w+)", re.M)


def features():
    """The ids of docs/features.yaml. Read without a YAML library: each feature starts with `- id:`."""
    ids = re.findall(r"^\s*- id:\s*[\"']?([\w-]+)", open("docs/features.yaml", encoding="utf-8").read(), re.M)
    if not ids:
        sys.exit("::error::docs/features.yaml lists no feature")
    return set(ids)


def problem(path, src, at, text):
    line = src.count("\n", 0, at) + 1
    print(f"::error file={path},line={line}::{text}")
    return False


def check(known):
    """Every tag names a feature of docs/features.yaml, and is written directly in a test function."""
    good, used, tags = True, set(), 0
    for m in MODULES:
        for root, dirs, files in os.walk(os.path.join("go", m)):
            dirs[:] = [d for d in dirs if d not in ("vendor", "testdata")]
            for f in files:
                if not f.endswith("_test.go"):
                    continue
                path = os.path.join(root, f)
                src = open(path, encoding="utf-8").read()
                read = {a.start() + a[0].index('"okf-feature"') for a in ATTR.finditer(src)}
                for k in KEY.finditer(src):
                    if k.start() not in read:
                        good = problem(path, src, k.start(), 'write the tag as t.Attr("okf-feature", "<id>"), or it isn\'t counted')
                for a in ATTR.finditer(src):
                    tags += 1
                    used.add(a[1])
                    if a[1] not in known:
                        good = problem(path, src, a.start(), f'"{a[1]}" isn\'t an id of docs/features.yaml')
                    above = [fn for fn in FUNC.finditer(src) if fn.start() < a.start()]
                    if not above or above[-1][1] or not above[-1][2].startswith("Test"):
                        good = problem(path, src, a.start(), "this tag isn't directly in a test function")
    print(f"{tags} tags, {len(used & known)} of {len(known)} features have at least one")
    return good


def tagged(module):
    """{"unit"|"kind": {(package dir, test name)}}. A file that builds only with `integration` needs a cluster."""
    found = {"unit": set(), "kind": set()}
    for root, dirs, files in os.walk(module):
        dirs[:] = [d for d in dirs if d not in ("vendor", "testdata")]
        for f in files:
            if not f.endswith("_test.go"):
                continue
            src = open(os.path.join(root, f), encoding="utf-8").read()
            build = re.search(r"^//go:build (.*)$", src, re.M)
            level = "kind" if build and build[1].strip() == "integration" else "unit"
            starts = [(m.start(), m[2]) for m in FUNC.finditer(src)]
            for a in ATTR.finditer(src):
                name = [n for s, n in starts if s < a.start()][-1]
                found[level].add((os.path.relpath(root, module), name))
    return found


def run(module, level, want, out):
    pkgs = sorted({"./" + p for p, _ in want})
    names = "^(" + "|".join(sorted({n for _, n in want})) + ")$"
    tags = "unit" if level == "unit" else "integration"
    cmd = ["go", "test", "-json", "-race", "-count=1", "-p", "1", "-timeout", "20m", f"-tags={tags}", "-run", names, *pkgs]
    path = os.path.join(out, f"{level}--{os.path.basename(module)}.json")
    with open(path, "w", encoding="utf-8") as f:
        subprocess.run(cmd, cwd=module, stdout=f, stderr=subprocess.DEVNULL, check=False)
    root = re.search(r"^module (\S+)", open(os.path.join(module, "go.mod"), encoding="utf-8").read(), re.M)[1]
    ended, broken = {}, set()
    for line in open(path, encoding="utf-8"):
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if e.get("Action") == "build-fail":
            broken.add(e.get("ImportPath", "?").split(" ")[0])
        if e.get("Test") and e.get("Action") in ("pass", "fail", "skip"):
            ended[(os.path.relpath(e["Package"], root), e["Test"])] = e["Action"]
    got = [ended[t] for t in want if t in ended]
    print(f"{os.path.basename(module)}, {level}: {len(want)} tagged tests, {got.count('pass')} passed, "
          f"{got.count('fail')} failed, {got.count('skip')} skipped, {len(want) - len(got)} not run", flush=True)
    for p in sorted(broken):
        print(f"::error::{p} doesn't compile")
    return not broken and len(got) == len(want)


def main():
    good = check(features())
    if sys.argv[1] == "--check" or not good:
        return 0 if good else 1
    out = os.path.abspath(sys.argv[1])
    os.makedirs(out, exist_ok=True)
    complete = True
    for m in MODULES:
        module = os.path.join("go", m)
        for level, want in tagged(module).items():
            if want:
                complete &= run(module, level, want, out)
    if not complete:
        print("::error::the report would be incomplete. The `test` workflow shows the details.")
    return 0 if complete else 1


if __name__ == "__main__":
    sys.exit(main())
