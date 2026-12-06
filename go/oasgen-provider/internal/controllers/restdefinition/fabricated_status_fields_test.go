//go:build unit

package restdefinition

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

func statusFieldsCondition(cr *definitionv1alpha1.RestDefinition) rtv1.Condition {
	return cr.GetCondition(TypeStatusFieldsResolved)
}

// An unresolvable declared status field reaches the CR on the new condition, named.
func TestUnresolvableStatusFieldSetsDefectConditionNamingIt(t *testing.T) {
	e := externalForWarningTest(t)
	docs, cr := docSetFor(t)
	cr.Spec.Resource.AdditionalStatusFields = []string{"no_such_status_field"}

	require.NoError(t, e.generateAndApplyCRDs(context.Background(), cr, render.TargetGVK(cr, docs.Default()), docs, false))

	got := statusFieldsCondition(cr)
	require.Equal(t, metav1.ConditionFalse, got.Status)
	require.Equal(t, ReasonStatusFieldsDefaulted, got.Reason)
	require.True(t, strings.Contains(got.Message, "no_such_status_field"), got.Message)
}

// A definition whose fields all resolve gets the healthy counterpart, not the defect.
func TestResolvedStatusFieldsGetHealthyConditionNotDefect(t *testing.T) {
	e := externalForWarningTest(t)
	docs, cr := docSetFor(t)

	require.NoError(t, e.generateAndApplyCRDs(context.Background(), cr, render.TargetGVK(cr, docs.Default()), docs, false))

	got := statusFieldsCondition(cr)
	require.Equal(t, metav1.ConditionTrue, got.Status)
	require.Equal(t, ReasonStatusFieldsResolved, got.Reason)
	require.Equal(t, TypeStatusFieldsResolved, got.Type)
	// issue 1136: the True states its denominator, taken from what the fixture declares (one identifier).
	n := len(mustDeclaredStatusFields(t, cr.Spec.Resource.Identifiers, cr.Spec.Resource.AdditionalStatusFields))
	require.Equal(t, 1, n, "the fixture declares one identifier; the count below is only meaningful against a known N")
	require.Contains(t, got.Message, "all 1 of 1 declared status field(s) resolved", got.Message)
}

// issue 1136, end to end through the real render: zero declared is NOT "0 of 0" and NOT the N-of-N text.
func TestZeroDeclaredStatusFieldsSayNothingToResolveThroughRealRender(t *testing.T) {
	e := externalForWarningTest(t)
	docs, cr := docSetFor(t)
	cr.Spec.Resource.Identifiers = nil
	cr.Spec.Resource.AdditionalStatusFields = nil
	require.NoError(t, e.generateAndApplyCRDs(context.Background(), cr, render.TargetGVK(cr, docs.Default()), docs, false))

	got := statusFieldsCondition(cr)
	require.Equal(t, metav1.ConditionTrue, got.Status)
	require.Equal(t, ReasonStatusFieldsResolved, got.Reason)
	require.Contains(t, got.Message, "declares no status fields", got.Message)
	require.NotContains(t, got.Message, "0 of 0")
}

// The defect clears on the next render once the declaration is fixed.
func TestDefectConditionClearsWhenFieldIsFixed(t *testing.T) {
	e := externalForWarningTest(t)
	docs, cr := docSetFor(t)
	cr.Spec.Resource.AdditionalStatusFields = []string{"no_such_status_field"}
	require.NoError(t, e.generateAndApplyCRDs(context.Background(), cr, render.TargetGVK(cr, docs.Default()), docs, false))
	require.Equal(t, metav1.ConditionFalse, statusFieldsCondition(cr).Status)

	cr.Spec.Resource.AdditionalStatusFields = nil
	require.NoError(t, e.generateAndApplyCRDs(context.Background(), cr, render.TargetGVK(cr, docs.Default()), docs, false))
	require.Equal(t, metav1.ConditionTrue, statusFieldsCondition(cr).Status)
}
