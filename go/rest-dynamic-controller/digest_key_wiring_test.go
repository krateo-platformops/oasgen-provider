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

// THE GRACE SETTER IS THE FEATURE TOO. Without the call the grace is the zero value, which reports on
// the FIRST failed read -- the false alarm on every fresh installation that the flag exists to avoid.
// A defaulted field and a configured one are indistinguishable from everything except the call.
func TestMainWiresTheResolverDigestKeyGrace(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		// A read failure must FAIL, not pass vacuously on an empty body.
		t.Fatalf("reading main.go: %v", err)
	}
	body := string(src)

	// CONTROL FIRST: this really is the file that wires the key, so a wrong path cannot pass by
	// finding nothing.
	if !strings.Contains(body, "SetResolverDigestKeySource") {
		t.Fatalf("control failed: main.go does not wire the key source at all; wrong file?")
	}

	if n := strings.Count(body, "h.SetResolverDigestKeyGrace(*digestKeyGrace)"); n != 1 {
		t.Errorf("main.go calls SetResolverDigestKeyGrace(*digestKeyGrace) %d times, want exactly 1: "+
			"without it the grace is zero and every fresh install reports the key as unavailable on "+
			"its first pass", n)
	}

	// The DEFAULT must not be zero. The particular value is a judgement; that it is non-zero is not.
	if !strings.Contains(body, `env.Duration("REST_CONTROLLER_DIGEST_KEY_GRACE", 2*time.Minute)`) {
		t.Errorf("the digest-key grace default is not the expected non-zero duration; a zero default " +
			"reports on the first failed read of every fresh installation")
	}
}
