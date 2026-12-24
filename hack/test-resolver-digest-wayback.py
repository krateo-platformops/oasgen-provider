#!/usr/bin/env python3
"""Tests for resolver-digest-wayback.py, for the parts that need no cluster.

The regression that matters most is the last one: the first version of this script selected
generated controllers by a label no object in any cluster carries, so its safety refusal measured
nothing and passed at its loudest. A test for "the selector is the right one" cannot be written
without a cluster; a test for "zero found is not reported as quiesced" can.
"""

import importlib.util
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

if failures:
    print("FAIL (%d)" % len(failures))
    for f in failures:
        print("  - " + f)
    sys.exit(1)
print("ok - resolver-digest-wayback")
