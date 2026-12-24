#!/usr/bin/env python3
"""Clear the resolver digest from every CR that carries one, so an OLDER controller can be
installed without re-sending credentials.

WHY THIS EXISTS
---------------
From 1.22.0 the rest-dynamic-controller fingerprints a secretRef's VALUE under a per-controller
HMAC key and records `v2:<key-id>:<hex>` in `.status.resolvedResolversDigest`. Earlier versions
fingerprint the referenced Secret's `resourceVersion` and record a bare 64-hex digest.

Going FORWARD is handled by the controller: a bare 64-hex digest is adopted without comparison and
nothing is sent.

Going BACK is not, and cannot be. An older controller computes a bare resourceVersion digest, finds
it different from the `v2:` value it reads, and concludes the credential rotated -- so it re-sends
the credential for EVERY resource, which for a vendor whose update verb carries a credential
overwrites a value the user has since chosen. That is the defect 1.22.0 fixes, in the other
direction.

An EMPTY field is a bootstrap in both schemes: the controller records a digest and sends nothing.
So the way back is to clear the field before the older controller runs.

THE PRECONDITION IS THE WHOLE POINT
-----------------------------------
Clearing the field while the NEW controller is still running achieves nothing: its next Observe
finds the field empty, bootstraps, and writes a fresh `v2:` digest, possibly before you have
finished. Worse, clearing it while the OLD controller is already running is the very event you are
trying to avoid -- it reconciles, finds no digest, and bootstraps, which is safe; but any resource
it reached BEFORE you cleared has already been pushed.

So the controllers must be quiesced first, and this script REFUSES to run until they are, unless
you pass --force. The order is:

  1. kubectl scale deploy -n <ns> --replicas=0 <the generated controllers>   (or uninstall)
  2. this script --apply
  3. install the older version
  4. scale back up

WHAT IT TOUCHES
---------------
Only `.status.resolvedResolversDigest`, only on resources that have a non-empty one, and only
through the status subresource. It never touches spec, never deletes a resource, and never writes
to a resource whose field is already absent or empty.

It discovers the kinds from the cluster rather than taking a list: every CustomResourceDefinition
whose schema declares that status field. No kind, group or consumer is named anywhere in here.
"""

import argparse
import json
import subprocess
import sys

FIELD = "resolvedResolversDigest"


def kubectl(args, ctx, kubeconfig, check=True):
    cmd = ["kubectl"]
    if ctx:
        cmd += ["--context", ctx]
    if kubeconfig:
        cmd += ["--kubeconfig", kubeconfig]
    cmd += args
    p = subprocess.run(cmd, capture_output=True, text=True)
    if check and p.returncode != 0:
        sys.exit("kubectl %s failed: %s" % (" ".join(args), p.stderr.strip()))
    return p


def declares_field(schema):
    """True if this openAPIV3Schema declares status.<FIELD>."""
    try:
        return FIELD in schema["properties"]["status"]["properties"]
    except (KeyError, TypeError):
        return False


def discover_kinds(ctx, kubeconfig):
    """Every served CRD version whose status schema declares the field.

    Returned as (group, version, plural, namespaced) so the caller never has to guess a resource
    name from a kind.
    """
    out = kubectl(["get", "crd", "-o", "json"], ctx, kubeconfig).stdout
    found = []
    for crd in json.loads(out).get("items", []):
        spec = crd.get("spec", {})
        namespaced = spec.get("scope") == "Namespaced"
        for ver in spec.get("versions", []):
            if not ver.get("served"):
                continue
            schema = ver.get("schema", {}).get("openAPIV3Schema", {})
            if declares_field(schema):
                found.append((spec["group"], ver["name"], spec["names"]["plural"], namespaced))
    return found


# The label every GENERATED controller carries and nothing else does. `managed-by: krateo` is wrong
# here -- every chart in the platform sets it, so it would sweep in components this script has no
# business judging; and a name pattern is worse, since the name is the RestDefinition's.
GENERATED_CONTROLLER_SELECTOR = "ogen.krateo.io/api-group"


def generated_controllers(ctx, kubeconfig, namespace):
    """(found, ready) for the controllers that could rewrite the field.

    BOTH NUMBERS, because they fail differently and the caller must not confuse them. A selector that
    matches nothing yields ready == [] exactly like a properly quiesced cluster -- so a check written
    on `ready` alone reports "safe to proceed" at its loudest when it is measuring nothing at all.
    That is how this function was first written, with a selector that matched no object in any
    cluster. `found` is the floor that makes `ready` readable.

    Returns (None, None) when the query itself failed, which is a third thing again.
    """
    args = ["get", "deploy", "-l", GENERATED_CONTROLLER_SELECTOR, "-o", "json"]
    args += ["-n", namespace] if namespace else ["-A"]
    p = kubectl(args, ctx, kubeconfig, check=False)
    if p.returncode != 0:
        # Not fatal, and not silently ignored either: say so, and let --force be the decision.
        print("WARNING: could not list generated controllers: %s" % p.stderr.strip(), file=sys.stderr)
        return None, None
    found, ready = [], []
    for d in json.loads(p.stdout).get("items", []):
        name = "%s/%s" % (d["metadata"]["namespace"], d["metadata"]["name"])
        found.append(name)
        if (d.get("status", {}).get("readyReplicas") or 0) > 0:
            ready.append(name)
    return found, ready


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--context", help="kube context to use. Always passed explicitly; this script never "
                                     "reads or writes the current-context.")
    ap.add_argument("--kubeconfig")
    ap.add_argument("--namespace", help="limit to one namespace. Default: all.")
    ap.add_argument("--apply", action="store_true", help="actually clear. Without it, nothing is written.")
    ap.add_argument("--force", action="store_true", help="clear even while generated controllers are running. "
                                                         "They will re-record a digest; see the module docstring.")
    args = ap.parse_args()

    kinds = discover_kinds(args.context, args.kubeconfig)
    if not kinds:
        # A TRUE ZERO AND A BROKEN QUERY LOOK THE SAME HERE, so say which this is.
        print("No CRD declares status.%s. Either no generated CRD is installed, or this cluster never "
              "ran a version that records it. Nothing to do." % FIELD)
        return 0
    print("Kinds declaring status.%s: %d" % (FIELD, len(kinds)))

    found, ready = generated_controllers(args.context, args.kubeconfig, args.namespace)
    if found is None:
        print("Could not establish whether any generated controller is running. Treating that as "
              "UNKNOWN, not as quiesced.", file=sys.stderr)
        if not args.force:
            sys.exit("REFUSING: re-run once the cluster is reachable, or pass --force.")
    elif not found:
        # A REAL AND LEGITIMATE ZERO, said out loud rather than assumed. The kinds above declare the
        # field, so controllers existed at some point; finding no Deployment now most likely means
        # they are already uninstalled, which is exactly the state this script wants. But it is also
        # what a wrong selector looks like, so the selector and the count are printed.
        print("Generated controller Deployments matching %s: 0. Nothing can rewrite the field while "
              "this runs." % GENERATED_CONTROLLER_SELECTOR)
    else:
        print("Generated controller Deployments: %d found, %d with a ready replica."
              % (len(found), len(ready)))
        if ready:
            msg = ("%d generated controller(s) still have a ready replica: %s\n"
                   "Clearing now achieves nothing -- they will re-record a digest. Scale them to 0 first."
                   % (len(ready), ", ".join(sorted(ready)[:10])))
            if not args.force:
                sys.exit("REFUSING: " + msg)
            print("WARNING (--force): " + msg, file=sys.stderr)

    cleared = skipped = 0
    for group, _version, plural, namespaced in kinds:
        # plural.group addresses the resource unambiguously even when two groups share a plural.
        res = "%s.%s" % (plural, group)
        get = ["get", res, "-o", "json"]
        get += ["-n", args.namespace] if (args.namespace and namespaced) else (["-A"] if namespaced else [])
        p = kubectl(get, args.context, args.kubeconfig, check=False)
        if p.returncode != 0:
            print("WARNING: could not list %s: %s" % (res, p.stderr.strip()), file=sys.stderr)
            continue
        for obj in json.loads(p.stdout).get("items", []):
            md = obj["metadata"]
            if not (obj.get("status", {}).get(FIELD) or ""):
                skipped += 1
                continue
            where = ["-n", md["namespace"]] if namespaced else []
            if not args.apply:
                print("would clear %s %s/%s" % (res, md.get("namespace", "-"), md["name"]))
                cleared += 1
                continue
            patch = ["patch", res, md["name"], "--subresource=status", "--type=merge",
                     "-p", json.dumps({"status": {FIELD: None}})] + where
            q = kubectl(patch, args.context, args.kubeconfig, check=False)
            if q.returncode != 0:
                print("WARNING: could not clear %s %s: %s" % (res, md["name"], q.stderr.strip()), file=sys.stderr)
                continue
            print("cleared %s %s/%s" % (res, md.get("namespace", "-"), md["name"]))
            cleared += 1

    verb = "cleared" if args.apply else "would clear"
    print("\n%s: %d resource(s). Already empty: %d." % (verb, cleared, skipped))
    if not args.apply:
        print("Nothing was written. Re-run with --apply.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
