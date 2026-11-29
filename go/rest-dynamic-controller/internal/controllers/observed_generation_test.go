//go:build unit || integration

package restResources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/snowplow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Issue 466: crdgen declares status.observedGeneration and nothing wrote it, so the conventional gate
// `.status.observedGeneration == .metadata.generation` compared against ABSENT and never fired.
//
// EVERY ASSERTION HERE READS THE VALUE BACK OUT OF THE CLIENT after a real Observe, never the schema:
// the schema declared the field before this fix existed, so a schema assertion cannot fail.
// The main (OAS get/findby) Observe needs a live apiserver and a mock vendor, so its stamp is asserted
// in the integration TestController; this file drives the RESTAction observe path, which is offline.

func observedGenerationHandler(t *testing.T, seed *unstructured.Unstructured, statusBody string) (*handler, func(name string) *unstructured.Unstructured) {
	t.Helper()
	h, dyn := driftHandler(t, seed)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(statusBody))
	}))
	t.Cleanup(srv.Close)
	h.snowplowClient = snowplow.New(srv.URL, nil)
	return h, func(name string) *unstructured.Unstructured {
		got, err := dyn.Resource(widgetGVR).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err, "the seeded object must be readable, or these assertions mean nothing")
		return got
	}
}

func observedGenerationOf(t *testing.T, u *unstructured.Unstructured) (int64, bool) {
	t.Helper()
	v, found, err := unstructured.NestedFieldNoCopy(u.Object, "status", "observedGeneration")
	require.NoError(t, err)
	if !found {
		return 0, false
	}
	n, ok := v.(int64)
	require.True(t, ok, "observedGeneration must be an int64, got %T", v)
	return n, true
}

func observeRA(t *testing.T, h *handler, mg *unstructured.Unstructured, ref *getter.ApiRef) {
	t.Helper()
	_, handled, err := h.observeViaRestAction(context.Background(), mg, ref, nil, &getter.Resource{}, h.logger)
	require.NoError(t, err)
	require.True(t, handled)
}

func TestASuccessfulObserveStampsObservedGenerationWithTheGeneration(t *testing.T) {
	mg := driftMG(7, nil)
	h, read := observedGenerationHandler(t, mg, `{"status":{"phase":"ok"}}`)

	observeRA(t, h, mg, &getter.ApiRef{Name: "ra", Namespace: "default"})

	got, found := observedGenerationOf(t, read("w1"))
	require.True(t, found, "a successful pass must stamp status.observedGeneration")
	assert.Equal(t, int64(7), got, "the stamp must equal metadata.generation")
}

func TestTheStampMovesWhenTheGenerationIsBumped(t *testing.T) {
	mg := driftMG(7, nil)
	h, read := observedGenerationHandler(t, mg, `{"status":{"phase":"ok"}}`)
	ref := &getter.ApiRef{Name: "ra", Namespace: "default"}

	observeRA(t, h, mg, ref)
	first, _ := observedGenerationOf(t, read("w1"))
	require.Equal(t, int64(7), first, "control: the first pass stamps 7")

	// A spec edit bumps generation; the next pass starts from the persisted object.
	bumped := read("w1")
	bumped.SetGeneration(9)
	observeRA(t, h, bumped, ref)

	got, found := observedGenerationOf(t, read("w1"))
	require.True(t, found)
	assert.Equal(t, int64(9), got, "the stamp must move to the new generation, not stay at 7")
}

// A drifted pass persists Unavailable and an Update follows; stamping it would tell a gate that this
// generation was observed while the resource still differs from it.
func TestADriftedObserveDoesNotStamp(t *testing.T) {
	mg := driftMG(3, nil)
	h, read := observedGenerationHandler(t, mg, `{"status":{"phase":"drifted"}}`)
	ref := &getter.ApiRef{
		Name: "ra", Namespace: "default",
		UpToDateExpr: &getter.JQProgram{Inline: "false"},
	}

	out, handled, err := h.observeViaRestAction(context.Background(), mg, ref, nil, &getter.Resource{}, h.logger)
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, out.ResourceUpToDate, "control: this must be the drift path, or the assertion below proves nothing")
	phase, _, _ := unstructured.NestedString(read("w1").Object, "status", "phase")
	require.Equal(t, "drifted", phase,
		"control: status was persisted, so a missing stamp is the stamp's absence and not a missed write")

	_, found := observedGenerationOf(t, read("w1"))
	assert.False(t, found, "a drifted pass must leave status.observedGeneration absent")
}

// The RESTAction's own composed result must not be able to set the field: the clobber guard protects the
// value this controller writes, and this proves it does not block that write either.
func TestAComposedObservedGenerationDoesNotOverrideTheStamp(t *testing.T) {
	mg := driftMG(5, nil)
	h, read := observedGenerationHandler(t, mg, `{"status":{"observedGeneration":999,"phase":"ok"}}`)

	observeRA(t, h, mg, &getter.ApiRef{Name: "ra", Namespace: "default"})

	got, found := observedGenerationOf(t, read("w1"))
	require.True(t, found)
	assert.Equal(t, int64(5), got, "the composed 999 must be ignored and the real generation stamped")
}
