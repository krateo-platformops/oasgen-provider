package hostpolicy

import "testing"

func digestOf(t *testing.T, allow, doc []string, anyHost bool) string {
	t.Helper()
	p, _, err := Parse(allow, doc, anyHost)
	if err != nil {
		t.Fatal(err)
	}
	return p.Digest()
}

func TestDigestTracksWhatThePolicyPermits(t *testing.T) {
	base := digestOf(t, []string{"a.example.com", "b.example.com"}, []string{"https://doc.example.com"}, false)
	if len(base) != 12 {
		t.Fatalf("digest should be 12 hex chars, got %q", base)
	}
	if got := digestOf(t, []string{"b.example.com", "a.example.com"}, []string{"https://doc.example.com"}, false); got != base {
		t.Errorf("order of entries must not matter: %s vs %s", got, base)
	}
	for name, got := range map[string]string{
		"allowlist edit": digestOf(t, []string{"a.example.com"}, []string{"https://doc.example.com"}, false),
		"document host":  digestOf(t, []string{"a.example.com", "b.example.com"}, []string{"https://other.example.com"}, false),
		"allowAnyHost":   digestOf(t, []string{"a.example.com", "b.example.com"}, []string{"https://doc.example.com"}, true),
	} {
		if got == base {
			t.Errorf("%s must change the digest", name)
		}
	}
	var nilPolicy *Policy
	if nilPolicy.Digest() == "" {
		t.Error("a nil policy still digests (as the empty policy)")
	}
}
