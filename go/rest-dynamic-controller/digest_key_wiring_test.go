package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The call site is the feature. SetResolverDigestKeySource is a setter, so a main.go that never calls it
// leaves the secretRef resolver digest disabled with nothing reporting the fact -- the build passes, the
// unit tests pass, and on a cluster a disabled detector and a working one both write no condition and no
// drift. Only the flag's effect distinguishes them, which is what this asserts instead.
func TestMainWiresTheResolverDigestKeySource(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)

	const call = "h.SetResolverDigestKeySource(env.String(\"POD_NAMESPACE\", \"\"), *digestKeySecret, \"\")"
	if strings.Count(text, call) != 1 {
		t.Fatalf("main.go must wire the digest key source exactly once via %s", call)
	}

	decl := regexp.MustCompile(`digestKeySecret := flag\.String\("digest-key-secret",\s*env\.String\("REST_CONTROLLER_DIGEST_KEY_SECRET", ([^)]*)\)`).FindStringSubmatch(text)
	if decl == nil {
		t.Fatal("the flag must be digest-key-secret, read by env.String from REST_CONTROLLER_DIGEST_KEY_SECRET")
	}
	// Unset must be EMPTY, never a guessed name. A defaulted name is a name the generated Role may not
	// grant, which is the lease-name defect this flag's comment cites.
	if strings.TrimSpace(decl[1]) != `""` {
		t.Fatalf("unset must be the empty string so the digest stays disabled rather than guessing a name, got %q", decl[1])
	}

	// The namespace must come from POD_NAMESPACE and NOT from the -namespace flag, which is the watched
	// namespace and empty for a cluster-wide watch -- a Secret read in "" would fail on every resource.
	if regexp.MustCompile(`SetResolverDigestKeySource\([^)]*\*namespace`).MatchString(text) {
		t.Fatal("the key's namespace must be POD_NAMESPACE, not the watched -namespace flag")
	}
}
