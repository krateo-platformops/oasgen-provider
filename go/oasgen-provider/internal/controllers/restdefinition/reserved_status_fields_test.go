//go:build unit

package restdefinition

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
)

// issue 1146: additionalStatusFields entries named like a property crdgen injects are dropped, the
// kind is still generated, and the drop is reported on StatusFieldsResolved.

type reservedRender struct {
	props          []string
	conditionsType string
	// observedGenerationType is the observable difference the generator-side drop makes: crdgen
	// overwrites `conditions` whatever oasgen wrote, but KEEPS a non-integer observedGeneration.
	observedGenerationType                           string
	observedGenerationFormat, observedGenerationDesc string
	reason                                           string
	msg                                              string
	status                                           metav1.ConditionStatus
	condType                                         string
}

func renderWithAdditional(t *testing.T, additional []string) reservedRender {
	t.Helper()
	e := externalForWarningTest(t)
	docs, cr := docSetFor(t)
	cr.Spec.Resource.Identifiers = nil
	cr.Spec.Resource.AdditionalStatusFields = additional
	gvk := render.TargetGVK(cr, docs.Default())

	res, err := render.CRDs(context.Background(), cr, gvk, docs, false)
	require.NoError(t, err)
	st := res.CRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
	var out reservedRender
	for k := range st.Properties {
		out.props = append(out.props, k)
	}
	sort.Strings(out.props)
	out.conditionsType = st.Properties["conditions"].Type
	og := st.Properties["observedGeneration"]
	out.observedGenerationType, out.observedGenerationFormat, out.observedGenerationDesc = og.Type, og.Format, og.Description

	require.NoError(t, e.generateAndApplyCRDs(context.Background(), cr, gvk, docs, false), "the kind must still be generated")
	c := statusFieldsCondition(cr)
	out.reason, out.msg, out.status, out.condType = string(c.Reason), c.Message, c.Status, string(c.Type)
	return out
}

func TestReservedConditionsIsDroppedAndReported(t *testing.T) {
	r := renderWithAdditional(t, []string{"size", "conditions"})
	require.Equal(t, []string{"conditions", "observedGeneration", "size"}, r.props, "one conditions, no duplicate")
	// Regression guard only: crdgen overwrites `conditions` unconditionally, so this holds with the
	// drop removed too. The fix is asserted by the condition below and by the generator-level test.
	require.Equal(t, "array", r.conditionsType, "crdgen's conditions is untouched")
	require.Equal(t, metav1.ConditionFalse, r.status)
	require.Equal(t, "ReservedStatusFieldIgnored", r.reason)
	require.Contains(t, r.msg, `1 of 2 declared status field(s) ignored: "conditions" is owned by the CRD generator`)
}

func TestReservedObservedGenerationIsDroppedAndReported(t *testing.T) {
	r := renderWithAdditional(t, []string{"size", "observedGeneration"})
	require.Equal(t, []string{"conditions", "observedGeneration", "size"}, r.props)
	// THE EFFECT, not the mechanism: without the drop oasgen's not-found fallback renders {type: string}
	// and crdgen keeps the author's type, so a controller's integer status write is rejected.
	require.Equal(t, "integer", r.observedGenerationType, "crdgen's observedGeneration, not a string oasgen would invent")
	require.Equal(t, "int64", r.observedGenerationFormat)
	require.Contains(t, r.observedGenerationDesc, "ObservedGeneration is the metadata.generation")
	require.Equal(t, metav1.ConditionFalse, r.status)
	require.Equal(t, "ReservedStatusFieldIgnored", r.reason)
	require.Contains(t, r.msg, `1 of 2 declared status field(s) ignored: "observedGeneration"`)
}

// The off-by-one test: both reserved names must read 2 of 3, not 1 of 3.
func TestBothReservedNamesCountTwoOfThree(t *testing.T) {
	r := renderWithAdditional(t, []string{"size", "conditions", "observedGeneration"})
	require.Equal(t, "ReservedStatusFieldIgnored", r.reason)
	require.Contains(t, r.msg, "2 of 3 declared status field(s) ignored")
	require.Contains(t, r.msg, `"conditions"`)
	require.Contains(t, r.msg, `"observedGeneration"`)
}

// Negative control: no reserved name, nothing dropped, healthy reason.
func TestNoReservedNameLeavesConditionHealthy(t *testing.T) {
	r := renderWithAdditional(t, []string{"name", "size"})
	require.Equal(t, []string{"conditions", "name", "observedGeneration", "size"}, r.props)
	require.Equal(t, string(TypeStatusFieldsResolved), r.condType)
	require.Equal(t, metav1.ConditionTrue, r.status)
	require.Equal(t, "StatusFieldsResolved", r.reason)
	require.NotContains(t, r.msg, "ignored")
}

// crdgen's keys are exact-case, so a differently-cased spelling is a different property and is kept.
func TestDifferentlyCasedNamesAreNotReserved(t *testing.T) {
	r := renderWithAdditional(t, []string{"Conditions", "observedgeneration"})
	require.Contains(t, r.props, "Conditions")
	require.Contains(t, r.props, "observedgeneration")
	require.NotEqual(t, "ReservedStatusFieldIgnored", r.reason)
}

// The kind still serves, so the reason is not a terminal one. This module has no terminal-reasons
// table (the consumer's lives in plumbing), so the guard is that the reason is a distinct string that
// the healthy/defaulted reasons do not share, and the render succeeded (asserted in renderWithAdditional).
func TestReservedReasonIsDistinctAndTheKindStillRenders(t *testing.T) {
	require.NotEqual(t, ReasonStatusFieldsDefaulted, ReasonReservedStatusFieldIgnored)
	require.NotEqual(t, ReasonStatusFieldsResolved, ReasonReservedStatusFieldIgnored)
	r := renderWithAdditional(t, []string{"size", "conditions"})
	require.Equal(t, "ReservedStatusFieldIgnored", r.reason)
}
