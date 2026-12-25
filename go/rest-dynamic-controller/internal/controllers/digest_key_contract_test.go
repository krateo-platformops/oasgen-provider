//go:build unit || integration

package restResources

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// THE KEYED HALF OF THE CROSS-MODULE CONTRACT (issue 1365).
//
// Three strings have to agree between this module and oasgen-provider, and the two cannot share a
// constant. See the contract file's own `_keyComment` for what each disagreement costs; the short
// version is that two of them disable the detector silently and the third turns an upgrade into one
// vendor write per CR.
//
// This asserts THIS module's side. oasgen-provider asserts its own in
// internal/tools/deploy/digest_key_contract_test.go.
func TestTheKeyedDigestConstantsMatchTheSharedContract(t *testing.T) {
	raw, err := os.ReadFile(sharedResolverDigestContract)
	require.NoError(t, err, "the shared contract must be readable at %s", sharedResolverDigestContract)

	var c struct {
		DigestVersionPrefix   string `json:"digestVersionPrefix"`
		DigestKeySecretSuffix string `json:"digestKeySecretSuffix"`
		DigestKeySecretEntry  string `json:"digestKeySecretEntry"`
	}
	require.NoError(t, json.Unmarshal(raw, &c))

	// FLOOR ASSERTIONS. An absent key unmarshals to "" and would compare equal to nothing at all,
	// so a contract that stopped declaring these would make the rest of this test vacuous.
	require.NotEmpty(t, c.DigestVersionPrefix, "the contract declares no digestVersionPrefix")
	require.NotEmpty(t, c.DigestKeySecretEntry, "the contract declares no digestKeySecretEntry")
	require.NotEmpty(t, c.DigestKeySecretSuffix, "the contract declares no digestKeySecretSuffix")

	require.Equal(t, c.DigestVersionPrefix, resolverDigestVersionPrefix,
		"a tag this controller does not write is a tag it reads as a foreign digest, which is a rotation")
	require.Equal(t, c.DigestKeySecretEntry, DefaultDigestKeySecretEntry,
		"an entry name the provider does not write makes the key unreadable and the detector silent")

	// THE SUFFIX IS NOT USED BY THIS MODULE AT ALL, deliberately: the name is handed to the controller
	// by the generated Deployment. Asserting it here would pin a derivation that must not exist, so
	// what is asserted instead is that no such derivation has crept in.
	//
	// THE FILE IS READ WITH require.NoError, not with a helper that returns "" on failure. A guard that
	// degrades to an empty haystack reports CLEAN when it cannot see anything at all, which is the
	// instrument failure this whole suite exists to avoid.
	owner, oerr := os.ReadFile("resolver_digest.go")
	require.NoError(t, oerr, "resolver_digest.go must be readable, or this guard proves nothing")
	require.Contains(t, string(owner), "digestKeySource",
		"positive control: the file read must be the one that owns the key source")
	require.NotContains(t, string(owner), c.DigestKeySecretSuffix,
		"this controller must never build the key Secret's name; the Deployment supplies it")
}
