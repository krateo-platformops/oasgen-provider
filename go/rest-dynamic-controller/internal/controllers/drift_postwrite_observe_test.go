//go:build unit || integration

package restResources

import (
	"context"
	"fmt"
	"testing"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #1052. The post-write confirmation Observe (unstructured-runtime v1.41.0+) calls the handler, and the
// handler counted it as a drift check: every update spent 2 of maxDriftRepeats, the latch fired after 2
// updates in ~5 minutes instead of 4 in ~15, and a vendor that drops writes during its settling window was
// left stuck. The fix: a confirmation pass records nothing (no count, no signature) and never latches.
//
// THE ROW THAT SEPARATES A FIX FROM A WORKAROUND is the count in the FIRST latch report. Raising
// maxDriftRepeats to 9 also gives 4 writes before the latch, so every write-count assertion passes on it;
// only "5 consecutive checks" in the Ready CONDITION says the budget is intact (5) rather than padded (9).
// It is asserted on the condition, not the event, so it survives #1053 removing the count from the event.
//
// WHY THE SEQUENCE IS DRIVEN HERE AND NOT THROUGH THE RUNTIME. The runtime's contract is [false, true] for
// a successful write (its own worker tests) and [false] for a failed one. Through the real controller over
// the fake client every annotation patch re-queues an immediate Observe, so scheduled passes race ahead of
// the low-priority confirmation: measured, a run of ~250 passes held ONE confirmation, after the latch. A
// runtime-driven test of this therefore cannot distinguish a counted confirmation from an uncounted one, and
// was dropped for that reason rather than kept as a test that passes on the defect.

var sizeDrift = comparison.ComparisonResult{IsEqual: false, Reason: &comparison.Reason{Reason: "values differ", Path: []string{"spec", "size"}}}

func confirmHandler(t *testing.T, ann map[string]string) (*handler, *unstructured.Unstructured) {
	t.Helper()
	mg := driftMG(1, ann)
	h, _ := driftHandler(t, mg)
	h.eventRecorder = event.NewNopRecorder()
	return h, mg
}

func driftAnn(repeats string) map[string]string {
	return map[string]string{annotationDriftSignature: "gen=1;field=spec.size", annotationDriftRepeats: repeats}
}

// driveToLatch plays the runtime's sequence against the real observeDrift: a scheduled Observe, then (when
// the pass asked for an update and the write succeeded) the marked confirmation Observe. It returns the
// number of writes issued, and the Ready message at the FIRST latch report.
func driveToLatch(t *testing.T, writeSucceeds bool) (writes int, firstLatch string) {
	t.Helper()
	h, mg := confirmHandler(t, nil)
	log := logging.NewNopLogger()
	for i := 0; i < 40; i++ {
		obs, err := h.observeDrift(context.Background(), mg, sizeDrift, log)
		require.NoError(t, err)
		if obs.ResourceUpToDate {
			c := condOf(mg, condition.TypeReady)
			require.NotNil(t, c, "SETUP: latched with no Ready condition")
			require.Equal(t, customcondition.ReasonDriftNotConverging, c.Reason, "SETUP: latched but not as DriftNotConverging")
			return writes, c.Message
		}
		writes++ // the runtime issues the Update the unlatched report asked for
		if writeSucceeds {
			_, err = h.observeDrift(controller.WithPostWriteObserve(context.Background()), mg, sizeDrift, log)
			require.NoError(t, err)
		}
	}
	require.Fail(t, "SETUP: 40 passes and the latch never fired")
	return
}

// THE SUBJECT: a drifting kind that declares update, a successful write after every unlatched pass and its
// confirmation after that. Four writes land before the fifth CHECK latches, and the report says 5.
func TestPostWriteConfirmationsDoNotSpendTheDriftBudget(t *testing.T) {
	writes, first := driveToLatch(t, true)
	assert.Equal(t, 4, writes, "SUBJECT (LC1): writes before the latch")
	assert.Contains(t, first, fmt.Sprintf("reported on %d consecutive checks", maxDriftRepeats),
		"SUBJECT (LC5c): the FIRST latch report must state %d consecutive checks. Got: %s", maxDriftRepeats, first)
	// The literal, so that changing maxDriftRepeats cannot move the test with it.
	assert.Contains(t, first, "reported on 5 consecutive checks",
		"SUBJECT (LC5c): a larger number means the budget was padded, a smaller one that confirmations were counted")
}

// CONTROL 4: a confirmation only follows a SUCCESSFUL write. After a failed one the runtime marks nothing
// ([false]), every pass counts, and the latch still fires at 5 checks with 4 attempts. A failed write
// treated as confirmed would count nothing and never latch (SETUP in driveToLatch).
func TestControlAFailedWriteIsNotConfirmedAndTheBudgetStillCounts(t *testing.T) {
	writes, first := driveToLatch(t, false)
	assert.Equal(t, 4, writes, "CONTROL: attempts before the latch")
	assert.Contains(t, first, "reported on 5 consecutive checks", "CONTROL: unmarked passes must count, latching at 5. Got: %s", first)
}

// CONFIRMATION RECORDS NOTHING: neither the count nor the signature moves, and at a stored 4 it does NOT
// latch (a counted pass would have made it 5 and latched).
func TestAConfirmationPassLeavesTheDriftBookkeepingUntouched(t *testing.T) {
	h, mg := confirmHandler(t, driftAnn("4"))
	require.Equal(t, "gen=1;field=spec.size", driftSignature(mg, sizeDrift), "SETUP: fixture signature must match what observeDrift computes, or the count would restart rather than prove anything")
	before := map[string]string{}
	for k, v := range mg.GetAnnotations() {
		before[k] = v
	}

	obs, err := h.observeDrift(controller.WithPostWriteObserve(context.Background()), mg, sizeDrift, logging.NewNopLogger())
	require.NoError(t, err)

	assert.Equal(t, before, mg.GetAnnotations(), "SUBJECT: a confirmation pass wrote drift bookkeeping")
	assert.False(t, obs.ResourceUpToDate, "SUBJECT: the confirmation must report the drift honestly, not latch")
}

// CONTROL 3, load-bearing: the SAME drift on a scheduled (unmarked) Observe still increments, and at 5
// still latches. If it were broken the test above would still pass and the latch would never fire.
func TestControlAScheduledObserveStillCountsAndLatchesAtFive(t *testing.T) {
	t.Attr("okf-feature", "unfixable-drift")
	h, mg := confirmHandler(t, driftAnn("3"))

	obs, err := h.observeDrift(context.Background(), mg, sizeDrift, logging.NewNopLogger())
	require.NoError(t, err)
	assert.Equal(t, "4", mg.GetAnnotations()[annotationDriftRepeats], "CONTROL: a scheduled pass must increment")
	assert.False(t, obs.ResourceUpToDate, "CONTROL: 4 of 5 does not latch")

	obs, err = h.observeDrift(context.Background(), mg, sizeDrift, logging.NewNopLogger())
	require.NoError(t, err)
	assert.Equal(t, "5", mg.GetAnnotations()[annotationDriftRepeats], "CONTROL: a scheduled pass must increment")
	assert.True(t, obs.ResourceUpToDate, "CONTROL: the fifth scheduled check must latch")
}
