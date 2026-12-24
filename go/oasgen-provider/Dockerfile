# Build environment
# -----------------
# The builder base comes through mirror.gcr.io and is pinned by digest, the form this org adopted
# after Docker Hub refused anonymous pulls from the shared CI runners (.github#220). The digest was
# checked equal to Hub's own for library/golang:1.26-trixie, so this is the same bytes by a route
# that does not depend on Hub's anonymous budget. Overridable because the mirror is not guaranteed to
# carry every future tag: pass --build-arg BUILDER_IMAGE=golang:1.26-trixie to go straight to Hub.
ARG BUILDER_IMAGE=mirror.gcr.io/library/golang:1.26-trixie@sha256:d4ca7b1da911392371dfaa6475e733b7a6426da36ab8d28ccc7b0899c8191cf9
# --platform=$BUILDPLATFORM pins the BUILDER to the machine doing the building, so a linux/arm64 target
# is CROSS-COMPILED by a native amd64 toolchain instead of an emulated arm64 one. The shared image-build
# reusable runs on ubuntu-latest and reaches arm64 through docker/setup-qemu-action, and that emulation
# was most of a ~30-minute image build. Go cross-compiles CGO_ENABLED=0 at native speed, so the whole
# emulated builder stage goes away.
#
# NOTHING IN THIS STAGE MAY RUN OR EDIT THE COMPILED BINARY once this flag is set, because the binary is
# now foreign to the builder. That is why `strip` is gone from the build steps below: the builder's strip
# is Debian binutils for the BUILD architecture and does not recognise an aarch64 ELF. Go's own linker
# does the same job for any GOARCH via -s -w, with no host tool involved. A `--version` smoke test, upx,
# objcopy or setcap would break here for the same reason.
FROM --platform=$BUILDPLATFORM ${BUILDER_IMAGE} AS builder
LABEL stage=builder

ARG DEBIAN_FRONTEND=noninteractive

SHELL ["/bin/bash", "-o", "pipefail", "-c"]
# hadolint ignore=DL3008
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates openssl git tzdata && \
  update-ca-certificates && \
  rm -rf /var/lib/apt/lists/*

WORKDIR /src

COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
#
# Retried because proxy.golang.org fails transiently often enough to break releases. Three distinct
# modules flaked in this repo on 2026-10-30 alone -- golang.org/x/text on a docs PR,
# krateo-platformops/plumbing in 0.43.0's IMAGE BUILD, and go.opentelemetry.io/otel in a test job -- each
# needing a manual re-run. The plumbing one left 0.43.0 with its images unpushed and its charts correctly
# withheld, and the installer's pin gate refused the tag until it was re-run.
#
# The shared workflows now retry this (krateo-platformops/.github#34), but only in GitHub Actions steps.
# A Dockerfile RUN is outside that, so the image build -- the longest and most expensive job in the
# release -- was the one place still unprotected.
#
# A BLIND RETRY IS SAFE HERE IN A WAY IT IS NOT IN A CI GATE. The shared action deliberately retries only
# transient network errors, so a missing module or checksum mismatch still fails on the first attempt and
# pin-ci keeps its meaning. Here there is no gate to weaken: the build either produces a binary from the
# modules go.sum names, or it fails. A genuine failure simply fails three times in a few seconds, and the
# last attempt's output is what surfaces -- so the real error is still the one in the log.
#
# Sleeps are fixed rather than exponential: the observed failures were single-request HTTP/2 stream
# errors that succeeded on the next attempt, not rate limiting.
RUN for i in 1 2 3; do \
      go mod download && break; \
      if [ "$i" = 3 ]; then echo "go mod download failed after 3 attempts" >&2; exit 1; fi; \
      echo "go mod download attempt $i failed; retrying in $((i*5))s" >&2; \
      sleep $((i*5)); \
    done

COPY main.go main.go
COPY apis/ apis/
COPY cmd/ cmd/
COPY internal/ internal/

# Build
# BUILD_VERSION is stamped into the binary so a running pod can say exactly which build it is.
# Without it service.version is empty and the collector falls back to the chart label, which cannot
# attribute an incident to a commit (#127). rest-dynamic-controller already did this; this module did not.
ARG BUILD_VERSION
# Supplied by buildx per target platform. They MUST be declared inside this stage, after its FROM, or
# they expand to empty and the build silently produces a binary for the builder's own architecture --
# which would pass every check here and ship an amd64 binary inside the arm64 manifest entry.
ARG TARGETOS
ARG TARGETARCH
# TWO ASSERTIONS AROUND THE BUILD, because the failure they catch SHIPS instead of failing.
# If TARGETARCH is empty -- the ARG declared outside this stage, or above its FROM -- go build falls
# back to the BUILDER's architecture and SUCCEEDS, putting an amd64 binary inside the arm64 entry of
# the manifest list with every CI check green. `strip` failing was loud; this is silent.
#   1. ${TARGETARCH:?...} stops the build when the ARG never arrived.
#   2. `go version -m` reads GOARCH back out of the FINISHED binary. It only parses the file, so it
#      works on a foreign-architecture one, and -s -w does not remove the build-info section it reads
#      (unlike an external `strip`, which is one more reason that is gone).
#      NOT `grep -q`, deliberately: -q exits on the first match, and with pipefail set a writer still
#      mid-output then dies of SIGPIPE and FAILS THE BUILD ON SUCCESS -- the check inverted. Whether
#      it bites depends on the tail after GOARCH (GOOS, GOARM64, vcs.*) fitting in the pipe buffer,
#      which is not a property to rely on. Plain grep reads the stream to the end.
#      Caught by aruba-provider-kog.
# The expansions are the SHELL's, not Docker's: RUN is not on the Dockerfile reference's
# environment-replacement list, and the `$((i*5))` in the retry loop above already relies on this.
# Suggested by aruba-provider-kog.
RUN : "${TARGETARCH:?empty -- ARG TARGETARCH must be declared INSIDE this stage, after its FROM}" && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GO111MODULE=on go build -a \
      -ldflags="-s -w -X 'main.Build=${BUILD_VERSION}'" -o /bin/manager main.go && \
    go version -m /bin/manager | grep "GOARCH=${TARGETARCH}$" >/dev/null
# oasgen-render ships in the same image so it is always the exact generator the manager next to it runs; the
# chart starts it by overriding the command (render.enabled).
# TWO ASSERTIONS AROUND THE BUILD, because the failure they catch SHIPS instead of failing.
# If TARGETARCH is empty -- the ARG declared outside this stage, or above its FROM -- go build falls
# back to the BUILDER's architecture and SUCCEEDS, putting an amd64 binary inside the arm64 entry of
# the manifest list with every CI check green. `strip` failing was loud; this is silent.
#   1. ${TARGETARCH:?...} stops the build when the ARG never arrived.
#   2. `go version -m` reads GOARCH back out of the FINISHED binary. It only parses the file, so it
#      works on a foreign-architecture one, and -s -w does not remove the build-info section it reads
#      (unlike an external `strip`, which is one more reason that is gone).
#      NOT `grep -q`, deliberately: -q exits on the first match, and with pipefail set a writer still
#      mid-output then dies of SIGPIPE and FAILS THE BUILD ON SUCCESS -- the check inverted. Whether
#      it bites depends on the tail after GOARCH (GOOS, GOARM64, vcs.*) fitting in the pipe buffer,
#      which is not a property to rely on. Plain grep reads the stream to the end.
#      Caught by aruba-provider-kog.
# The expansions are the SHELL's, not Docker's: RUN is not on the Dockerfile reference's
# environment-replacement list, and the `$((i*5))` in the retry loop above already relies on this.
# Suggested by aruba-provider-kog.
RUN : "${TARGETARCH:?empty -- ARG TARGETARCH must be declared INSIDE this stage, after its FROM}" && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GO111MODULE=on go build \
      -ldflags="-s -w -X 'main.Build=${BUILD_VERSION}'" -o /bin/oasgen-render ./cmd/oasgen-render && \
    go version -m /bin/oasgen-render | grep "GOARCH=${TARGETARCH}$" >/dev/null

# Deployment environment
# ----------------------
# distroless/static, matching rest-dynamic-controller. The runtime stage used to be golang:1.26-trixie,
# which shipped a 331 MB image to run two static CGO_ENABLED=0 binaries -- a whole Go toolchain, apt and
# a shell, none of which anything invokes: our tree contains no os/exec and reads no GOCACHE, and both
# entrypoints are exec form (`command: ["/bin/oasgen-render"]`), so there is nothing for a shell to do.
#
# The size is not only a slow pull. The chart mounts /tmp as an emptyDir backed by the NODE filesystem,
# and the provider needs writable disk there to parse an OAS document at all (os.MkdirTemp,
# "ogen-oas-*"). So the image competes for the same disk the parser needs: a full node disk produced five
# RestDefinitions stuck READY=False with no controllers, surfacing as an unexplained readiness timeout
# several layers from the cause (#271, #277).
#
# The GOCACHE env and its mkdir/chmod are dropped. They arrived with the monorepo fold carrying no
# rationale, nothing reads GOCACHE, and distroless has no shell to run the RUN in regardless.
FROM gcr.io/distroless/static:nonroot

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /bin/manager /bin/manager
COPY --from=builder /bin/oasgen-render /bin/oasgen-render

# Run as a non-root user (DS-0002). nonroot:nonroot IS 65532:65532 in distroless; named rather than
# numeric to match rest-dynamic-controller.
USER nonroot:nonroot

ENTRYPOINT ["/bin/manager"]