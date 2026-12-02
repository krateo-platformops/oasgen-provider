#!/usr/bin/env python3
"""Fail on shell/CLI patterns in hack/ and .github/ that return ZERO or a WRONG NUMBER WITH NO ERROR.

A check containing one of these reports success while measuring nothing. Each was measured, not
recalled, and each is cheap to detect statically -- which is the point: a note about the trap needs the
author to remember it at the moment of typing the command, a lint does not.

  R1 ere-backslash-b   `grep -E` / `git grep -E` has no word-boundary escape: it matches nothing and
                       does not error.
        git grep -cE 'Categories'        -> 2   correct
        git grep -cE '<backslash>bCategories<backslash>b'  -> 0   SILENT FALSE ZERO
        git grep -cwE 'Categories'       -> 2   -w is the portable fix
        git grep -cP '<backslash>bCategories<backslash>b'  -> 2   -P enables PCRE
  R2 gitgrep-ref-col2  `git grep -c P <ref> -- path | awk '{.. $2 ..}'`: the column shifts.  # instrument-traps: ok docstring example
        git grep -c P -- path             ->  path:count        ($2 is the count)
        git grep -c P origin/main -- path ->  ref:path:count    ($2 is the PATH)   use $NF
  R3 gh-commit-short   `gh run list --commit <short sha>` returns 0 runs silently; it needs 40 hex.
        --commit 954ab2a9                                   -> 0 runs
        --commit 954ab2a9ab36d50fb8e7a2ee8a3dcec1fa5cd9c6   -> 7 runs
  (R4, `perl -p` with a non-global s///, is deliberately NOT implemented: see the PR. A lint people
   learn to ignore is worse than none.)

SUPPRESS a line (or a backslash-continued command) with a trailing `# instrument-traps: ok <reason>`; the
reason is required.

EXIT 0 clean.  1 a trap found (file:line and the fix are printed).  2 VOID: zero files examined, or a
rule's detector did not fire on its own known-bad example (or fired on its known-good one). VOID fails
the job: "scanned nothing" and "detector broken" must never read as "clean".

Standard library only.
"""
import os
import re
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SCAN_DIRS = ("hack", ".github")
SUPPRESS = re.compile(r"instrument-traps:\s*ok\s+\S")
HEX_SHORT = re.compile(r"^[0-9a-fA-F]{4,39}$")
FLAG_CLUSTER = re.compile(r"^-[A-Za-z0-9]+$")
WORD_B = "\\" + "b"  # the two characters backslash-b


def split_segments(text):
    """Quote-aware split of a shell line into [(sep_before, [raw tokens])]. Backslashes and quotes are
    KEPT in tokens (a posix split would turn an unquoted backslash-b into `b` and hide the very thing we
    look for). `(`, `)` and backtick are token boundaries; `|`, `;`, `&&`, `||` and a bare `&` separate
    segments; the `&` of a redirect such as 2>&1 does not."""
    segs, toks, cur, sep = [], [], "", ""
    quote, i, n = "", 0, len(text)

    def flush():
        nonlocal cur
        if cur and cur != "$":
            toks.append(cur)
        cur = ""

    def close(newsep):
        nonlocal toks, sep
        flush()
        if toks:
            segs.append((sep, toks))
        toks, sep = [], newsep

    while i < n:
        c = text[i]
        if quote:
            cur += c
            if c == "\\" and quote == '"' and i + 1 < n:
                cur += text[i + 1]
                i += 1
            elif c == quote:
                quote = ""
        elif c in "'\"":
            quote = c
            cur += c
        elif c == "\\" and i + 1 < n:
            cur += c + text[i + 1]
            i += 1
        elif c in " \t":
            flush()
        elif c in "()`":
            flush()
        elif c == "|":
            if text[i + 1:i + 2] == "|":
                i += 1
                close("||")
            else:
                close("|")
        elif c == ";":
            close(";")
        elif c == "&":
            if text[i + 1:i + 2] == "&":
                i += 1
                close("&&")
            elif i > 0 and text[i - 1] in "<>":
                cur += c
            else:
                close("&")
        else:
            cur += c
        i += 1
    close("")
    return segs


def unq(tok):
    return tok.strip("'\"")


def grep_args(toks):
    """(args after the grep word, is `git grep`, is egrep) or None if the segment has no grep."""
    plain = [unq(t) for t in toks]
    for idx, u in enumerate(plain):
        if u == "egrep":
            return toks[idx + 1:], False, True
        if u == "grep":
            return toks[idx + 1:], "git" in plain[:idx], False
    return None


def has_flag(t, ch, long):
    u = unq(t)
    return u == long or (not u.startswith("--") and bool(FLAG_CLUSTER.match(u)) and ch in u)


def r1(segs):
    out = []
    for _, toks in segs:
        g = grep_args(toks)
        if not g:
            continue
        args, _, is_egrep = g
        ere = is_egrep or any(has_flag(t, "E", "--extended-regexp") for t in args)
        pcre = any(has_flag(t, "P", "--perl-regexp") for t in args)
        if ere and not pcre and any(WORD_B in t for t in args):
            out.append("a word-boundary escape is not defined in a POSIX ERE: grep -E matches NOTHING for "
                       "it and does not error, so the count is a silent 0. Use -w for word matching, or -P "
                       "for PCRE.")
    return out


REFISH = re.compile(r"^(origin/|upstream/|HEAD|refs/|[0-9a-f]{7,40}$|v?\d+\.\d+|\$\{?\w*(REF|SHA|BRANCH|TAG|COMMIT)\w*)", re.I)


def r2(segs):
    out = []
    for i, (_, toks) in enumerate(segs):
        g = grep_args(toks)
        if not g or not g[1]:
            continue
        args = g[0]
        if not any(has_flag(t, "c", "--count") for t in args):
            continue
        pos, has_e, dd, skip = [], False, False, False
        for t in args:
            u = unq(t)
            if skip:
                skip = False
            elif dd:
                break
            elif u == "--":
                dd = True
            elif u in ("-e", "--regexp"):
                has_e, skip = True, True
            elif u in ("-A", "-B", "-C", "-m", "-f"):
                skip = True
            elif u.startswith("-"):
                pass
            else:
                pos.append(u)
        extra = pos if has_e else pos[1:]
        named = bool(extra) if dd else any(REFISH.match(p) for p in extra)
        if not named:
            continue
        for sep, t2 in segs[i + 1:]:
            if sep in (";", "&&", "||"):
                break
            if sep == "|" and any(unq(t) in ("awk", "gawk", "mawk") for t in t2) \
                    and any(re.search(r"\$2(?!\d)", t) for t in t2):
                out.append("`git grep -c` naming a ref prints ref:path:count, so `$2` is the PATH, not the "
                           "count. Use `$NF`.")
                break
    return out


def r3(segs):
    out = []
    for _, toks in segs:
        u = [unq(t) for t in toks]
        if "gh" not in u or "run" not in u:
            continue
        for i, t in enumerate(u):
            val = None
            if t == "--commit" and i + 1 < len(u):
                val = u[i + 1]
            elif t.startswith("--commit="):
                val = unq(t[len("--commit="):])
            if val is not None and HEX_SHORT.match(val):
                out.append(f"`gh run list --commit {val}`: a short SHA returns 0 runs with no error. Pass the "
                           f"full 40-hex SHA (e.g. `git rev-parse {val}`).")
    return out


RULES = {"ere-backslash-b": r1, "gitgrep-ref-col2": r2, "gh-commit-short": r3}

# Known-bad and known-good examples per rule. Each rule MUST flag its bad lines and MUST NOT flag its
# good ones, or the run is VOID. Every line carries the suppression marker so the scan of this very file
# does not report its own examples.
BAD = {
    "ere-backslash-b": ["git grep -cE '" + WORD_B + "Categories" + WORD_B + "' -- docs"],  # instrument-traps: ok falsifier example
    "gitgrep-ref-col2": ["git grep -c P origin/main -- path | awk -F: '{print $2}'"],  # instrument-traps: ok falsifier example
    "gh-commit-short": ["gh run list --commit 954ab2a9 --json status"],  # instrument-traps: ok falsifier example
}
GOOD = {
    "ere-backslash-b": ["git grep -cwE 'Categories' -- docs",  # instrument-traps: ok falsifier example
                        "git grep -cP '" + WORD_B + "Categories" + WORD_B + "' -- docs"],  # instrument-traps: ok falsifier example
    "gitgrep-ref-col2": ["git grep -c P origin/main -- path | awk -F: '{print $NF}'",  # instrument-traps: ok falsifier example
                         "git grep -c P -- path | awk -F: '{print $2}'"],  # instrument-traps: ok falsifier example
    "gh-commit-short": ["gh run list --commit $SHA",  # instrument-traps: ok falsifier example
                        "gh run list --commit 954ab2a9ab36d50fb8e7a2ee8a3dcec1fa5cd9c6"],  # instrument-traps: ok falsifier example
}


def scan_text(text):
    segs = split_segments(text)
    return [(name, msg) for name, fn in RULES.items() for msg in fn(segs)]


def falsify():
    for name in RULES:
        for bad in BAD[name]:
            if not any(n == name for n, _ in scan_text(bad)):
                print(f"VOID: rule {name} did not fire on its own known-bad example {bad!r}, so a clean "
                      f"verdict from it would mean nothing. NOT a pass.", file=sys.stderr)
                return False
        for good in GOOD[name]:
            if any(n == name for n, _ in scan_text(good)):
                print(f"VOID: rule {name} fired on its own known-good example {good!r}, so it cannot tell "
                      f"the trap from the fix. NOT a pass.", file=sys.stderr)
                return False
    return True


SUPPRESS_LINE = SUPPRESS


def logical_lines(path):
    """[(first physical line number, joined text, suppressed)] with backslash continuations joined; None
    if the file is not UTF-8 text."""
    try:
        with open(path, encoding="utf-8") as fh:
            lines = fh.read().split("\n")
    except (UnicodeDecodeError, OSError):
        return None
    out, i = [], 0
    while i < len(lines):
        start, parts = i + 1, [lines[i]]
        while parts[-1].rstrip().endswith("\\") and i + 1 < len(lines):
            parts[-1] = parts[-1].rstrip()[:-1]
            i += 1
            parts.append(lines[i])
        out.append((start, " ".join(parts), any(SUPPRESS_LINE.search(p) for p in parts)))
        i += 1
    return out


def main():
    if not falsify():
        return 2
    examined, skipped, hits = 0, 0, []
    for d in SCAN_DIRS:
        for dirpath, _, names in os.walk(os.path.join(ROOT, d)):
            for nm in sorted(names):
                p = os.path.join(dirpath, nm)
                lines = logical_lines(p)
                if lines is None:
                    skipped += 1
                    continue
                examined += 1
                rel = os.path.relpath(p, ROOT)
                for ln, text, suppressed in lines:
                    if suppressed or text.lstrip().startswith("#"):
                        continue
                    for name, msg in scan_text(text):
                        hits.append((rel, ln, name, msg))
    if examined == 0:
        print(f"VOID: 0 files examined under {', '.join(SCAN_DIRS)}. NOT a pass: a scan over nothing "
              f"finds nothing.", file=sys.stderr)
        return 2
    for rel, ln, name, msg in sorted(hits):
        print(f"{rel}:{ln}: [{name}] {msg}", file=sys.stderr)
    if hits:
        print(f"\nFAIL: {len(hits)} instrument trap(s) in {examined} files examined. Fix it, or suppress "
              f"with a trailing `# instrument-traps: ok <reason>`.", file=sys.stderr)
        return 1
    print(f"OK: {examined} files examined ({skipped} non-text skipped), {len(RULES)} rules, 0 traps. "
          f"Each rule fired on its known-bad example and stayed quiet on its known-good one first.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
