//go:build unit

package kindnode

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The node image constant RESTATES the kind provider's default rather than reading it, because the
// provider does not export it. A comment at the constant asks whoever bumps the framework to re-check
// the digest -- and a comment asking a future person to remember is a remedy that reads as handled and
// is not one. A Dependabot bump would pass every other gate with the constant stale, and the only
// consequence would be silently testing against a different Kubernetes than intended.
//
// So the coupling is enforced here instead: this fails when the pinned framework version moves away
// from the version the constant was verified against. The failure is not "the bump is wrong" -- it is
// "re-verify the default node image, then update both values in the same commit".
const frameworkVerifiedAgainst = "v0.6.0"

func TestNodeImagePinnedToVerifiedFrameworkVersion(t *testing.T) {
	gomod := findGoMod(t)
	b, err := os.ReadFile(gomod)
	if err != nil {
		t.Fatalf("reading %s: %v", gomod, err)
	}
	m := regexp.MustCompile(`sigs\.k8s\.io/e2e-framework\s+(v[0-9][^\s]*)`).FindSubmatch(b)
	if m == nil {
		// Not an absence to report quietly: if the require line cannot be found, this guard is not
		// measuring anything and must say so rather than pass.
		t.Fatalf("no sigs.k8s.io/e2e-framework require line found in %s, so this guard cannot check anything", gomod)
	}
	got := string(m[1])
	if got != frameworkVerifiedAgainst {
		t.Fatalf("sigs.k8s.io/e2e-framework is pinned at %s but the node image constant was verified "+
			"against %s.\n\nThe provider's DEFAULT node image may have moved with it, while %q stayed put -- "+
			"which would silently run these tests against a different Kubernetes version than intended.\n"+
			"Re-check the provider's default for %s, confirm mirror.gcr.io serves it at the same digest as "+
			"Docker Hub, then update kindNodeImageDefault and frameworkVerifiedAgainst together.",
			got, frameworkVerifiedAgainst, kindNodeImageDefault, got)
	}
}

// TestNodeImageIsDigestPinned keeps the constant's two load-bearing properties from drifting: it must
// name the mirror (not Docker Hub, which is what the outage made unreachable) and it must carry a
// digest, because the digest is the reason a mirrored reference cannot serve different bytes.
func TestNodeImageIsDigestPinned(t *testing.T) {
	if !strings.Contains(kindNodeImageDefault, "@sha256:") {
		t.Errorf("kindNodeImageDefault %q carries no digest, so a mirror could serve different bytes than Docker Hub", kindNodeImageDefault)
	}
	if strings.HasPrefix(kindNodeImageDefault, "docker.io/") || !strings.Contains(kindNodeImageDefault, "/") {
		t.Errorf("kindNodeImageDefault %q resolves to Docker Hub, which is the dependency this constant exists to remove", kindNodeImageDefault)
	}
}

func findGoMod(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 8; i++ {
		p := filepath.Join(dir, "go.mod")
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("no go.mod found walking up from the package directory")
	return ""
}
