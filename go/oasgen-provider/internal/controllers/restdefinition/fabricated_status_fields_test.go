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
	require.Empty(t, got.Message)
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
