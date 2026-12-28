#!/usr/bin/env python3
"""Fail when a PUBLISHED chart's version, its appVersion and the images it deploys disagree.

WHY THIS EXISTS. 1.24.1 was tagged on `release/1.24` while 1.25.0 was this repository's newest tag. The
shared release workflow's app_version default is "the latest semver tag of the app repo", so all three
charts published carrying `appVersion: 1.25.0`. Every image tag defaults to `.Chart.AppVersion` --
including the template used for every generated controller -- so installing chart 1.24.1 started
oasgen-provider:1.25.0 and rest-dynamic-controller:1.25.0. The release existed precisely to carry one
repair WITHOUT anything from 1.25.0.

WHAT MADE IT INVISIBLE. Every signal was green. The release run succeeded; the `verify-images` gate
passed because it probed 1.25.0's images, which exist; all five artifacts pulled. Nothing compared the
chart's stamped version against the images it would actually run. A consumer's own test round would also
have passed, against the wrong binary.

SO THIS CHECKS THE ARTIFACT, NOT THE RUN. It reads what is actually in the registry, anonymously, the way
a consumer pulls -- not the workflow's own logs, which reported success throughout.

EXIT 0 agree. 1 disagree. 2 VOID -- something could not be read, which must NOT pass as agreement.
"""
import json
import sys
import urllib.error
import urllib.request

ORG = "krateo-platformops"
CHARTS = ["oasgen-provider", "oasgen-provider-crds", "controller-render-service"]
IMAGES = ["oasgen-provider", "rest-dynamic-controller"]
MANIFEST_TYPES = ",".join([
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.docker.distribution.manifest.v2+json",
])


def _get(url, token=None, accept=None):
    req = urllib.request.Request(url)
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    if accept:
        req.add_header("Accept", accept)
    return urllib.request.urlopen(req, timeout=30).read()


def _token(repo):
    return json.loads(_get(f"https://ghcr.io/token?scope=repository:{repo}:pull"))["token"]


def chart_metadata(name, version):
    """The chart's own Chart.yaml as published: the manifest's config blob."""
    repo = f"{ORG}/charts/{name}"
    tok = _token(repo)
    man = json.loads(_get(f"https://ghcr.io/v2/{repo}/manifests/{version}", tok, MANIFEST_TYPES),
                     strict=False)
    blob = _get(f"https://ghcr.io/v2/{repo}/blobs/{man['config']['digest']}", tok)
    return json.loads(blob, strict=False)


def image_exists(name, version):
    repo = f"{ORG}/{name}"
    try:
        _get(f"https://ghcr.io/v2/{repo}/manifests/{version}", _token(repo), MANIFEST_TYPES)
        return True
    except urllib.error.HTTPError as e:
        if e.code == 404:
            return False
        raise


def main(argv):
    if len(argv) != 2:
        print("usage: published-chart-agrees.py <version>")
        return 2
    want = argv[1]

    bad = []
    for name in CHARTS:
        try:
            meta = chart_metadata(name, want)
        except Exception as e:  # noqa: BLE001 -- any failure here is VOID, never a pass
            print(f"VOID: could not read chart {name}:{want} from the registry ({e}). This is NOT a pass: "
                  f"an unreadable chart must never report agreement.")
            return 2
        got_v, got_app = meta.get("version"), meta.get("appVersion")
        if got_v != want:
            bad.append(f"chart {name}: published under {want} but its Chart.yaml says version {got_v}")
        # A chart that declares no appVersion (a pure CRD chart may not) cannot disagree with one.
        if got_app is not None and got_app != want:
            bad.append(f"chart {name}: version {got_v} but appVersion {got_app} -- it would deploy "
                       f"{got_app}'s images, not {want}'s")

    for name in IMAGES:
        try:
            if not image_exists(name, want):
                bad.append(f"image {name}:{want} does not exist, so a chart stamped {want} deploys nothing")
        except Exception as e:  # noqa: BLE001
            print(f"VOID: could not probe image {name}:{want} ({e}). NOT a pass.")
            return 2

    if bad:
        print(f"FAIL: {want} does not agree with itself:")
        for b in bad:
            print(f"  - {b}")
        print("\nA published version is immutable, so this cannot be corrected in place: publish a NEW "
              "version with the values in agreement.")
        return 1

    print(f"OK: {want} agrees -- {len(CHARTS)} chart(s) stamped {want} with appVersion {want}, "
          f"and both images exist at {want}.")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
