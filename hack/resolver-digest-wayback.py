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

  1. STOP THE PROVIDER FIRST. It Applies each generated Deployment on every reconcile, and the
     rendered asset carries `replicas: {{ .Values.rdc.replicaCount }}` -- so a controller you scale
     to 0 is brought back up by the provider's next reconcile of its RestDefinition, and you would
     be clearing the field under a controller that is starting again. Verified in the code, not
     assumed: helm/oasgen-provider/assets/rdc/deployment.yaml line 29, applied by
     internal/tools/deploy/deploy.go. Caught by azuredevops-provider-kog, whose own test does it
     in this order.
  2. kubectl scale deploy --replicas=0 <the generated controllers>   (or uninstall them)
  3. this script --apply, and READ ITS EXIT CODE -- a non-zero exit means some resources were not
     cleared and the older version must NOT be installed yet
  4. install the older version
  5. scale back up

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

# The provider itself. Its name is configurable (nameOverride), so this is a DEFAULT and not a
# constant: --provider-selector overrides it. Guessing it would be the wrong kind of specific.
DEFAULT_PROVIDER_SELECTOR = "app.kubernetes.io/name=oasgen-provider"


def _deployments(ctx, kubeconfig, selector, failures):
    """Deployments matching a selector, ACROSS ALL NAMESPACES, always.

    Never limited by --namespace: a controller may run in a different namespace from the resources it
    reconciles, and narrowing the search would report "none running" while one is running next door.
    That is the same zero-target failure as a wrong selector, through a different door --
    azuredevops-provider-kog found this one too.
    """
    p = kubectl(["get", "deploy", "-l", selector, "-A", "-o", "json"], ctx, kubeconfig, check=False)
    if p.returncode != 0:
        failures.append("could not list Deployments for %s: %s" % (selector, p.stderr.strip()))
        return None
    return json.loads(p.stdout).get("items", [])


def _pods(ctx, kubeconfig, selector, failures):
    p = kubectl(["get", "pod", "-l", selector, "-A", "-o", "json"], ctx, kubeconfig, check=False)
    if p.returncode != 0:
        failures.append("could not list Pods for %s: %s" % (selector, p.stderr.strip()))
        return None
    return json.loads(p.stdout).get("items", [])


def not_quiesced(ctx, kubeconfig, selector, failures):
    """Reasons the thing matching `selector` can still write. Empty means it cannot.

    READY REPLICAS IS THE WRONG TEST, and it was the first one here. A Deployment that is starting,
    one whose pod is not ready yet, and one whose pod is still terminating all report 0 ready -- and
    every one of them can still reconcile and write. So the test is: spec.replicas == 0 AND no pod
    is left. Found by azuredevops-provider-kog.

    Returns None when the queries failed, which is UNKNOWN and must not be read as quiesced.
    """
    deps = _deployments(ctx, kubeconfig, selector, failures)
    if deps is None:
        return None
    reasons = []
    for d in deps:
        md, spec = d["metadata"], d.get("spec", {})
        want = spec.get("replicas", 1)
        if want != 0:
            reasons.append("%s/%s has spec.replicas=%s" % (md["namespace"], md["name"], want))
    pods = _pods(ctx, kubeconfig, selector, failures)
    if pods is None:
        return None
    for pod in pods:
        md = pod["metadata"]
        phase = pod.get("status", {}).get("phase", "?")
        if phase not in ("Succeeded", "Failed"):
            reasons.append("pod %s/%s is still %s%s" % (md["namespace"], md["name"], phase,
                                                       " (terminating)" if md.get("deletionTimestamp") else ""))
    return reasons, len(deps)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--context", help="kube context to use. Always passed explicitly; this script never "
                                     "reads or writes the current-context.")
    ap.add_argument("--kubeconfig")
    ap.add_argument("--namespace", help="limit the RESOURCES to one namespace. Default: all. It never "
                                        "limits the search for controllers, which is always cluster-wide.")
    ap.add_argument("--provider-selector", default=DEFAULT_PROVIDER_SELECTOR,
                    help="label selector for the provider itself (default: %(default)s). Its name is "
                         "configurable, so override this if yours differs.")
    ap.add_argument("--apply", action="store_true", help="actually clear. Without it, nothing is written.")
    ap.add_argument("--force", action="store_true", help="clear even while the provider or a generated "
                                                         "controller can still write. See the docstring.")
    args = ap.parse_args()

    # EVERY FAILURE LANDS HERE AND IS PRINTED LAST, and the exit code follows it.
    #
    # This script used to warn on stderr for a failed list or patch and still end with "cleared: N" and
    # exit 0. Every resource it missed is then pushed by the older controller -- precisely the event it
    # exists to prevent -- and the operator had a success to read. A partial result reported as success
    # is worse here than a hard failure, because the next step is irreversible for the credential.
    # Found by azuredevops-provider-kog.
    failures = []

    kinds = discover_kinds(args.context, args.kubeconfig)
    if not kinds:
        # A TRUE ZERO AND A BROKEN QUERY LOOK THE SAME HERE, so say which this is.
        print("No CRD declares status.%s. Either no generated CRD is installed, or this cluster never "
              "ran a version that records it. Nothing to do." % FIELD)
        return 0

    # ONE PASS PER plural.group. A kind with several served versions appeared once per version, so a
    # dry run counted every resource twice and the operator read an inflated number. The resources are
    # the same objects whichever served version addresses them. Found by azuredevops-provider-kog.
    by_resource = {}
    for group, version, plural, namespaced in kinds:
        by_resource.setdefault((group, plural, namespaced), []).append(version)
    print("Kinds declaring status.%s: %d, over %d distinct resource(s)."
          % (FIELD, len(kinds), len(by_resource)))

    # --- can anything still write? Provider FIRST, because it restores the controllers. ---
    for what, selector in (("provider", args.provider_selector),
                           ("generated controllers", GENERATED_CONTROLLER_SELECTOR)):
        probe = not_quiesced(args.context, args.kubeconfig, selector, failures)
        if probe is None:
            print("Could not establish whether the %s can still write. That is UNKNOWN, not quiesced."
                  % what, file=sys.stderr)
            if not args.force:
                sys.exit("REFUSING: re-run once the cluster is reachable, or pass --force.")
            continue
        reasons, found = probe
        if not found and not reasons:
            # A REAL AND LEGITIMATE ZERO, printed with its selector rather than assumed -- it is also
            # exactly what a wrong selector looks like.
            print("%s matching %s: 0 Deployments, 0 pods." % (what.capitalize(), selector))
            continue
        if reasons:
            msg = ("the %s can still write (%d Deployment(s) matched):\n  - %s"
                   % (what, found, "\n  - ".join(reasons[:10])))
            if what == "provider":
                msg += ("\n  The provider Applies every generated Deployment, so stopping the "
                        "controllers while it runs does not keep them stopped.")
            if not args.force:
                sys.exit("REFUSING: " + msg)
            print("WARNING (--force): " + msg, file=sys.stderr)
        else:
            print("%s matching %s: %d Deployment(s), all at spec.replicas=0 with no pods left."
                  % (what.capitalize(), selector, found))

    # --- clear ---
    cleared = skipped = 0
    for (group, plural, namespaced), versions in sorted(by_resource.items()):
        # plural.group addresses the resource unambiguously even when two groups share a plural.
        res = "%s.%s" % (plural, group)
        get = ["get", res, "-o", "json"]
        get += ["-n", args.namespace] if (args.namespace and namespaced) else (["-A"] if namespaced else [])
        p = kubectl(get, args.context, args.kubeconfig, check=False)
        if p.returncode != 0:
            failures.append("could not list %s (served: %s): %s"
                            % (res, ",".join(sorted(versions)), p.stderr.strip()))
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
                failures.append("could not clear %s %s/%s: %s"
                                % (res, md.get("namespace", "-"), md["name"], q.stderr.strip()))
                continue
            print("cleared %s %s/%s" % (res, md.get("namespace", "-"), md["name"]))
            cleared += 1

    verb = "cleared" if args.apply else "would clear"
    print("\n%s: %d resource(s). Already empty: %d." % (verb, cleared, skipped))

    if failures:
        print("\nFAILURES: %d. The run is INCOMPLETE." % len(failures), file=sys.stderr)
        for f in failures:
            print("  - " + f, file=sys.stderr)
        print("\nDO NOT INSTALL THE OLDER VERSION YET. Every resource not cleared above will have its "
              "credential re-sent by it. Fix the cause, re-run, and require a zero-failure run.",
              file=sys.stderr)
        return 1

    if not args.apply:
        print("Nothing was written. Re-run with --apply.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
