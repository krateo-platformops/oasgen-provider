//go:build unit

package restResources

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
)

// ISSUE 1078, THE WIRING. TestTheLatchedReportFiresExactlyOnceAtTheBudget calls reportLatchedInferredAbsence
// directly, so the one line in Observe that calls it could be deleted with build and suite green. This drives
// handler.Observe itself against an httptest vendor whose findby list is always empty.
//
// THE LATCH IS REACHED BY REPEATED OBSERVES, never by writing the count annotation: the count accumulates
// through Observe's own patch exactly as in production, one observe per increment, re-reading the CR from the
// (fake) apiserver each time as the runtime does.
//
// TWO assertions, kept apart so they fail differently:
//
//	SETUP   every observe listed the vendor (empty) and returned the pending-latch verdict. A fixture that
//	        never latches fails here, with "SETUP:", instead of satisfying an event assertion that could
//	        never fire.
//	SUBJECT Observe persisted the latch count (it is written only by the call under test, so it is the
//	        subject's output, not setup) and recorded exactly one AbsenceLatched Warning.
func TestObserveReportsALatchedInferredAbsence(t *testing.T) {
	var lists, empties int32
	const body = `[]`
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oas.yaml":
			_, _ = io.WriteString(w, `
openapi: 3.0.3
info: {title: w, version: "1.0"}
servers: [{url: "http://`+r.Host+`"}]
paths:
  /w:
    get:
      responses: {"200": {description: ok, content: {application/json: {schema: {type: array, items: {type: object, properties: {name: {type: string}}}}}}}}
`)
		case "/w":
			atomic.AddInt32(&lists, 1)
			w.Header().Set("Content-Type", "application/json")
			if body == `[]` {
				atomic.AddInt32(&empties, 1)
			}
			_, _ = io.WriteString(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer vendor.Close()

	k := scKind{actions: []string{"findby", "create", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n"}, nil)
	// findby is a GET on the collection; newSCEnv maps every verb to PUT.
	for i := range e.info.Resource.VerbsDescription {
		if e.info.Resource.VerbsDescription[i].Action == "findby" {
			e.info.Resource.VerbsDescription[i].Method = "GET"
		}
	}
	info := &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: e.info.Resource}
	e.h.swaggerInfoGetter = stubGetter{info: info}
	e.h.logger = logging.NewNopLogger()

	// A create is pending: this is what makes an empty findby take the latch rather than the create path.
	cr := e.cr()
	require.NoError(t, unstructuredtools.SetConditions(cr, customcondition.Pending()))
	_, err := e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(t, err)

	warnings := func() int {
		n := 0
		for _, ev := range e.events.all() {
			if ev.Reason == reasonAbsenceLatched && ev.Type == event.TypeWarning {
				n++
			}
		}
		return n
	}

	for i := 1; i <= maxLatchedAbsenceRepeats; i++ {
		obs, err := e.h.Observe(context.Background(), e.cr())
		require.NoError(t, err, "SETUP: observe %d", i)
		require.True(t, obs.ResourceExists && obs.ResourceUpToDate,
			"SETUP: observe %d did not take the pending latch (exists+up-to-date), so the count cannot build", i)
		if i < maxLatchedAbsenceRepeats {
			require.Zero(t, warnings(), "SETUP: the report fired at observe %d, before the budget of %d", i, maxLatchedAbsenceRepeats)
		}
	}

	// SETUP CONTROL: every observe really listed the vendor and took the latch (asserted per observe above).
	// The count is deliberately NOT a setup assertion: it is written by the very call under test, so with
	// that call deleted it would fail as "SETUP" and misname the cause.
	require.Equal(t, int32(maxLatchedAbsenceRepeats), atomic.LoadInt32(&lists),
		"SETUP: the vendor must have served one findby response per observe")
	require.Equal(t, atomic.LoadInt32(&lists), atomic.LoadInt32(&empties),
		"SETUP: the vendor's findby responses were not all EMPTY, so the resource was FOUND and there is no "+
			"absence to latch; the fixture is wrong, not the call site")

	// SUBJECT 1: Observe counted the latches (its own patch, never seeded here).
	require.Equal(t, strconv.Itoa(maxLatchedAbsenceRepeats), e.cr().GetAnnotations()[annotationLatchedAbsenceRepeats],
		"SUBJECT: %d latched observes completed but Observe recorded no latch count: reportLatchedInferredAbsence "+
			"is no longer reached from Observe (issue 1078)", maxLatchedAbsenceRepeats)

	// SUBJECT 2: Observe emitted the report, once.
	assert.Equal(t, 1, warnings(), "SUBJECT: the latch built to the budget but Observe emitted no AbsenceLatched "+
		"Warning: the report is silent again (issue 1078). events: %+v", e.events.all())
}
