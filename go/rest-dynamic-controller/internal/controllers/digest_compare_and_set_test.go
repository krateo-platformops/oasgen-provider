//go:build unit || integration

package restResources

import (
	"strings"
	"testing"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func freshWithDigest(recorded string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{}}
	if recorded != "" {
		require := unstructured.SetNestedField(u.Object, recorded, "status", statusResolvedResolversDigest)
		_ = require
	}
	return u
}

// THE LOST-WRITE GUARD (issue 1365).
//
// The retry used to carry the digest onto the refetched object with no comparison, so an operator who
// wrote the field by hand in the window between a failed status write and its refetch had that write
// silently reverted. A consumer measured the window at 0-46ms and lost 11 of 240 pushes when a fake API
// wrote the push inside it; without that trick, 0 of 240. So it is a correctness hole a fast or
// automated pusher finds and a person essentially never does.
func TestTheDigestIsNotReappliedOverSomeoneElsesWrite(t *testing.T) {
	// Built rather than spelled, for the reason given in digest_shape_rule_test.go.
	basis := resolverDigestVersionPrefix + testDigestKeyID + ":" + strings.Repeat("11", 32)
	want := resolverDigestVersionPrefix + testDigestKeyID + ":" + strings.Repeat("22", 32)

	t.Run("the basis still stands, so the write lands", func(t *testing.T) {
		fresh := freshWithDigest(basis)
		require.NoError(t, reapplyDigestCompareAndSet(basis, want)(fresh))
		require.Equal(t, want, recordedResolverDigest(fresh))
	})

	t.Run("someone pushed in the window, so the push survives", func(t *testing.T) {
		fresh := freshWithDigest("v2:force")
		require.NoError(t, reapplyDigestCompareAndSet(basis, want)(fresh))
		require.Equal(t, "v2:force", recordedResolverDigest(fresh),
			"the retry reverted a push written between the failed write and the refetch")
	})

	// CRITERION 8: a push that arrives during the BOOTSTRAP pass, where the basis is an absent field.
	// An empty basis is a real value and must be compared, not treated as "no opinion" -- otherwise the
	// bootstrap is the one pass that can still clobber.
	t.Run("a push during bootstrap survives", func(t *testing.T) {
		fresh := freshWithDigest("v2:force")
		require.NoError(t, reapplyDigestCompareAndSet("", want)(fresh))
		require.Equal(t, "v2:force", recordedResolverDigest(fresh),
			"the bootstrap reverted a push; an empty basis must be compared like any other")
	})

	t.Run("bootstrap with nothing in the way still lands", func(t *testing.T) {
		fresh := freshWithDigest("")
		require.NoError(t, reapplyDigestCompareAndSet("", want)(fresh))
		require.Equal(t, want, recordedResolverDigest(fresh))
	})

	// An empty `want` writes nothing rather than clearing the field: clearing would read as a bootstrap
	// on the next pass, which is a quieter wrong answer than a stale value.
	t.Run("an empty want never clears the field", func(t *testing.T) {
		fresh := freshWithDigest(basis)
		require.NoError(t, reapplyDigestCompareAndSet(basis, "")(fresh))
		require.Equal(t, basis, recordedResolverDigest(fresh))
	})
}

// CRITERION 10 AND 11. Ready must be at index 0 after a bootstrap pass that starts from an EMPTY
// condition list, because a consumer's page builder offers `.status.conditions[0].type` as a default
// Status column -- so a condition's ARRAY POSITION is a consumer channel, not just its type and status.
//
// SetConditions upserts by Type and otherwise APPENDS, so this holds by the runtime's own behaviour
// rather than by any arrangement here. That is exactly why it is asserted: nothing in the build or the
// unit suite would notice if a later change inserted instead, and the integration suite that exercises
// Observe does not run locally.
func TestReadyStaysAtIndexZeroThroughAnAdoptionBootstrap(t *testing.T) {
	mg := &unstructured.Unstructured{Object: map[string]interface{}{}}
	// CONTROL: the starting point really is an empty list, so the append order below is the one a
	// freshly created resource takes and not a continuation of some fixture's order.
	require.Empty(t, unstructuredtools.GetConditions(mg), "the fixture must start with no conditions at all")

	require.NoError(t, unstructuredtools.SetConditions(mg, condition.Available()))
	require.NoError(t, unstructuredtools.SetConditions(mg, customcondition.ResolverDigestAdoptedWithoutComparison()))

	got := unstructuredtools.GetConditions(mg)
	require.NotEmpty(t, got)
	require.Equal(t, condition.TypeReady, got[0].Type,
		"Ready must stay at index 0: a consumer's default Status column reads conditions[0].type")

	// And the adoption notice is present, on the EXISTING digest type rather than a new one -- so the
	// array does not grow a second condition about the same detector.
	var adoption int
	for _, c := range got {
		if c.Reason == customcondition.ReasonAdoptedWithoutComparison {
			adoption++
			require.Equal(t, customcondition.TypeResolverDigestRecorded, c.Type,
				"the adoption rides the existing digest type; a second type about one detector is a reader's problem")
			require.Equal(t, "True", string(c.Status),
				"two consumer displays treat every non-True condition as not-good")
			require.NotContains(t, strings.ToLower(c.Message), "secret",
				"the message must not describe the referenced secret's content or name")
		}
	}
	require.Equal(t, 1, adoption, "exactly one adoption condition is expected")
}
