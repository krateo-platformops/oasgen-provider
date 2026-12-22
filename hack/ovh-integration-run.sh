#!/usr/bin/env bash
# Run this repo's cluster-provisioning integration suites on a disposable machine.
#
# GENERAL-PURPOSE BY CONSTRUCTION: the package list is DISCOVERED, by grepping for the
# clusterguard call that marks a suite as one that provisions a cluster. Add a sixth suite and
# this script picks it up with no edit; delete one and it stops looking for it. Nothing here is
# specific to a named package, a vendor or a release.
#
# Safe to run anywhere the Docker daemon is disposable. It sets KRATEO_ALLOW_LOCAL_KIND, which the
# guard's own comment reserves for "when you know the Docker daemon is yours" -- true on a throwaway
# VM, NOT true on the shared Mac.
set -uo pipefail

REPO_URL="${REPO_URL:-https://github.com/krateo-platformops/oasgen-provider.git}"
REPO_REF="${REPO_REF:-main}"
GO_VERSION="${GO_VERSION:-1.26.10}"
# PINNED, all three. An unpinned toolchain makes a green run unreproducible and a red one
# unattributable: "it passed last week" stops being a statement about this repo. kind's version also
# pins the NODE IMAGE, because each kind binary defaults to the image built with it -- so this line
# decides which Kubernetes the suites actually run against, not just which CLI downloads.
#
# To bump: change the number here, in one commit, on its own. Do not reach for "latest".
KIND_VERSION="${KIND_VERSION:-v0.33.0}"
KUBECTL_VERSION="${KUBECTL_VERSION:-v1.38.0}"
OUT="${OUT:-/tmp/results}"
mkdir -p "$OUT"
exec > >(tee -a "$OUT/run.log") 2>&1

say() { printf '\n=== %s ===\n' "$*"; }
export DEBIAN_FRONTEND=noninteractive

say "machine"
uname -srm; nproc; free -g | head -2; df -h / | tail -1

# NOT PINNED, deliberately: docker.io/git/curl come from Ubuntu's archive for the image's release,
# so they are already fixed by the image, and apt version pins go stale as the archive moves and then
# fail the install outright. The Docker SERVER version is printed below so a result still records it.
say "install docker, git, curl"
sudo apt-get update -qq
sudo apt-get install -y -qq docker.io git curl ca-certificates >/dev/null
sudo systemctl start docker
sudo docker version --format '{{.Server.Version}}' || { echo "FATAL: docker not usable"; exit 1; }

say "install go ${GO_VERSION}"
ARCH=$(dpkg --print-architecture)
curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz" -o /tmp/go.tgz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf /tmp/go.tgz
export PATH=/usr/local/go/bin:$PATH:/root/go/bin
go version || { echo "FATAL: go not usable"; exit 1; }

say "install kind + kubectl"
KARCH=$([ "$ARCH" = "arm64" ] && echo arm64 || echo amd64)
curl -fsSL "https://kind.sigs.k8s.io/dl/${KIND_VERSION}/kind-linux-${KARCH}" -o /tmp/kind
sudo install -m 0755 /tmp/kind /usr/local/bin/kind
# ASSERT THE PIN TOOK. A pin nobody checks is a comment: a redirect, a cached proxy or a typo in the
# version string all yield a working binary of the WRONG version, and the suites would then run
# against a Kubernetes nobody chose. kind prints "kind v0.33.0 go1.x ..." -- match the first field.
kind_got=$(kind version | awk '{print $2}')
[ "$kind_got" = "$KIND_VERSION" ] || { echo "FATAL: kind is $kind_got, pinned $KIND_VERSION"; exit 1; }
echo "kind $kind_got (pinned)"

curl -fsSL "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${KARCH}/kubectl" -o /tmp/kubectl
sudo install -m 0755 /tmp/kubectl /usr/local/bin/kubectl
kubectl_got=$(kubectl version --client=true -o json 2>/dev/null | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p' | head -1)
[ "$kubectl_got" = "$KUBECTL_VERSION" ] || { echo "FATAL: kubectl is ${kubectl_got:-unreadable}, pinned $KUBECTL_VERSION"; exit 1; }
echo "kubectl $kubectl_got (pinned)"

say "clone ${REPO_URL} @ ${REPO_REF}"
git clone -q "$REPO_URL" /tmp/src
cd /tmp/src && git checkout -q "$REPO_REF"
SHA=$(git rev-parse HEAD); echo "HEAD=$SHA"
echo "$SHA" > "$OUT/commit.txt"
# The toolchain goes NEXT TO the result. A summary.tsv without it cannot be compared with last
# week's: the reader has no way to tell a code change from a kind bump.
{ echo "commit=$SHA"; echo "go=$GO_VERSION"; echo "kind=$KIND_VERSION"; echo "kubectl=$KUBECTL_VERSION"; } > "$OUT/toolchain.txt"

say "DISCOVER the suites that provision a cluster"
# The marker: a TestMain that calls the guard. Quote the glob; this box's grep is GNU grep.
mapfile -t PKGS < <(grep -rl "clusterguard.RequireProvisioningAllowed" --include='*_test.go' go/ \
                    | xargs -r -n1 dirname | sort -u)
printf 'found %d:\n' "${#PKGS[@]}"; printf '  %s\n' "${PKGS[@]}"
if [ "${#PKGS[@]}" -eq 0 ]; then echo "FATAL: discovery found nothing -- marker changed?"; exit 1; fi

say "run each suite separately, as root so the docker socket is usable"
# Separately, so one failure cannot hide the others and each gets its own timing.
: > "$OUT/summary.tsv"
printf 'exit\tseconds\tpackage\n' >> "$OUT/summary.tsv"
FAILED=0
for p in "${PKGS[@]}"; do
  mod="${p%%/internal/*}"; rel="./${p#"$mod"/}"
  safe=$(echo "$p" | tr '/' '_')
  echo "--- $p (module $mod) ---"
  start=$(date +%s)
  ( cd "$mod" && sudo -E env "PATH=$PATH" KRATEO_ALLOW_LOCAL_KIND=1 \
      go test -tags=integration -timeout=40m -count=1 -v "$rel" ) \
      > "$OUT/${safe}.log" 2>&1
  rc=$?; secs=$(( $(date +%s) - start ))
  printf '%d\t%d\t%s\n' "$rc" "$secs" "$p" >> "$OUT/summary.tsv"
  echo "exit=$rc in ${secs}s  (log: ${safe}.log)"
  tail -5 "$OUT/${safe}.log"
  [ "$rc" -ne 0 ] && FAILED=1
  sudo docker ps -aq | xargs -r sudo docker rm -f >/dev/null 2>&1 || true
done

say "SUMMARY"
column -t -s "$(printf '\t')" "$OUT/summary.tsv" 2>/dev/null || cat "$OUT/summary.tsv"
echo; echo "commit: $SHA"; cat "$OUT/toolchain.txt"
echo "overall: $([ $FAILED -eq 0 ] && echo PASS || echo FAIL)"
exit "$FAILED"
