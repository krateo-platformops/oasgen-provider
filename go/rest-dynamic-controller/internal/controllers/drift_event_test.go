//go:build unit || integration

package restResources

import (
	"context"
	"testing"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #1047 / #1053: the drift latch's event had the reason of a SUCCESSFUL update and fired on every observe.

func driftEventHandler(t *testing.T, mg *unstructured.Unstructured) (*handler, *recordingEvents) {
	t.Helper()
	h, _ := driftHandler(t, mg)
	evs := &recordingEvents{}
	h.eventRecorder = evs
	return h, evs
}

func observeN(t *testing.T, h *handler, mg *unstructured.Unstructured, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		_, err := h.observeDrift(context.Background(), mg, sizeDrift, logging.NewNopLogger())
		require.NoError(t, err)
	}
}

// THE CADENCE AND THE REASON: 11 observes (5 to latch, 6 latched) emit ONE event.
func TestDriftLatchEmitsOneEventNotOnePerObserve(t *testing.T) {
	t.Attr("okf-feature", "unfixable-drift")
	mg := driftMG(1, nil)
	h, evs := driftEventHandler(t, mg)

	observeN(t, h, mg, maxDriftRepeats-1)
	require.Empty(t, evs.all(), "SETUP: nothing may be emitted before the latch")

	observeN(t, h, mg, 1+6)
	got := evs.all()
	require.Len(t, got, 1, "SUBJECT: one event per latch, not one per observe")
	assert.Equal(t, "DriftNotConverging", string(got[0].Reason))
	assert.NotEqual(t, reasonUpdated, got[0].Reason)
	assert.Contains(t, got[0].Message, "differed for 5 consecutive checks")
	// The condition keeps the running count: only the event's cadence changed.
	c := condOf(mg, condition.TypeReady)
	require.NotNil(t, c)
	assert.Contains(t, c.Message, "reported on 11 consecutive checks")
}

// THE RE-ARM: a new generation is a new latch and emits again. "Once ever" would fail here.
func TestDriftLatchReArmsOnANewSignature(t *testing.T) {
	mg := driftMG(1, nil)
	h, evs := driftEventHandler(t, mg)
	observeN(t, h, mg, maxDriftRepeats+3)
	require.Len(t, evs.all(), 1, "SETUP")

	mg.SetGeneration(2)
	observeN(t, h, mg, maxDriftRepeats+3)
	got := evs.all()
	require.Len(t, got, 2, "SUBJECT: a new generation is a new latch")
	assert.Equal(t, "DriftNotConverging", string(got[1].Reason))
}

// The reason literals, so a rename or a collision with the successful-update reason is caught.
func TestDriftReasonIsDistinctFromUpdated(t *testing.T) {
	assert.Equal(t, "ResourceUpdated", string(reasonUpdated))
	assert.Equal(t, "DriftNotConverging", string(reasonDriftNotConverging))
}
