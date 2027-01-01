//go:build unit

package restResources

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
)

// ISSUE 1302. Observe's get path reports a 404 as EXISTS + UP-TO-DATE while the Pending condition is set,
// which is right for a vendor that is still provisioning an accepted create and wrong for a create that was
// DECLINED -- PendingReferent sets the same condition, nothing clears it, and the resource is reported
// converged for ever while no POST has ever been issued.
//
// THE THREE ARMS ARE THE WHOLE POINT, because the obvious fix passes the first and breaks the second.
// Each is the same 404 observe and differs ONLY in the runtime's create-tracking annotations:
//
//	arm            newest marker    a create is really in flight?   required verdict
//	declined       not-requested    no                              exists=false  (SUBJECT: issue 1302)
//	accepted       succeeded        yes, vendor provisioning        exists=true   (CONTROL)
//	interrupted    pending          yes, dispatch never finished    exists=true   (CONTROL)
//
// The `accepted` arm is the one that refutes swapping the guard for meta.ExternalCreateIncomplete: the
// runtime stamps external-create-succeeded the moment Create returns Requested=true, which an async create
// does BEFORE the vendor has provisioned anything (restResources.go sets Pending and returns
// CreateResult{Requested: true}; worker.go stamps succeeded on that). So ExternalCreateIncomplete is FALSE
// throughout the async window, and keying the guard on it would report absence and have the runtime create
// a second resource -- the duplicate-create class this branch exists to prevent.

// observe404 drives the real handler.Observe against a vendor whose GET 404s, with the Pending condition set
// and the given create-tracking annotations. It returns the observation and the number of GETs the vendor
// served, so an arm cannot pass on an observe that never reached the vendor.
func observe404(t *testing.T, annotations map[string]string) (bool, bool, int32) {
	t.Helper()
	var gets int32
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oas.yaml":
			_, _ = io.WriteString(w, `
openapi: 3.0.3
info: {title: w, version: "1.0"}
servers: [{url: "http://`+r.Host+`"}]
paths:
  /w/{name}:
    get:
      parameters:
        - {name: name, in: path, required: true, schema: {type: string}}
      responses:
        "200": {description: ok, content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
        "404": {description: absent}
`)
		case "/w/n":
			atomic.AddInt32(&gets, 1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer vendor.Close()

	k := scKind{actions: []string{"get", "create", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}, getParam: "name"}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n"}, annotations)
	info := &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: e.info.Resource}
	e.h.swaggerInfoGetter = stubGetter{info: info}
	e.h.logger = logging.NewNopLogger()

	// The Pending condition is what every arm shares: it is set by an accepted async create AND left behind
	// by a declined one, which is exactly why it cannot be the discriminator on its own.
	cr := e.cr()
	require.NoError(t, unstructuredtools.SetConditions(cr, customcondition.Pending()))
	_, err := e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.True(t, unstructuredtools.IsConditionSet(e.cr(), customcondition.Pending()),
		"SETUP: the Pending condition was not persisted, so no arm is testing the guard")

	obs, err := e.h.Observe(context.Background(), e.cr())
	require.NoError(t, err, "SETUP: the observe must complete; a returned error is not a verdict")
	require.Equal(t, int32(1), atomic.LoadInt32(&gets),
		"SETUP: the vendor served %d GETs, so this observe did not take the get path to a 404",
		atomic.LoadInt32(&gets))
	return obs.ResourceExists, obs.ResourceUpToDate, atomic.LoadInt32(&gets)
}

// markers builds the annotation shape the runtime leaves behind, newest last.
func markers(order ...string) map[string]string {
	base := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	out := map[string]string{}
	for i, k := range order {
		out[k] = base.Add(time.Duration(i) * time.Minute).UTC().Format(time.RFC3339)
	}
	return out
}

// SUBJECT (issue 1302): the create was DECLINED. pending was stamped before the attempt and not-requested
// when it ended without issuing one, so not-requested is newest. No POST exists and none is in flight: the
// observe must report absence so the runtime's own re-dispatch (worker.go's `!observation.ResourceExists`
// arm) can retry the create once the referent appears.
func TestADeclinedCreateIsNotReportedAsConverged(t *testing.T) {
	t.Attr("okf-feature", "create-safety")
	exists, upToDate, _ := observe404(t, markers(
		meta.AnnotationKeyExternalCreatePending,
		meta.AnnotationKeyExternalCreateNotRequested,
	))
	require.False(t, exists,
		"SUBJECT: a create that was DECLINED (not-requested is the newest marker) was reported as EXISTING, so "+
			"the runtime will never retry it and the resource stalls at up-to-date for ever (issue 1302)")
	require.False(t, upToDate,
		"SUBJECT: a resource that does not exist was reported up-to-date (issue 1302)")
}

// CONTROL A, and the arm that fails if the guard is keyed on meta.ExternalCreateIncomplete: an async create
// the vendor ACCEPTED. The runtime has already stamped succeeded (it does so as soon as Create returns
// Requested=true), while the vendor is still provisioning and the GET still 404s. Reporting absence here is
// the duplicate-create bug.
func TestAnAcceptedAsyncCreateStillReportsExists(t *testing.T) {
	exists, upToDate, _ := observe404(t, markers(
		meta.AnnotationKeyExternalCreatePending,
		meta.AnnotationKeyExternalCreateSucceeded,
	))
	require.True(t, exists,
		"CONTROL: an accepted async create (succeeded stamped, vendor still provisioning, GET 404) was reported "+
			"ABSENT, so the runtime will issue a SECOND create: this is the duplicate-create class the Pending "+
			"branch exists to prevent")
	require.True(t, upToDate,
		"CONTROL: an accepted async create was reported as needing an update while it is still provisioning")
}

// CONTROL B: the create dispatch itself did not finish -- pending is the newest marker, which is the state
// the runtime's own incomplete-create recovery observes. Whether the create landed is unknown, so absence
// must not be asserted.
func TestAnInterruptedCreateStillReportsExists(t *testing.T) {
	t.Attr("okf-feature", "create-safety")
	exists, upToDate, _ := observe404(t, markers(
		meta.AnnotationKeyExternalCreateSucceeded,
		meta.AnnotationKeyExternalCreateFailed,
		meta.AnnotationKeyExternalCreatePending,
	))
	require.True(t, exists,
		"CONTROL: a create whose dispatch never completed (pending is the newest marker) was reported ABSENT")
	require.True(t, upToDate,
		"CONTROL: a create whose dispatch never completed was reported as needing an update")
}

// observeTombstone drives handler.Observe against a vendor whose GET returns a SUCCESSFUL body that the
// verb's notFoundBody predicate reads as absent (a tombstone), with the Pending condition set and the given
// create-tracking annotations. Site 720 reads the same question with the opposite polarity -- it SKIPS the
// predicate while a create is in flight -- so it needs its own arms.
func observeTombstone(t *testing.T, annotations map[string]string) (bool, bool) {
	t.Helper()
	var gets int32
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oas.yaml":
			_, _ = io.WriteString(w, `
openapi: 3.0.3
info: {title: w, version: "1.0"}
servers: [{url: "http://`+r.Host+`"}]
paths:
  /w/{name}:
    get:
      parameters:
        - {name: name, in: path, required: true, schema: {type: string}}
      responses:
        "200": {description: ok, content: {application/json: {schema: {type: object, properties: {name: {type: string}, deleted: {type: boolean}}}}}}
`)
		case "/w/n":
			atomic.AddInt32(&gets, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"name":"n","deleted":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer vendor.Close()

	k := scKind{actions: []string{"get", "create", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}, getParam: "name"}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n"}, annotations)
	res := e.info.Resource
	declared := false
	for i := range res.VerbsDescription {
		if res.VerbsDescription[i].Action == "get" {
			res.VerbsDescription[i].NotFoundBody = &getter.JQProgram{Inline: `.deleted == true`}
			declared = true
		}
	}
	require.True(t, declared, "SETUP: the fixture declared no get verb to hang notFoundBody on")
	info := &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: res}
	e.h.swaggerInfoGetter = stubGetter{info: info}
	e.h.logger = logging.NewNopLogger()

	cr := e.cr()
	require.NoError(t, unstructuredtools.SetConditions(cr, customcondition.Pending()))
	_, err := e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(t, err)

	obs, err := e.h.Observe(context.Background(), e.cr())
	require.NoError(t, err, "SETUP: the observe must complete; a returned error is not a verdict")
	require.Equal(t, int32(1), atomic.LoadInt32(&gets),
		"SETUP: the vendor served %d GETs, so this observe never reached the tombstone body",
		atomic.LoadInt32(&gets))
	return obs.ResourceExists, obs.ResourceUpToDate
}

// SUBJECT, the other door onto issue 1302: after a DECLINED create the Pending condition stayed set for ever,
// which skipped the notFoundBody predicate for ever -- so a resource the vendor reports as tombstoned was
// never recreated either. The decline means no create was ever issued, so this body cannot be a transient
// provisioning body and the predicate must run.
func TestATombstoneIsReadAfterADeclinedCreate(t *testing.T) {
	exists, upToDate := observeTombstone(t, markers(
		meta.AnnotationKeyExternalCreatePending,
		meta.AnnotationKeyExternalCreateNotRequested,
	))
	require.False(t, exists,
		"SUBJECT: the vendor reported the resource as tombstoned and the last create pass was DECLINED, but the "+
			"notFoundBody predicate was skipped as though a create were in flight (issue 1302)")
	require.False(t, upToDate,
		"SUBJECT: a tombstoned resource was reported up-to-date (issue 1302)")
}

// CONTROL C: the same tombstone-looking body during an ACCEPTED async create, where it may be a transient
// provisioning shape. The predicate must stay skipped, or Create re-triggers in a loop.
func TestATombstoneIsNotReadDuringAnAcceptedAsyncCreate(t *testing.T) {
	exists, _ := observeTombstone(t, markers(
		meta.AnnotationKeyExternalCreatePending,
		meta.AnnotationKeyExternalCreateSucceeded,
	))
	require.True(t, exists,
		"CONTROL: a body that the notFoundBody predicate reads as absent was acted on DURING an accepted async "+
			"create, where it may be a transient provisioning shape: Create will re-trigger in a loop")
}
