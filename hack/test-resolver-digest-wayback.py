#!/usr/bin/env python3
"""Tests for resolver-digest-wayback.py, for the parts that need no cluster.

The regression that matters most is the last one: the first version of this script selected
generated controllers by a label no object in any cluster carries, so its safety refusal measured
nothing and passed at its loudest. A test for "the selector is the right one" cannot be written
without a cluster; a test for "zero found is not reported as quiesced" can.
"""

import importlib.util
import json
import pathlib
import sys

HERE = pathlib.Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("wayback", HERE / "resolver-digest-wayback.py")
wayback = importlib.util.module_from_spec(spec)
spec.loader.exec_module(wayback)

failures = []


def check(name, got, want):
    if got != want:
        failures.append("%s: got %r, want %r" % (name, got, want))


# --- declares_field -------------------------------------------------------------------------
declaring = {"properties": {"status": {"properties": {"resolvedResolversDigest": {"type": "string"}}}}}
check("a schema that declares the field", wayback.declares_field(declaring), True)

# A kind that has a status but not this field. This is the common case on a real cluster and must
# not be swept in: patching it would be refused, or worse, accepted and pruned.
other = {"properties": {"status": {"properties": {"somethingElse": {"type": "string"}}}}}
check("a status without the field", wayback.declares_field(other), False)

check("no status at all", wayback.declares_field({"properties": {"spec": {}}}), False)
check("an empty schema", wayback.declares_field({}), False)
check("a null schema", wayback.declares_field(None), False)

# x-kubernetes-preserve-unknown-fields: the field is NOT declared, so a patch would be stored but
# the controller's own schema is what matters. Treated as not declaring, deliberately.
check("preserve-unknown status", wayback.declares_field(
    {"properties": {"status": {"x-kubernetes-preserve-unknown-fields": True}}}), False)

# --- the field name is the one the controller writes ----------------------------------------
# A PINNED CONSTANT, because the script and the controller agree only by having the same string.
src = (HERE.parent / "go/rest-dynamic-controller/internal/controllers/resolver_digest.go").read_text()
needle = 'statusResolvedResolversDigest = "%s"' % wayback.FIELD
if needle not in src:
    failures.append("the script's FIELD (%r) is not the constant the controller writes; "
                    "looked for %r" % (wayback.FIELD, needle))
# CONTROL: the file really is the one holding that constant, so a rename cannot pass by not matching.
if "statusResolvedResolversDigest" not in src:
    failures.append("control failed: resolver_digest.go does not mention the constant at all")

# --- the selector is not the platform-wide one -----------------------------------------------
# The first version used managed-by=oasgen-provider, which matches nothing; managed-by=krateo
# matches every chart in the platform. Neither is acceptable, and both are easy to reintroduce.
if wayback.GENERATED_CONTROLLER_SELECTOR != "ogen.krateo.io/api-group":
    failures.append("the generated-controller selector changed to %r; a selector that matches "
                    "nothing makes the safety refusal pass on zero targets, and one that matches "
                    "the whole platform judges components this script has no business judging"
                    % wayback.GENERATED_CONTROLLER_SELECTOR)
check("the selector is a key-existence selector, not a key=value one",
      "=" in wayback.GENERATED_CONTROLLER_SELECTOR, False)

# And it must be a label the generated Deployment actually carries.
asset = (HERE.parent / "helm/oasgen-provider/assets/rdc/deployment.yaml").read_text()
if wayback.GENERATED_CONTROLLER_SELECTOR not in asset:
    failures.append("the selector %r does not appear in the generated Deployment's own asset, so it "
                    "would match no controller" % wayback.GENERATED_CONTROLLER_SELECTOR)

# --- not_quiesced: READY REPLICAS WAS THE WRONG TEST -------------------------------------------
# A starting, not-ready or terminating pod all report 0 ready and can all still write. These cases
# are the reason the test is spec.replicas plus "is any pod left", and each would have passed under
# the readyReplicas version.

class FakeResult:
    def __init__(self, stdout, rc=0, stderr=""):
        self.stdout, self.returncode, self.stderr = stdout, rc, stderr


def fake_kubectl(deploys, pods, fail_on=None):
    """Stand in for kubectl. `fail_on` is "deploy" or "pod" to simulate a failed query."""
    def inner(args, ctx, kubeconfig, check=True):
        kind = args[1]
        if fail_on and kind.startswith(fail_on):
            return FakeResult("", rc=1, stderr="the cluster said no")
        items = deploys if kind.startswith("deploy") else pods
        return FakeResult(json.dumps({"items": items}))
    return inner


def dep(ns, name, replicas):
    spec = {} if replicas is None else {"replicas": replicas}
    return {"metadata": {"namespace": ns, "name": name}, "spec": spec, "status": {"readyReplicas": 0}}


def pod(ns, name, phase="Running", terminating=False):
    md = {"namespace": ns, "name": name}
    if terminating:
        md["deletionTimestamp"] = "2026-12-24T19:00:00Z"
    return {"metadata": md, "status": {"phase": phase}}


real_kubectl = wayback.kubectl
try:
    # Scaled to 0 and no pods left: the only state that is actually quiesced.
    wayback.kubectl = fake_kubectl([dep("ns", "c", 0)], [])
    fs = []
    check("scaled to 0, no pods -> quiesced", wayback.not_quiesced(None, None, "sel", fs), ([], 1))
    check("and no failures recorded", fs, [])

    # readyReplicas is 0 in EVERY fixture here, so each of the next three passed before.
    wayback.kubectl = fake_kubectl([dep("ns", "c", 1)], [])
    reasons, _ = wayback.not_quiesced(None, None, "sel", [])
    check("spec.replicas=1 with 0 ready -> NOT quiesced", len(reasons), 1)

    wayback.kubectl = fake_kubectl([dep("ns", "c", None)], [])
    reasons, _ = wayback.not_quiesced(None, None, "sel", [])
    check("absent replicas defaults to 1, not 0", len(reasons), 1)

    wayback.kubectl = fake_kubectl([dep("ns", "c", 0)], [pod("ns", "c-xyz", terminating=True)])
    reasons, _ = wayback.not_quiesced(None, None, "sel", [])
    check("a terminating pod -> NOT quiesced", len(reasons), 1)
    if reasons and "terminating" not in reasons[0]:
        failures.append("the terminating pod's reason should say so: %r" % reasons[0])

    # A finished pod is not a writer.
    wayback.kubectl = fake_kubectl([dep("ns", "c", 0)], [pod("ns", "c-old", phase="Succeeded")])
    check("a Succeeded pod -> still quiesced",
          wayback.not_quiesced(None, None, "sel", [])[0], [])

    # A FAILED QUERY IS UNKNOWN, NOT QUIESCED. Returning [] here would read as "safe to proceed".
    for which in ("deploy", "pod"):
        wayback.kubectl = fake_kubectl([dep("ns", "c", 0)], [], fail_on=which)
        fs = []
        check("a failed %s query -> None (unknown)" % which,
              wayback.not_quiesced(None, None, "sel", fs), None)
        check("and the failure is recorded for the final tally (%s)" % which, len(fs), 1)
finally:
    wayback.kubectl = real_kubectl

# The provider has its own selector, and it is a default rather than a constant because the
# provider's name is configurable.
if not wayback.DEFAULT_PROVIDER_SELECTOR:
    failures.append("no provider selector: the provider Applies the generated Deployments, so a run "
                    "that does not check it can clear the field under controllers coming back up")

if failures:
    print("FAIL (%d)" % len(failures))
    for f in failures:
        print("  - " + f)
    sys.exit(1)
print("ok - resolver-digest-wayback")
