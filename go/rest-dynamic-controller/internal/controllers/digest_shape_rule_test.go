//go:build unit || integration

package restResources

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// THE SHAPE RULE (issue 1365), which decides what happens to a digest this controller did not write.
//
// Two schemes now exist for the recorded value: the unkeyed resourceVersion fingerprint, which is a bare
// 64 hex characters, and the keyed value fingerprint, which carries a `v2:` prefix. A bare 64-hex value
// is ADOPTED without comparison, because at an upgrade every resource is in that state at once and
// treating it as a rotation would mean one vendor write per CR across the whole install.
//
// EVERYTHING ELSE IS A ROTATION, and that is what keeps the operator's force-a-push practice working.
// The rows below are the ones a consumer's acceptance table turns on, so each names what it protects.
func TestTheShapeRuleDecidesWhatThisControllerDidNotWrite(t *testing.T) {
	// BUILT, NOT SPELLED. These are digest-shaped by construction rather than written out as hex blobs,
	// so the repository's gitleaks gate has nothing credential-shaped to find. The tests below depend on
	// the SHAPE -- tag, key id, 64 lowercase hex -- and never on the particular bytes.
	computed := resolverDigestVersionPrefix + testDigestKeyID + ":" + strings.Repeat("abcd1234", 8)
	otherKey := resolverDigestVersionPrefix + strings.Repeat("ff", 8) + ":" + strings.Repeat("abcd1234", 8)
	sameKeyDifferent := resolverDigestVersionPrefix + testDigestKeyID + ":" + strings.Repeat("9876543a", 8)
	legacy := strings.Repeat("0123456789abcdef", 4)
	require.Regexp(t, `^v2:[0-9a-f]{16}:[0-9a-f]{64}$`, computed, "fixture guard: computed must be the shape this controller writes")
	require.Regexp(t, `^v2:[0-9a-f]{16}:[0-9a-f]{64}$`, otherKey, "fixture guard: the other-key fixture must be well formed, or it would test the malformed path")
	require.Len(t, legacy, 64, "fixture guard: the legacy fixture is exactly 64 characters")

	for _, tc := range []struct {
		name     string
		recorded string
		want     resolverDigestVerdict
		why      string
	}{
		{"equal", computed, digestUnchanged,
			"the steady state: nothing changed, nothing is sent"},
		{"absent", "", digestNeedsBootstrap,
			"CRITERION 14. An operator who CLEARS the field gets no vendor write: an absent value is a bootstrap, " +
				"not a difference. It is also what keeps a CRD that prunes the field from becoming an update loop"},
		{"a bare 64-hex digest", legacy, digestAdoptedWithoutComparison,
			"CRITERION 12. The upgrade case: adopted, no write, and a condition says it was not compared"},
		{"the force sentinel", "v2:force", digestRotated,
			"CRITERION 13. A consumer's acceptance table pushes with this exact value; it must still push"},
		{"a bare word", "force", digestRotated,
			"CRITERION 13. The same practice without a tag"},
		{"63 hex characters", legacy[:63], digestRotated,
			"one short of the legacy shape is not the legacy shape; anchoring both ends is what makes this so"},
		{"65 hex characters", legacy + "0", digestRotated,
			"one over, likewise"},
		{"uppercase hex", strings.ToUpper(legacy), digestRotated,
			"hex.EncodeToString emits lowercase, so uppercase was never written by the old scheme -- it was typed"},
		{"the same key, a different digest", sameKeyDifferent, digestRotated,
			"THE FEATURE'S WHOLE POINT: same key, different value, so this is a real rotation and must push"},
		{"a well-formed digest under ANOTHER key", otherKey, digestAdoptedWithoutComparison,
			"the key was lost and recreated, or restored away. The values cannot be compared under a key that " +
				"no longer exists, so they are adopted -- calling it a rotation would push every credential in " +
				"the install at the next pod restart (found by keycloak-provider-kog reading the first build)"},
		{"a tag with no key id", "v2:" + legacy, digestRotated,
			"not a shape this controller ever wrote, so it is something a person wrote and must push"},
		{"a key id of the wrong length", resolverDigestVersionPrefix + "abc:" + legacy, digestRotated,
			"likewise: the id is anchored at 16 hex characters, so a short one is not this scheme"},
		{"junk", "not-a-digest", digestRotated,
			"anything unrecognised pushes rather than being quietly adopted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolverDigestDecision(true, tc.recorded, computed)
			require.Equal(t, tc.want, got, "%s\nrecorded=%q", tc.why, tc.recorded)
		})
	}
}

// THE RESIDUAL CASE, STATED RATHER THAN HIDDEN. An operator who forces a push by typing a value that
// happens to be exactly 64 lowercase hex characters has it ADOPTED, not pushed. The shape cannot
// distinguish that from a digest the old scheme wrote, because it is the same string. It is visible --
// the condition says the digest was adopted without comparison -- and it is the one case the rule gets
// wrong, so it is asserted here rather than left for someone to discover.
func TestAHandTypedValueOfTheLegacyShapeIsAdoptedAndThatIsKnown(t *testing.T) {
	computed := resolverDigestVersionPrefix + testDigestKeyID + ":" + strings.Repeat("abcd1234", 8)
	plausible := strings.Repeat("dead", 16) // 64 lowercase hex, typed by a person
	require.Len(t, plausible, 64)

	require.Equal(t, digestAdoptedWithoutComparison, resolverDigestDecision(true, plausible, computed),
		"documented limitation: a hand-written value of the legacy shape is indistinguishable from a legacy digest")
}

// THE TAG READ BACK OFF A RECORDED VALUE, which is one of the two log fields the adoption reports. It
// can carry no value and no digest by construction, which is why it is a tag and not the digest itself.
func TestTheVersionTagNamesTheSchemeOrSaysUntagged(t *testing.T) {
	require.Equal(t, "untagged", digestVersionTag(strings.Repeat("ab", 32)))
	require.Equal(t, "untagged", digestVersionTag(""))
	require.Equal(t, "v2:", digestVersionTag("v2:"+strings.Repeat("ab", 32)))
	require.Equal(t, "v3:", digestVersionTag("v3:whatever"), "a later scheme must report its own tag, not this one's")
	// A leading colon has no tag before it, so it is not a tag.
	require.Equal(t, "untagged", digestVersionTag(":leading"))
}

// NOT APPLICABLE STILL SHORT-CIRCUITS EVERYTHING, including the new branch. A resource with no
// update-scoped secretRef resolver must never reach the shape rule at all -- by one consumer's census
// that is 38 of 38 definitions today, and every one of them would otherwise grow a condition about a
// detector that does not apply to it.
func TestTheShapeRuleNeverRunsOutOfScope(t *testing.T) {
	legacy := strings.Repeat("0123456789abcdef", 4)
	require.Equal(t, digestNotApplicable, resolverDigestDecision(false, legacy, "v2:x"),
		"out of scope must win over the shape rule")
	require.Equal(t, digestNotApplicable, resolverDigestDecision(true, legacy, ""),
		"an empty computed digest must win over the shape rule, or a resource would read as adopted every pass")
}

// THE KEY ID, which is what makes "same key" answerable without putting the key where a reader of the CR
// can reach it. Two different keys must produce different ids, or a lost key reads as the same key and
// every credential in the install is pushed at the next pod restart.
func TestTheKeyIDSeparatesKeysAndRevealsNothing(t *testing.T) {
	a := digestKeyID([]byte("one test key"))
	b := digestKeyID([]byte("another test key"))

	require.Len(t, a, resolverDigestKeyIDLen)
	require.Regexp(t, `^[0-9a-f]+$`, a, "the id goes into a digest that is matched by an anchored hex shape")
	require.NotEqual(t, a, b, "two keys with the same id would make a lost key read as the same key")
	require.Equal(t, a, digestKeyID([]byte("one test key")), "the id must be stable for the life of a key")

	// It is a MAC output, not key material: the key's own bytes must not appear in it.
	require.NotContains(t, a, "6f6e652074657374", "the id must not be a prefix or encoding of the key")

	// CONTROL: non-empty, or every comparison above would be two empty strings agreeing.
	require.NotEmpty(t, a)
}

// THE LOST-KEY PATH END TO END THROUGH THE DECISION, which is the control keycloak-provider-kog asked
// for, at unit level: a digest written under a key that no longer exists is ADOPTED, not pushed.
func TestADigestFromALostKeyIsAdoptedAndNotPushed(t *testing.T) {
	oldKey := []byte("the key that was deleted")
	newKey := []byte("the key the provider created after it was deleted")
	require.NotEqual(t, digestKeyID(oldKey), digestKeyID(newKey), "control: the two keys must have different ids")

	parts := []string{"token\x00team-a/cred\x00password" + "\x00" + "whatever-fingerprint"}
	recorded := resolverDigest(digestKeyID(oldKey), parts)
	computed := resolverDigest(digestKeyID(newKey), parts)

	// CONTROL: the two really differ, so the verdict below is not a disguised "unchanged".
	require.NotEqual(t, recorded, computed, "the fixtures must differ, or this proves nothing")

	require.Equal(t, digestAdoptedWithoutComparison, resolverDigestDecision(true, recorded, computed),
		"a digest under a key that no longer exists must be adopted; treating it as a rotation would push "+
			"every credential in the install at the next pod restart")
}

// WHAT THIS CONTROLLER WRITES MUST BE WHAT IT RECOGNISES, and nothing else held that.
//
// The shape regex and the key-id length were two independent facts: a literal `{16}` in the regex
// beside a `resolverDigestKeyIDLen` constant. Change the constant and every digest the controller
// writes stops matching its own shape, so every comparison falls through to `rotated` and the install
// pushes every credential it has -- the exact event this change exists to prevent, reachable by
// editing one number. The regex is built from the constants now, and this test is what keeps them
// agreeing: it asserts the round trip rather than either end.
func TestWhatIsWrittenIsRecognised(t *testing.T) {
	key := []byte("a test key for the round trip")
	written := resolverDigest(digestKeyID(key), []string{"src\x00fingerprint"})

	require.Regexp(t, keyedDigestShape, written,
		"the controller must recognise the shape it writes; if this fails, every comparison falls "+
			"through to rotated and the install pushes every credential")

	// IDENTICAL INPUT, IDENTICAL KEY -> unchanged. The decision must not see its own output as drift.
	require.Equal(t, digestUnchanged, resolverDigestDecision(true, written, written))

	// SAME KEY, DIFFERENT VALUE -> rotated. Reached through the shape rule, so it also proves the
	// regex matched: a value that failed the shape would land on rotated for the wrong reason.
	other := resolverDigest(digestKeyID(key), []string{"src\x00a different fingerprint"})
	require.NotEqual(t, written, other, "control: the two fixtures must differ")
	require.Equal(t, digestRotated, resolverDigestDecision(true, written, other))
	require.False(t, keyedDigestUnderAnotherKey(written, other),
		"same key: the rotation above must NOT be attributed to a key change")

	// And the id inside the digest is the id the helper reports, not merely something 16 chars long.
	require.Equal(t, digestKeyID(key), keyedDigestShape.FindStringSubmatch(written)[1])
}
