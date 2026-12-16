// Package kindnode holds test-only build inputs shared by every package in this module whose TestMain
// creates a kind cluster.
package kindnode

import "os"

// kindNodeImageDefault is the node image every cluster-creating TestMain in this module builds from.
//
// It is the e2e-framework kind provider's own default image for the pinned framework version, reached
// through mirror.gcr.io and pinned by digest. The digest was checked equal to the one the provider
// requests from Docker Hub, so these are the same bytes by a route that does not depend on Hub's
// anonymous pull budget.
//
// WHY THIS EXISTS. On 2026-12-16 the shared CI runners exhausted that budget and every cluster-creating
// test failed with "authentication required - incorrect username or password". That pull is invisible to
// the workflows: kind performs it from inside the test process, so redirecting image references in
// workflow YAML -- which fixed six other pulls in the shared workflows that day -- does not reach it.
//
// WHY AN EXPLICIT REFERENCE AND NOT A DAEMON MIRROR. A registry-mirrors entry in the runner's Docker
// daemon falls back to the upstream registry silently, so a mirror that does not carry the image reads
// as working until the upstream refuses -- the same failure with a layer in front of it. An explicit
// reference fails loudly and names what it could not fetch.
//
// COUPLED TO THE FRAMEWORK VERSION, DELIBERATELY AND VISIBLY. This restates the provider's default
// rather than reading it, because the provider does not export it. Bumping sigs.k8s.io/e2e-framework
// can therefore move its default while this constant stays put, which would silently test against a
// different Kubernetes than intended. Re-check this value when that module is bumped.
const kindNodeImageDefault = "mirror.gcr.io/kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5"

// Image returns the node image test clusters are created from. KIND_NODE_IMAGE overrides it, so
// a run on a network that cannot reach the mirror can point at Docker Hub or at a local registry without
// a code change.
func Image() string {
	if v := os.Getenv("KIND_NODE_IMAGE"); v != "" {
		return v
	}
	return kindNodeImageDefault
}
