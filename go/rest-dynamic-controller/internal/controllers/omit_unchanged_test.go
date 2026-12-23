//go:build unit

package restResources

import (
	"encoding/json"
	"testing"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// agreementCR builds a CR whose spec is `spec`, whose recorded applied-spec digests are those of that same
// spec (so nothing reads as edited since it was applied), and whose agreed-fields annotation is `agreed`.
//
// THE BASELINE IS DERIVED FROM THE SPEC, not typed: a hand-written digest would pin the test to the current
// hash function, and a WRONG one would make every arm fail for the same uninformative reason.
func agreementCR(t *testing.T, spec map[string]interface{}, agreed []string) *unstructured.Unstructured {
	t.Helper()
	mg := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "test.krateo.io/v1alpha1",
		"kind":       "Thing",
		"metadata":   map[string]interface{}{"name": "thing", "namespace": "ns"},
		"spec":       spec,
	}}
	ann := map[string]string{annotationAppliedSpecDigest: encodeSpecDigests(specFieldDigests(mg))}
	if agreed != nil {
		raw, err := json.Marshal(agreed)
		require.NoError(t, err)
		ann[annotationUpdateAgreedFields] = string(raw)
	}
	mg.SetAnnotations(ann)
	return mg
}

// THE TRAP THIS FEATURE IS BUILT AROUND. A field the vendor never echoes compares EQUAL, because the
// comparison ignores a key the remote does not carry. If agreement were read off IsEqual alone, the
// omission would fire on exactly the fields there is the least evidence about.
func TestAFieldAbsentFromTheVendorBodyDoesNotAgree(t *testing.T) {
	cmp := comparison.NewComparer(nil)
	spec := map[string]interface{}{"name": "alpha", "size": "small"}
	remote := map[string]interface{}{"size": "small"} // name never mentioned

	// The control: the comparison itself calls this equal, which is why presence is tested separately.
	res, err := cmp.CompareExisting(map[string]interface{}{"name": "alpha"}, remote)
	require.NoError(t, err)
	require.True(t, res.IsEqual,
		"premise of this test: an absent remote key compares equal -- if this fails the comparison changed "+
			"and agreeingFields may no longer need its own presence check")

	got := agreeingFields(cmp, spec, remote, []string{"name", "size"})
	require.Equal(t, []string{"size"}, got,
		"a field the vendor does not report must NOT be treated as agreeing, however the comparison reads it")
}

func TestAnExplicitNullIsADifferenceNotAnAbsence(t *testing.T) {
	cmp := comparison.NewComparer(nil)
	got := agreeingFields(cmp,
		map[string]interface{}{"name": "alpha"},
		map[string]interface{}{"name": nil},
		[]string{"name"})
	require.Empty(t, got, "a vendor that reports the field as null disagrees with a spec that sets it")
}

func TestAPresentAndEqualFieldAgrees(t *testing.T) {
	cmp := comparison.NewComparer(nil)
	got := agreeingFields(cmp,
		map[string]interface{}{"name": "alpha", "size": "small"},
		map[string]interface{}{"name": "alpha", "size": "large"},
		[]string{"name", "size"})
	require.Equal(t, []string{"name"}, got)
}

func TestAFieldTheSpecDoesNotSetDoesNotAgree(t *testing.T) {
	cmp := comparison.NewComparer(nil)
	got := agreeingFields(cmp,
		map[string]interface{}{"size": "small"},
		map[string]interface{}{"name": "alpha", "size": "small"},
		[]string{"name"})
	require.Empty(t, got,
		"a field the CR does not set has nothing to omit; projecting it yields an empty spec that would "+
			"compare equal to anything")
}

// THE COMPARER MUST BE HONOURED, not re-implemented. An array the document declares a set is not drift when
// its members come back in another order (#617), and agreement has to reach the same verdict or the feature
// would report a difference Observe correctly ignored.
func TestAgreementUsesTheComparersSetSemantics(t *testing.T) {
	spec := map[string]interface{}{"events": []interface{}{"a", "b", "c"}}
	remote := map[string]interface{}{"events": []interface{}{"c", "a", "b"}}

	positional := agreeingFields(comparison.NewComparer(nil), spec, remote, []string{"events"})
	require.Empty(t, positional, "control: compared positionally the reordered array is a difference")

	asSet := agreeingFields(comparison.NewComparer([]string{"events"}), spec, remote, []string{"events"})
	require.Equal(t, []string{"events"}, asSet,
		"declared a set, the same reordering must agree -- otherwise this feature disagrees with drift")
}

func TestOmissionRequiresBothAgreementAndAnUnchangedSpec(t *testing.T) {
	spec := map[string]interface{}{"name": "alpha", "size": "small"}

	t.Run("agreed and unchanged is omitted", func(t *testing.T) {
		mg := agreementCR(t, spec, []string{"name"})
		require.Equal(t, []string{"name"}, fieldsToOmit(mg, []string{"name", "size"}))
	})

	t.Run("agreed but edited since applied is sent", func(t *testing.T) {
		mg := agreementCR(t, spec, []string{"name"})
		// The edit lands AFTER the baseline was recorded, which is what an operator's change looks like.
		require.NoError(t, unstructured.SetNestedField(mg.Object, "renamed", "spec", "name"))
		require.Empty(t, fieldsToOmit(mg, []string{"name"}),
			"an edited field is the reason the update is being sent and must always be carried")
	})

	t.Run("unchanged but not agreed is sent", func(t *testing.T) {
		mg := agreementCR(t, spec, []string{"size"})
		require.Empty(t, fieldsToOmit(mg, []string{"name"}),
			"the vendor disagreeing on a field is exactly when sending it is the repair")
	})

	t.Run("no agreement recorded at all omits nothing", func(t *testing.T) {
		mg := agreementCR(t, spec, nil)
		require.Empty(t, fieldsToOmit(mg, []string{"name", "size"}))
	})

	// A BOUNDARY STATEMENT, NOT PROTECTION -- measured, not assumed. Removing the `!ok` guard from
	// fieldsToOmit leaves this arm PASSING, because an absent baseline makes changedSpecFields report every
	// field as changed, so the unchanged-since check refuses the omission on its own. Both facts are
	// asserted here so the overlap is visible: the guard is kept because it states the intent at the point
	// of decision and would still hold if recordedSpecDigests ever returned a partial map with ok == false,
	// but nobody should read this arm as the thing that stops an unbaselined resource omitting a field.
	t.Run("no applied baseline omits nothing", func(t *testing.T) {
		mg := agreementCR(t, spec, []string{"name"})
		ann := mg.GetAnnotations()
		delete(ann, annotationAppliedSpecDigest)
		mg.SetAnnotations(ann)

		recorded, ok := recordedSpecDigests(mg)
		require.False(t, ok, "premise: a deleted annotation is no baseline")
		require.Contains(t, changedSpecFields(recorded, specFieldDigests(mg)), "name",
			"the reason this arm cannot discriminate: with no baseline every field reads as changed")

		require.Empty(t, fieldsToOmit(mg, []string{"name"}),
			"a spec never recorded as applied has no unchanged-since to establish")
	})

	t.Run("an unparseable agreement reads as none", func(t *testing.T) {
		mg := agreementCR(t, spec, []string{"name"})
		ann := mg.GetAnnotations()
		ann[annotationUpdateAgreedFields] = "{not json"
		mg.SetAnnotations(ann)
		require.Empty(t, fieldsToOmit(mg, []string{"name"}))
	})

	t.Run("a field not listed is never omitted however much it agrees", func(t *testing.T) {
		mg := agreementCR(t, spec, []string{"name", "size"})
		require.Equal(t, []string{"size"}, fieldsToOmit(mg, []string{"size"}),
			"the declared list is the opt-in; agreement alone must not omit anything")
	})
}
