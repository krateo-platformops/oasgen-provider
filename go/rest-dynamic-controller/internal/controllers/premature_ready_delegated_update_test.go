//go:build unit

package restResources

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	rtcondition "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/snowplow"
)

// ISSUE 1282. A resource whose update is delegated to a RESTAction (updateApiRef) used to be stamped
// Ready=True/Available the moment the RESTAction was REQUESTED. snowplow answers 200 even when a stage
// failed, and the post-write confirmation that actually decides runs about five seconds later, so for that
// window the CR asserted a convergence nothing had checked -- and `kubectl wait --for=condition=Ready` and a
// parent composition's health rollup both read Status, so a different Reason alone would not have helped.
//
// THIS IS THE PATH THAT HAD NO TEST. The native update path a few hundred lines away has always written
// Updating() at the same point; the delegated one wrote Available, and nothing compared the two.
//
// Every assertion reads the condition back out of the client after a REAL handler.Update, never the value
// left in memory.

func delegatedUpdateEnv(t *testing.T, seed *unstructured.Unstructured) (*handler, *int32, func() *unstructured.Unstructured) {
	t.Helper()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/spec.yaml") {
			_, _ = io.WriteString(w, strings.Replace(updateCarriedDoc, "paths:", "servers:\n  - url: "+srv.URL+"\npaths:", 1))
			return
		}
		// The vendor must never be called on this path: the RESTAction is the update.
		t.Errorf("the delegated update must not call the vendor directly, but it requested %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	var calls int32
	snowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":{"phase":"applied"}}`)
	}))
	t.Cleanup(snowSrv.Close)

	h, _ := latchedHandler(t, seed)
	h.logger = logging.NewNopLogger()
	h.snowplowClient = snowplow.New(snowSrv.URL, nil)

	res := getter.Resource{
		Kind:             "Widget",
		Identifiers:      []string{"name"},
		VerbsDescription: []getter.VerbsDescription{{Action: "update", Method: "PUT", Path: "/things"}},
		UpdateApiRef:     &getter.ApiRef{Name: "ra", Namespace: "default"},
	}
	verbs, err := getter.DeclaredVerbsOf(res)
	require.NoError(t, err)
	h.SetDeclaredVerbs(verbs)
	h.swaggerInfoGetter = stubGetter{info: &getter.Info{URL: srv.URL + "/spec.yaml", ServerURL: srv.URL, Resource: res}}

	read := func() *unstructured.Unstructured {
		got, gerr := h.dynamicClient.Resource(widgetGVR).Namespace("default").Get(context.Background(), "w1", metav1.GetOptions{})
		require.NoError(t, gerr, "the seeded object must be readable, or these assertions mean nothing")
		return got
	}
	return h, &calls, read
}

// seedDrifted seeds the Ready condition Observe writes when it finds drift: this is the state an update is
// dispatched FROM, so it is the state the fix has to replace with Updating rather than with True.
func seedDrifted(t *testing.T, mg *unstructured.Unstructured, message string) {
	t.Helper()
	require.NoError(t, unstructuredtools.SetConditions(mg, metav1.Condition{
		Type:               rtcondition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             reasonResourceNotUpToDate,
		Message:            message,
	}))
}

func TestADelegatedUpdateReportsUpdatingAndNotAvailable(t *testing.T) {
	t.Attr("okf-feature", "restaction-delegation")
	mg := driftMG(1, nil)
	mg.Object["spec"] = map[string]interface{}{"name": "n"}
	seedDrifted(t, mg, "spec.name differs")
	h, calls, read := delegatedUpdateEnv(t, mg)

	require.NoError(t, h.Update(context.Background(), read()))

	// CONTROL, and the reason this test can fail for the right reason: if the RESTAction were never
	// invoked, "not Available" would be true of a branch that never ran.
	require.Equal(t, int32(1), atomic.LoadInt32(calls),
		"CONTROL: the update RESTAction must have been invoked exactly once")

	ready := readyOf(t, read())
	assert.Equal(t, metav1.ConditionFalse, ready.Status,
		"a REQUESTED update is not a converged resource: Status must not be True, which is what consumers read")
	assert.Equal(t, customcondition.ReasonUpdating, ready.Reason,
		"the delegated path must say what the native update path says")
}

// The status write is KEPT, not deleted: mutateViaRestAction projects the RESTAction's composed result into
// status and that still has to persist. Without this, "remove the Available write" would pass the test above
// while silently dropping the projection.
func TestADelegatedUpdateStillPersistsTheComposedStatus(t *testing.T) {
	mg := driftMG(1, nil)
	mg.Object["spec"] = map[string]interface{}{"name": "n"}
	seedDrifted(t, mg, "spec.name differs")
	h, _, read := delegatedUpdateEnv(t, mg)

	require.NoError(t, h.Update(context.Background(), read()))

	phase, found, err := unstructured.NestedString(read().Object, "status", "phase")
	require.NoError(t, err)
	require.True(t, found, "the RESTAction's composed status must be persisted by the update's status write")
	assert.Equal(t, "applied", phase)
}

// Issue 964's rule, which the native path already follows: the replacement condition must not erase the
// drift detail Observe recorded, or the operator loses the only description of what differed.
func TestADelegatedUpdateCarriesTheObservedDriftMessage(t *testing.T) {
	mg := driftMG(1, nil)
	mg.Object["spec"] = map[string]interface{}{"name": "n"}
	seedDrifted(t, mg, "spec.name differs from the external resource")
	h, _, read := delegatedUpdateEnv(t, mg)

	require.NoError(t, h.Update(context.Background(), read()))

	ready := readyOf(t, read())
	assert.Equal(t, "spec.name differs from the external resource", ready.Message,
		"the drift message Observe wrote must survive the Updating condition that replaces it")
}
