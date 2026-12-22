//go:build unit || integration

// The tag is the UNION because this file defines persistReady, used from refusal_policy_fingerprint_test.go,
// which is tagged `unit || integration`. Built with `integration` alone the definition would be
// excluded while the consumer is not, and the package fails to BUILD (issue 1321). CI passes
// `unit,integration` together, so no gate saw it: the unit file was always compiled.

package restResources

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
)

// Issue 1109. #1108 made a refused create report Ready=False/CreateFailed, but on a kind declaring NEITHER
// get nor findby the next Observe wrote Ready=True/AssumedUpToDate over it. None of #1108's tests crossed a
// pass boundary (each asserted the CreateResult or the persisted condition immediately), so none could see
// it. These drive the refused create and THEN the real Observe, and assert what the Observe left.

// refusedCreateEnv builds the noverb fixture in the state a refused create leaves: no external-create-succeeded
// stamp (the runtime does not stamp one for Requested:false), the pending and not-requested markers set.
func refusedCreateEnv(t *testing.T) *assumedEnv { return refusedCreateEnvFor(t, "noverb") }

func refusedCreateEnvFor(t *testing.T, path string) *assumedEnv {
	t.Helper()
	a := newAssumedEnv(t, path)
	cr := a.e.cr()
	ann := cr.GetAnnotations()
	delete(ann, "krateo.io/external-create-succeeded")
	cr.SetAnnotations(ann)
	require.True(t, meta.GetExternalCreateSucceeded(cr).IsZero(), "SETUP: the succeeded stamp must be gone")
	meta.SetExternalCreatePending(cr, time.Now())
	meta.SetExternalCreateNotRequested(cr, time.Now())
	_, err := a.e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(t, err)
	a.e.create()
	return a
}

func persistReady(t *testing.T, a *assumedEnv, c metav1.Condition) {
	t.Helper()
	cr := a.e.cr()
	require.NoError(t, unstructuredtools.SetConditions(cr, c))
	_, err := tools.UpdateStatus(context.Background(), cr, tools.UpdateOptions{
		Pluralizer: a.e.h.pluralizer, DynamicClient: a.e.h.dynamicClient})
	require.NoError(t, err)
}

func TestARefusedCreateSurvivesTheNextObserveOnANeitherVerbKind(t *testing.T) {
	a := refusedCreateEnv(t)

	_, handled, cerr := a.e.h.createEndpointRefusedResult(context.Background(), a.e.cr(), realRefusal(t), a.e.h.logger)
	require.NoError(t, cerr)
	require.True(t, handled)
	before := a.e.ready()
	require.NotNil(t, before)
	require.Equal(t, customcondition.ReasonCreateFailed, before.Reason, "SETUP: the refusal must have been recorded")

	obs := a.observe() // the resync

	ready := a.e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonCreateFailed, ready.Reason,
		"SUBJECT: the Observe erased the refusal; got Ready=%s/%s: %s", ready.Status, ready.Reason, ready.Message)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.True(t, obs.ResourceExists && obs.ResourceUpToDate,
		"CONTROL: the return value is unchanged; reporting not-exists would make the runtime create again")
	a.observe()
	assert.Equal(t, customcondition.ReasonCreateFailed, a.e.ready().Reason, "stable across a second resync")
}

// AuthorizationDenied IS reachable here: Create runs for any kind with a create verb, and the runtime
// persists createAuthorizationDeniedResult's conditions.
func TestADeniedCreateSurvivesTheNextObserveOnANeitherVerbKind(t *testing.T) {
	a := refusedCreateEnv(t)
	res := a.e.h.createAuthorizationDeniedResult(a.e.cr(), "create", assert.AnError, a.e.h.logger)
	persistReady(t, a, res.Conditions[0])
	require.Equal(t, customcondition.ReasonAuthorizationDenied, a.e.ready().Reason, "SETUP")

	a.observe()

	assert.Equal(t, customcondition.ReasonAuthorizationDenied, a.e.ready().Reason, "SUBJECT: the denial was erased")
}

// CONTROL: with no refusal on the object the path still asserts AssumedUpToDate (the pre-existing behaviour).
func TestAssumedUpToDateStillWrittenWhenNothingWasRefused(t *testing.T) {
	a := refusedCreateEnv(t)
	a.observe()
	assert.Equal(t, customcondition.ReasonAssumedUpToDate, a.e.ready().Reason)
}

// Issue 1115. On a kind declaring NO update verb the recorded refusal WINS over a spec-change condition: the
// edit cannot be applied, and CreateFailed names the remedy. a.e.ready reads the persisted object back.
func TestARecordedRefusalWinsOverASpecChangeOnAKindWithNoUpdateVerb(t *testing.T) {
	a := refusedCreateEnv(t)
	_, _, cerr := a.e.h.createEndpointRefusedResult(context.Background(), a.e.cr(), realRefusal(t), a.e.h.logger)
	require.NoError(t, cerr)
	a.e.edit("retention", "90d", 2)

	obs := a.observe()

	ready := a.e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonCreateFailed, ready.Reason, "SUBJECT: got %s: %s", ready.Reason, ready.Message)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.True(t, obs.ResourceExists && obs.ResourceUpToDate, "CONTROL: return value unchanged")
}

// CONTROL ARM (passes before and after the change): a kind that DECLARES update keeps the old ordering.
func TestASpecChangeStillWinsOverARecordedRefusalOnAKindWithAnUpdateVerb(t *testing.T) {
	a := refusedCreateEnvFor(t, "noverb-updatable")
	require.True(t, declaresUpdate(&a.e.info.Resource), "SETUP: the fixture must declare update")
	_, _, cerr := a.e.h.createEndpointRefusedResult(context.Background(), a.e.cr(), realRefusal(t), a.e.h.logger)
	require.NoError(t, cerr)
	require.Equal(t, customcondition.ReasonCreateFailed, a.e.ready().Reason, "SETUP: refusal recorded")
	a.e.edit("retention", "90d", 2)

	a.observe()

	assert.Equal(t, customcondition.ReasonSpecChangeOutsideCompareScope, a.e.ready().Reason)
}

// A create-only kind with a spec edit and NO refusal still reports the spec change.
func TestASpecChangeIsReportedOnAKindWithNoUpdateVerbAndNoRefusal(t *testing.T) {
	a := refusedCreateEnv(t)
	a.e.edit("retention", "90d", 2)

	a.observe()

	assert.Equal(t, customcondition.ReasonSpecChangeNoUpdateVerb, a.e.ready().Reason)
}
