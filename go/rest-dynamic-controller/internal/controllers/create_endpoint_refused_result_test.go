//go:build unit

package restResources

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Issue 1107. The condition for a refused create was always right; the CreateResult handed to the runtime
// said Requested:true, so the runtime recorded a success. These assert the RETURNED RESULT, because the
// persisted condition is identical before and after the fix and proves nothing.

func TestARefusedCreateTellsTheRuntimeNothingWasRequested(t *testing.T) {
	mg := driftMG(1, nil)
	h, _ := observeAuthzHandler(t, mg)

	res, handled, cerr := h.createEndpointRefusedResult(context.Background(), mg, realRefusal(t), h.logger)

	require.NoError(t, cerr)
	require.True(t, handled)
	assert.False(t, res.Requested,
		"nothing left this process; Requested:true makes the runtime stamp external-create-succeeded")
	assert.Equal(t, condition.ReasonCreateFailed, res.Reason)
	assert.Zero(t, res.RecheckAfter,
		"a policy refusal needs a person; zero is DELIBERATE no-recheck, the resync re-evaluates after a config edit")
	require.Len(t, res.Conditions, 2, "Ready and Synced, as for an authorization denial")
	assert.ElementsMatch(t, []string{"Ready", "Synced"},
		[]string{res.Conditions[0].Type, res.Conditions[1].Type})
	for _, c := range res.Conditions {
		assert.Equal(t, condition.ReasonCreateFailed, c.Reason)
		assert.Equal(t, "False", string(c.Status))
	}
}

func TestAConflictedRefusedCreateStillRequeuesAndStillSaysNotRequested(t *testing.T) {
	h := alwaysConflicting(t)

	res, handled, cerr := h.createEndpointRefusedResult(context.Background(), driftMG(1, nil), realRefusal(t), h.logger)

	require.Error(t, cerr, "a swallowed conflict would stop retrying a resource with no condition written")
	assert.True(t, apierrors.IsConflict(cerr))
	assert.False(t, handled)
	assert.False(t, res.Requested)
}

func TestAnUnrelatedCreateErrorIsNotWrappedInARefusalResult(t *testing.T) {
	mg := driftMG(1, nil)
	h, _ := observeAuthzHandler(t, mg)

	res, handled, cerr := h.createEndpointRefusedResult(context.Background(), mg, errors.New("boom"), h.logger)

	assert.NoError(t, cerr)
	assert.False(t, handled)
	assert.Empty(t, res.Conditions)
	assert.Empty(t, res.Reason)
}

// The behavioural arms above cannot see CreateWithResult itself, and a helper nobody calls passes them
// all. Assert the call site routes through it and no longer returns Requested:true for the refusal.
func TestCreateWithResultReturnsTheRefusedResultNotRequestedTrue(t *testing.T) {
	b, err := os.ReadFile("restResources.go")
	require.NoError(t, err)
	src := string(b)
	fn := strings.Index(src, "func (h *handler) CreateWithResult(")
	require.NotEqual(t, -1, fn)
	end := strings.Index(src[fn+1:], "\nfunc ")
	require.NotEqual(t, -1, end)
	body := src[fn : fn+1+end]

	assert.Contains(t, body, "h.createEndpointRefusedResult(ctx, mg, err, log)")
	assert.NotContains(t, body, `h.stopOnEndpointRefusal(ctx, mg, "create"`,
		"calling the helper directly lets the caller choose Requested again")
	assert.NotContains(t, body, "controller.CreateResult{Requested: true}, cerr")
}
