//go:build unit

package restResources

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The remedy names its precondition: the mapping must be sourced from the parameter's OWN field, because a
// mapping sourced from a different field removes the parameter's property from the generated CRD.
func TestFindByQueryMessageNamesSelfSourcing(t *testing.T) {
	m := findByQueryMessage([]string{"sort"})
	assert.Contains(t, m, "sourced from the parameter's own field (inCustomResource: spec.<name>)")
	assert.Contains(t, m, "sourced from a different field removes that field from the generated CRD")
	assert.Contains(t, m, "a strict client is refused")
	assert.Contains(t, m, "Leave it out if the vendor can change that property", "the second clause must survive")
	assert.Contains(t, m, "sort", "the parameter is still named")
}

// The remedy stays LAST, so a clamp cannot cut it, and the whole message stays inside the budget however
// many parameters there are.
func TestFindByQueryMessageKeepsTheRemedyLastAndWithinBudget(t *testing.T) {
	var names []string
	for i := 0; i < 60; i++ {
		names = append(names, fmt.Sprintf("a_rather_long_query_parameter_name_%02d", i))
	}
	for _, list := range [][]string{{"sort"}, names} {
		m := findByQueryMessage(list)
		assert.LessOrEqual(t, len(m), eventMessageBudget, "the message exceeds the budget it derives")
		assert.True(t, strings.HasSuffix(m, "a duplicate would be created."), "the remedy must be last")
		assert.Contains(t, m, "sourced from the parameter's own field")
	}
	assert.Contains(t, findByQueryMessage(names), "more, see the controller log", "a capped list must say it was capped")
}

// The fixed prose leaves the same floor of room for the list that its siblings are held to. Logged so a
// reader sees the figure.
func TestFindByQueryFixedTextLeavesRoomForTheList(t *testing.T) {
	fixed := renderFindByQuery(9999, "")
	headroom := eventMessageBudget - len(fixed)
	t.Logf("fixed text %d bytes, headroom %d of %d (floor %d)", len(fixed), headroom, eventMessageBudget, minListHeadroom)
	assert.GreaterOrEqual(t, headroom, minListHeadroom)
}

// The fingerprint hashes the parameter NAMES, not the message: adding text to the message moves nothing.
// The literals were computed independently (sha256 of "findbyQuery=" + names, first 8 bytes, hex).
func TestFindByQueryFingerprintIgnoresTheMessage(t *testing.T) {
	require.Equal(t, "", findByQueryFingerprint(nil))
	assert.Equal(t, "fda6eb14dcad9772", findByQueryFingerprint([]string{"sort"}))
	assert.Equal(t, "fc658fdd10a63bd6", findByQueryFingerprint([]string{"direction", "sort"}))
}
