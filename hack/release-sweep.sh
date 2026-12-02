#!/usr/bin/env bash
# sweep.sh <version> -- are all five release artifacts published?
#
# TWO INSTRUMENTS, because the five rows are two different path shapes and one probe
# cannot see both:
#   charts/*  -> `helm show chart oci://...`, which asks through the OCI client that
#                actually pulls, so it sees what `helm install` would see. A raw registry
#                manifest probe returns 404 for chart paths at EVERY version.
#   images    -> a registry manifest probe, which also yields the platform list.
#
# CONTROLS ARE PER SHAPE and the output is gated on all four. An image-path control that
# passes says nothing about a chart row -- that mistake read a fully published release as
# 2/5 twice in one day.
set -u
V="${1:?usage: sweep.sh <version>}"
PREV="${2:-}"                      # the outgoing version, as the positive control
IMPOSSIBLE="9.99.9"
REG="ghcr.io/krateo-platformops"
OWNER="krateo-platformops"; REPO="oasgen-provider"
CHARTS=(charts/oasgen-provider charts/oasgen-provider-crds charts/controller-render-service)
# Charts that ship NO image: 4 files, 0 templates containing `image:`, 0 Deployments. They have no
# appVersion to set, so requiring one is a FALSE POSITIVE -- which the first run of the link check
# below duly produced. An absence with a legitimate cause needs its own branch, not a louder alarm.
IMAGELESS=(charts/oasgen-provider-crds)
IMAGES=(oasgen-provider rest-dynamic-controller)

# ====================================================================================================
# ARM 0 -- A NAME PREFLIGHT, BEFORE ANY VERSION IS PROBED.
#
# Every arm below reduces its probe to "is the status 200?", so a WRONG PACKAGE NAME and an UNPUBLISHED
# VERSION produce the identical answer: 0. That is not hypothetical. Through 0.33.0 and 0.34.0 this
# repo's release was verified against `charts/rest-dynamic-controller`, a package that has never existed
# -- RDC ships as an image only -- and the check could not fail for the right reason, so it silently
# stopped being a check. `retracted-versions.yaml` and the release-artifact-set note both record it and
# the code still had the defect.
#
# WHAT GHCR'S STATUSES ACTUALLY MEAN ANONYMOUSLY (measured 2026-12-02 with aruba-provider-kog, and the
# FIRST reading of this was wrong in the same way the defect was -- see below):
#
#   200 -- present and visible to this caller
#   404 -- MANIFEST_UNKNOWN on a manifest -> the package exists and that TAG does not.
#          THE ONLY UNAMBIGUOUS NEGATIVE.
#   403 -- NOT VISIBLE TO THIS CALLER. Absent OR private, and anonymously those are
#          INDISTINGUISHABLE. It is a fact about access, not about the world.
#
#   token  charts/oasgen-provider                  200     charts/definitely-not-real-xyz  403
#   token  krateo-zendesk-kog/plugin               403  <- EXISTS, published, visibility=private
#   man    charts/oasgen-provider:9.9.9            404     charts/definitely-not-real-xyz:x  403
#
# THE FIRST VERSION OF THIS ARM PRINTED "NO SUCH PACKAGE" ON A 403 AND WAS CAUGHT BEFORE SHIPPING. That
# is the same error as the defect it fixes -- a status read as a fact about the world when it is a fact
# about our access -- and it would have been worse, because it converts "I may not look" into a confident
# false claim about someone else's naming. `charts/rest-dynamic-controller` genuinely IS a wrong name, but
# we know that from `ls helm/`, never from the 403.
#
# To settle a 403, re-ask AUTHENTICATED, or read the org listing, which carries visibility:
#   gh api /orgs/krateo-platformops/packages?package_type=container --paginate
#
# `helm show chart` collapses both into "not found", which is why the chart instrument above cannot make
# this distinction and why it belongs here as its own arm.
#
# A wrong name is a VOID, never an absence: it means the question never reached the subject, so no verdict
# below is interpretable. This exits non-zero and refuses to run the sweep, rather than reporting 0 of 5.
echo "ARM 0 -- every package name is VISIBLE (a 403 is a VOID, never an absence)"
name_status() { curl -s -o /dev/null -w "%{http_code}" \
          "https://ghcr.io/token?service=ghcr.io&scope=repository:krateo-platformops/$1:pull"; }

# THE FALSIFIER RUNS FIRST, AND NOTHING IS PROBED UNTIL IT PASSES.
#
# Raised by installer, via aruba-provider-kog: a falsifier that runs LAST is not a precondition. The first
# version of this arm probed all five names, PRINTED "200 exists" for each, and only then asked whether the
# instrument could say no. The exit code was gated correctly, but five apparent results were already on
# screen and in the log -- and a reader, or a grep for "exists", cannot tell those from real ones. If the
# token endpoint answered 200 for everything (a proxy, a captive portal, an auth change), the output was
# indistinguishable from a healthy run right up to the last line.
#
# So: establish that a name we invented is NOT visible, refuse outright if it is, and only then ask about
# the real five.
#
# WHAT THIS CONTROL DOES NOT ESTABLISH: it shows one invented name is not visible. It does NOT license
# reading any other 403 as absence, because a published package with visibility=private answers
# identically (krateo-zendesk-kog/plugin, measured).
ctl_name="charts/this-package-cannot-exist-$$"
ctl=$(name_status "$ctl_name")
printf "  %-40s %s  FALSIFIER, must be 403 (runs before any real probe)\n" "$ctl_name" "$ctl"
if [ "$ctl" != "403" ]; then
  echo "  VOID: the falsifier did not return 403, so this instrument cannot say no." >&2
  echo "  NOTHING WAS PROBED. Any 200 it reported would be unreadable, so none was requested." >&2
  exit 2
fi

void=0; checked=0
for pkg in "${CHARTS[@]}" "${IMAGES[@]}"; do
  st=$(name_status "$pkg"); checked=$((checked+1))
  case "$st" in
    200) printf "  %-40s %s  exists\n" "$pkg" "$st" ;;
    403) printf "  %-40s %s  VOID: not visible (absent OR private -- cannot tell)\n" "$pkg" "$st"; void=$((void+1)) ;;
    *)   printf "  %-40s %s  VOID: unexpected status\n" "$pkg" "$st"; void=$((void+1)) ;;
  esac
done
if [ "${checked:-0}" -eq 0 ] || [ "$void" -gt 0 ]; then
  echo "  REFUSING TO SWEEP: $void of $checked package names are not visible to this caller." >&2
  echo "  A 403 does NOT say the name is wrong -- it says absent or private, and anonymously those" >&2
  echo "  are the same answer. Settle it before reading any row below, by one of:" >&2
  echo "    gh api /orgs/$OWNER/packages?package_type=container --paginate   # carries visibility" >&2
  echo "    ls helm/ plus the two images                                     # our own ground truth" >&2
  echo "  Either way a 0 from an unseen package is indistinguishable from an unpublished version." >&2
  exit 2
fi
echo "  OK: falsifier 403 first, then $checked of $checked names exist."
echo

chart_has() { helm show chart "oci://$REG/$1" --version "$2" 2>&1 | grep -qE "^version: $2$" && echo 1 || echo 0; }
tok() { curl -s "https://ghcr.io/token?service=ghcr.io&scope=repository:krateo-platformops/$1:pull" \
          | python3 -I -c "import json,sys; print(json.load(sys.stdin).get('token',''))"; }
img_has() { local t; t=$(tok "$1"); [ "$(curl -s -o /dev/null -w "%{http_code}" -H "Authorization: Bearer $t" \
          -H "Accept: application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json" \
          "https://ghcr.io/v2/krateo-platformops/$1/manifests/$2")" = "200" ] && echo 1 || echo 0; }
img_plat() { local t; t=$(tok "$1"); curl -s -H "Authorization: Bearer $t" -H "Accept: application/vnd.oci.image.index.v1+json" \
          "https://ghcr.io/v2/krateo-platformops/$1/manifests/$2" | python3 -I -c "
import json,sys
try: d=json.load(sys.stdin)
except Exception: print('UNREADABLE'); raise SystemExit
ms=d.get('manifests',[])
ps=sorted({m['platform']['os']+'/'+m['platform']['architecture'] for m in ms if m.get('platform',{}).get('architecture') not in (None,'unknown')})
print((','.join(ps) or 'NONE')+'  attestations='+str(sum(1 for m in ms if m.get('platform',{}).get('architecture')=='unknown')))
"; }

if [ -z "$PREV" ]; then echo "FATAL: pass the OUTGOING version as arg 2; it is the positive control"; exit 2; fi

# ====================================================================================================
# TWO ARMS THE REGISTRY CANNOT SEE, placed BEFORE the sweep deliberately: the sweep exits 0 early when
# fewer than five artifacts are published, so an arm added after it would be silently skipped on exactly
# the runs where something is wrong. An arm that never runs must not look like a pass.
#
# Neither is a registry question. The registry says an artifact EXISTS; these say the commit it was built
# from was green, and that the workflows which build it actually did work. 0.91.0 is why: its release-oci
# run reported conclusion=success with ZERO jobs (startup_failure), so nothing was packaged, nothing was
# pushed, and no row below would have been wrong -- they would simply all have read 0 and been blamed on
# timing.
#
# A startup_failure yields jobs=0 AND zero check runs, which through the check-runs API is
# INDISTINGUISHABLE from "no checks configured". So both arms require a NON-ZERO count before any
# "nothing failed" verdict means anything. Raised by the nova session, who nearly cut a verification tag
# on that reading.
# ====================================================================================================
ci_ok=1
echo "TAG COMMIT CI (not a registry question -- the registry cannot tell you the commit was green):"
tagsha() {   # an ANNOTATED tag needs one more hop: ref -> tag object -> commit
  local t o ty
  o=$(gh api "repos/$OWNER/$REPO/git/ref/tags/$1" --jq '.object.sha' 2>/dev/null) || return 1
  ty=$(gh api "repos/$OWNER/$REPO/git/ref/tags/$1" --jq '.object.type' 2>/dev/null)
  if [ "$ty" = tag ]; then gh api "repos/$OWNER/$REPO/git/tags/$o" --jq '.object.sha' 2>/dev/null; else printf '%s' "$o"; fi
}
checkruns() {
  local sha=$1 tot fail pend
  tot=$(gh api "repos/$OWNER/$REPO/commits/$sha/check-runs" --jq '.check_runs|length' 2>/dev/null)
  fail=$(gh api "repos/$OWNER/$REPO/commits/$sha/check-runs" --jq '[.check_runs[]|select(.conclusion=="failure")|.name]|join(", ")' 2>/dev/null)
  pend=$(gh api "repos/$OWNER/$REPO/commits/$sha/check-runs" --jq '[.check_runs[]|select(.status!="completed")|.name]|join(", ")' 2>/dev/null)
  printf '%s|%s|%s' "${tot:-0}" "$fail" "$pend"
}
for ver in "$V" "$PREV"; do
  sha=$(tagsha "$ver")
  if [ -z "$sha" ]; then
    printf "  %-10s UNREADABLE: no tag ref. This is a broken instrument, NOT evidence the release is fine.\n" "$ver"
    ci_ok=0; continue
  fi
  IFS='|' read -r tot fail pend <<EOF2
$(checkruns "$sha")
EOF2
  printf "  %-10s %s  check-runs=%s failed=[%s] not-completed=[%s]\n" "$ver" "${sha:0:8}" "$tot" "$fail" "$pend"
  # A ZERO count is the startup_failure shape, and it passes "nothing failed" trivially.
  { [ "${tot:-0}" -gt 0 ] && [ -z "$fail" ] && [ -z "$pend" ]; } || ci_ok=0
done
# $PREV is the POSITIVE CONTROL: it is an older, known-good release, so if its row is not clean the
# query itself is wrong and the row for $V above cannot be read either.
echo "  (the $PREV row is the positive control: a released tag whose CI must read clean)"

runs_ok=1
echo "RELEASE RUNS (conclusion AND job count -- 0.91.0 reported success with 0 jobs):"
# --limit 200, not a default: measured 0 matches at limit 40 and 3 at limit 200 for a tag 90 minutes
# old, once other PR activity pushed the release runs out of the window. A limit is a silent horizon.
allruns=$(gh run list --limit 200 --json name,status,conclusion,headBranch,databaseId \
            --jq '.[] | "\(.headBranch)\t\(.databaseId)\t\(.name)\t\(.status)\t\(.conclusion // "-")"' 2>/dev/null)
for ver in "$V" "$PREV"; do
  rows=$(printf '%s\n' "$allruns" | awk -F'\t' -v v="$ver" '$1==v')
  cnt=$(printf '%s\n' "$rows" | grep -c . || true)
  if [ "${cnt:-0}" -eq 0 ]; then
    printf "  %-10s NO RUN MATCHED -- the limit may not reach back far enough, or the tag never ran.\n" "$ver"
    printf "  %-10s This is an unreadable instrument, NOT evidence that the release is fine.\n" ""
    runs_ok=0; continue
  fi
  printf "  %-10s %s run(s)\n" "$ver" "$cnt"
  while IFS=$'\t' read -r _ rid rname rstatus rconc; do
    [ -z "$rid" ] && continue
    njobs=$(gh run view "$rid" --json jobs --jq '.jobs|length' 2>/dev/null)
    printf "    %-16s %s/%s  jobs=%s\n" "$rname" "$rstatus" "$rconc" "${njobs:-0}"
    # A conclusion of success with ZERO jobs is the 0.91.0 defect, and it is the one this arm exists for.
    { [ "$rstatus" = completed ] && [ "$rconc" = success ] && [ "${njobs:-0}" -gt 0 ]; } || runs_ok=0
  done <<EOF3
$rows
EOF3
done
echo "  (the $PREV rows are the positive control: if they are absent the limit is the problem, not the release)"

echo "CONTROLS, one pair per path shape:"
CP=$(chart_has "${CHARTS[0]}" "$PREV"); CN=$(chart_has "${CHARTS[0]}" "$IMPOSSIBLE")
IP=$(img_has  "${IMAGES[0]}" "$PREV"); IN=$(img_has  "${IMAGES[0]}" "$IMPOSSIBLE")
printf "  CHART path  %s@%s=%s (want 1)   @%s=%s (want 0)\n" "${CHARTS[0]}" "$PREV" "$CP" "$IMPOSSIBLE" "$CN"
printf "  IMAGE path  %s@%s=%s (want 1)   @%s=%s (want 0)\n" "${IMAGES[0]}" "$PREV" "$IP" "$IMPOSSIBLE" "$IN"
if [ "$CP$CN$IP$IN" != "1010" ]; then echo "CONTROLS FAILED -- this measures nothing. Do not read the rows below."; exit 2; fi
echo "BOTH CONTROL PAIRS HOLD"

n=0
for c in "${CHARTS[@]}"; do h=$(chart_has "$c" "$V"); n=$((n+h)); printf "  %-38s %s\n" "$c" "$h"; done
for i in "${IMAGES[@]}"; do h=$(img_has  "$i" "$V"); n=$((n+h)); printf "  %-38s %s\n" "$i" "$h"; done
echo "SWEEP $V: $n/5"

# THE LINK BETWEEN THE TWO SHAPES, which checking each alone cannot see. Both templates resolve
# their image through `defaultTag .Chart.AppVersion` with `image.tag: ""` shipped, so appVersion is
# what a deployed pod actually pulls. A chart published at $V whose appVersion is the PREVIOUS
# release passes every row above and then deploys the old image.
#
# Raised by the installer session, from the other direction: their chart probes verify that a chart
# resolves and say nothing about the image it will pull.
#
# ====================================================================================================
# THE PRECONDITION, AND IT IS NOT GENERAL. "appVersion must equal version" holds ONLY for a chart that
# ships `image.tag: ""` and therefore falls back to appVersion. It is WRONG for:
#   - a WRAPPER chart whose appVersion is deliberately the UPSTREAM app's version (the installer
#     measured 2 of 20: kagent at 0.10.1, krateo-observability at 3.5.0 -- conventions, not defects);
#   - a chart that pins `image.tag` EXPLICITLY, digest included, which is pinned harder than
#     appVersion could ever be (their krateo-slo-rollup: `26.8-alpine@sha256:...`).
# A check that flagged all three would be noise, and noise is how a gate gets ignored.
#
# So the precondition is ASSERTED below rather than assumed: `image.tag` must be empty in the
# published chart. If it ever stops being empty, this check reports that instead of a mismatch.
#
# AND "no appVersion" DOES NOT IMPLY "no image". Their slo-rollup has a CronJob and no appVersion.
# The imageless list below is therefore a list of THIS repo's charts, verified by file content
# (0 templates containing `image:`, 0 Deployments), not an inference from a missing appVersion.
# ====================================================================================================
# ONLY FOR CHARTS THAT RESOLVED ABOVE. A chart that is not published yet returns an EMPTY appVersion,
# which the comparison below would report as `appVersion=<none>  MISMATCH` -- indistinguishable from a
# chart that IS published and points at the wrong image. That false alarm fired on the first pre-publish
# run of this script, on two rows at once, while its own control held.
#
# Third time in this file that an absence with a legitimate cause needed its own branch rather than a
# louder alarm: an imageless chart has no appVersion, a chart pinning image.tag explicitly has no use for
# one, and an unpublished chart has nothing to read. The check is VOID in all three, and says which.
if [ "$n" != "5" ]; then
  echo "CHART -> IMAGE LINK: VOID -- not all artifacts are published yet, so an empty appVersion would"
  echo "                     be indistinguishable from a wrong one. Re-run when the sweep reads 5/5."
  link_ok=1
  echo "VERDICT: INCOMPLETE $n/5"
  exit 0
fi

echo "CHART -> IMAGE LINK:"
link_ok=1
for c in "${CHARTS[@]}"; do
  av=$(helm show chart "oci://$REG/$c" --version "$V" 2>/dev/null | grep -E "^appVersion:" | awk '{print $2}')
  imageless=0; for x in "${IMAGELESS[@]}"; do [ "$x" = "$c" ] && imageless=1; done
  if [ "$imageless" = "1" ]; then
    # A chart with no image must have NO appVersion. One appearing means it grew a workload, and
    # this list is stale -- which is a finding, not a pass.
    if [ -z "$av" ]; then printf "  %-38s no image, no appVersion (expected)\n" "$c"
    else printf "  %-38s appVersion=%s but this chart is listed as IMAGELESS -- the list is stale\n" "$c" "$av"; link_ok=0; fi
  else
  # Assert the precondition: this check is only meaningful while the chart falls back to appVersion.
  tag=$(helm show values "oci://$REG/$c" --version "$V" 2>/dev/null | grep -E "^[[:space:]]*tag:" | head -1 | awk '{print $2}' | tr -d '"')
  if [ -n "$tag" ]; then
    printf "  %-38s image.tag=%s is EXPLICIT -- appVersion is not the image source, check void here\n" "$c" "$tag"
  elif [ "$av" = "$V" ]; then printf "  %-38s appVersion=%s  (image.tag empty, so this is the image)\n" "$c" "$av"
  else printf "  %-38s appVersion=%s  MISMATCH, want %s\n" "$c" "${av:-<none>}" "$V"; link_ok=0; fi
  fi
done
# The control: the OUTGOING chart must link to the OUTGOING version, or this check cannot fail.
pav=$(helm show chart "oci://$REG/${CHARTS[0]}" --version "$PREV" 2>/dev/null | grep -E "^appVersion:" | awk '{print $2}')
printf "  CONTROL %-30s appVersion=%s (want %s)\n" "${CHARTS[0]}@$PREV" "${pav:-<none>}" "$PREV"
[ "$pav" = "$PREV" ] || { echo "  LINK CONTROL FAILED -- the appVersion rows above measure nothing"; link_ok=2; }
if [ "$n" = "5" ] && [ "$link_ok" = "1" ]; then
  echo "MULTI-ARCH (image paths only -- the chart instrument does not yield platforms):"
  for i in "${IMAGES[@]}"; do printf "  %-26s %s\n" "$i" "$(img_plat "$i" "$V")"; done
  printf "  %-26s %s\n" "CONTROL @$PREV" "$(img_plat "${IMAGES[0]}" "$PREV")"
  printf "  %-26s %s\n" "CONTROL @$IMPOSSIBLE" "$(img_plat "${IMAGES[0]}" "$IMPOSSIBLE")"
  if [ "$ci_ok" = "1" ] && [ "$runs_ok" = "1" ]; then echo "VERDICT: GREEN 5/5 + tag CI clean + release runs did work"
    else echo "VERDICT: artifacts 5/5 BUT ci_ok=$ci_ok runs_ok=$runs_ok -- see the two arms above"; fi
else
  if [ "$link_ok" = "2" ]; then echo "VERDICT: LINK CONTROL FAILED -- measures nothing"
  elif [ "$link_ok" = "0" ]; then echo "VERDICT: a chart points at the WRONG image version"
  else echo "VERDICT: INCOMPLETE $n/5"; fi
fi
