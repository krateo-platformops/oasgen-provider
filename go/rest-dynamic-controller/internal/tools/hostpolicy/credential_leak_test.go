package hostpolicy

import (
	"strings"
	"testing"
)

// The secret every assertion below looks for. It is a literal rather than a realistic-looking
// credential so that a match in a diagnostic string is unambiguous and greppable.
const leakProbeSecret = "s3cr3t-probe-value"

// userinfoCarriers are the shapes a credential can arrive in inside a server URL or an allowlist entry.
//
// WHY EACH ONE IS HERE rather than just the password case: net/http's own stripPassword masks only when
// a password is SET, so a token-as-username passes it through unchanged. Both halves of userinfo are
// therefore secret-bearing and both are probed.
var userinfoCarriers = []struct {
	name string
	url  string
}{
	{"password", "https://user:" + leakProbeSecret + "@api.example.com/v1"},
	{"token as username", "https://" + leakProbeSecret + "@api.example.com/v1"},
	{"password, no path", "https://user:" + leakProbeSecret + "@api.example.com"},
	{"password and port", "https://user:" + leakProbeSecret + "@api.example.com:8443/v1"},
	{"uppercase password", "https://user:" + strings.ToUpper(leakProbeSecret) + "@api.example.com/v1"},
}

// TestADocumentServerURLWithUserinfoDoesNotLeakItIntoADiscardedRecord covers the channel an operator
// reads in the controller log: Parse hands the caller a Discarded for a server URL it could not use, and
// the caller logs it. Issue #1323.
func TestADocumentServerURLWithUserinfoDoesNotLeakItIntoADiscardedRecord(t *testing.T) {
	for _, c := range userinfoCarriers {
		t.Run(c.name, func(t *testing.T) {
			p, discarded, err := Parse(nil, []string{c.url}, false)
			if err != nil {
				t.Fatalf("Parse returned a fatal error for a DOCUMENT host, which it must never do: %v", err)
			}
			for _, d := range discarded {
				assertNoSecret(t, "Discarded.URL", d.URL)
				if d.Reason != nil {
					assertNoSecret(t, "Discarded.Reason", d.Reason.Error())
				}
			}
			// describe() is reached through the refusal message of any non-permitted request, so it is
			// checked here too rather than only in its own test: this is the site where a credential
			// parsed as a "port" was reconstituted verbatim.
			assertNoSecret(t, "describe()", p.describe())
		})
	}
}

// TestAnOperatorAllowlistEntryWithUserinfoDoesNotLeakItIntoTheFatalError covers the channel an operator
// reads at startup: a bad allowlist entry is fatal to Parse, and the error wraps the entry. Issue #1323.
func TestAnOperatorAllowlistEntryWithUserinfoDoesNotLeakItIntoTheFatalError(t *testing.T) {
	for _, c := range userinfoCarriers {
		t.Run(c.name, func(t *testing.T) {
			p, _, err := Parse([]string{c.url}, nil, false)
			if err == nil {
				// Not a leak by itself, but it means the entry was ACCEPTED, so the credential is now
				// inside the policy and describe() is the next thing to check.
				assertNoSecret(t, "describe() after an accepted entry", p.describe())
				t.Fatalf("Parse accepted an allowlist entry carrying userinfo; it should be rejected")
			}
			assertNoSecret(t, "Parse error", err.Error())
		})
	}
}

// TestTheRedactionIsNotAchievedByDroppingTheWholeValue is the control for the two tests above.
//
// WITHOUT IT THEY PASS ON AN EMPTY STRING: a fix that returned "" from every diagnostic would satisfy
// every assertNoSecret and destroy the operator's ability to tell WHICH entry was refused, which is the
// stated purpose of echoing the value at all. So the host must survive.
func TestTheRedactionIsNotAchievedByDroppingTheWholeValue(t *testing.T) {
	const withSecret = "https://user:" + leakProbeSecret + "@api.example.com:8443/v1"

	_, err := parseEntry(withSecret, originOperator)
	if err == nil {
		t.Fatalf("parseEntry accepted an entry carrying userinfo")
	}
	_, _, perr := Parse([]string{withSecret}, nil, false)
	if perr == nil {
		t.Fatalf("Parse accepted an entry carrying userinfo")
	}
	if !strings.Contains(perr.Error(), "api.example.com") {
		t.Errorf("the fatal error no longer names the host, so an operator cannot tell which entry was refused: %q", perr.Error())
	}

	_, discarded, err := Parse(nil, []string{withSecret}, false)
	if err != nil {
		t.Fatalf("Parse returned a fatal error for a document host: %v", err)
	}
	if len(discarded) != 1 {
		t.Fatalf("got %d discarded records, want 1 -- the URL carries a credential and is not usable", len(discarded))
	}
	if !strings.Contains(discarded[0].URL, "api.example.com") {
		t.Errorf("Discarded.URL no longer names the host, so an operator cannot find the server it came from: %q", discarded[0].URL)
	}
}

// TestACleanServerURLIsUnchangedByTheRedaction is the negative control: redaction must be invisible to
// every URL that carries no userinfo, which is every URL in every install today.
func TestACleanServerURLIsUnchangedByTheRedaction(t *testing.T) {
	for _, clean := range []string{
		"https://api.example.com/v1",
		"https://api.example.com:8443/v1",
		"http://ghe.example.com/api/v3",
		"https://192.0.2.10:8443",
		"https://api.example.com/v1?a=b#c",
	} {
		if got := redactUserinfo(clean); got != clean {
			t.Errorf("redactUserinfo(%q) = %q, want it unchanged", clean, got)
		}
	}
}

func assertNoSecret(t *testing.T, where, s string) {
	t.Helper()
	if strings.Contains(strings.ToLower(s), strings.ToLower(leakProbeSecret)) {
		t.Errorf("%s leaks the credential: %q", where, s)
	}
}
