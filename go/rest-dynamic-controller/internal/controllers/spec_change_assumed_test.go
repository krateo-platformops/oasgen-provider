//go:build unit || integration

package restResources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	rtcondition "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
)

// Issue 1079. Two observe paths return ResourceUpToDate=true BEFORE finishObservation, so the spec-change
// check never ran: a spec edit on a no-update kind was Ready=True forever. These drive the REAL Observe (no
// kind cluster): the OAS document and the vendor are an httptest server, the apiserver is the fake dynamic
// client.
//
//	path "noverb":  the kind declares neither get nor findby  -> Ready=True/AssumedUpToDate
//	path "nilbody": the observe call returns 204              -> Ready=True/Available
type assumedEnv struct {
	t *testing.T
	e *scEnv
}

func newAssumedEnv(t *testing.T, path string) *assumedEnv {
	t.Helper()
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oas.yaml" {
			_, _ = w.Write([]byte(`
openapi: 3.0.3
info: {title: w, version: "1.0"}
servers: [{url: "http://` + r.Host + `"}]
paths:
  /w/{name}:
    get:
      parameters:
        - {name: name, in: path, required: true, schema: {type: string}}
      responses: {"204": {description: none}}
  /w:
    put:
      requestBody:
        content:
          application/json:
            schema: {type: object, properties: {name: {type: string}}}
      responses: {"200": {description: ok}}
`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(vendor.Close)

	k := scKind{actions: []string{"create", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}}
	if path == "noverb-updatable" {
		// A kind observable by neither get nor findby that DOES declare update; "name" is carried, "retention" is not.
		k = scKind{actions: []string{"create", "update", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
			identifiers: []string{"name"}, updateBody: []string{"name"}}
	}
	if path == "nilbody" {
		k = scKind{actions: []string{"get", "create", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
			identifiers: []string{"name"}, getParam: "name"}
	}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	// The runtime marks a dispatched create with an annotation; the no-verb path refuses to assume without it.
	cr := e.cr()
	meta.SetExternalCreateSucceeded(cr, time.Now())
	_, err := e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(t, err)

	info := &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: e.info.Resource}
	e.h.swaggerInfoGetter = stubGetter{info: info}
	e.h.logger = logging.NewNopLogger()
	e.info = info
	return &assumedEnv{t: t, e: e}
}

func (a *assumedEnv) observe() controllerObs {
	a.t.Helper()
	obs, err := a.e.h.Observe(context.Background(), a.e.cr())
	require.NoError(a.t, err)
	return controllerObs{ResourceExists: obs.ResourceExists, ResourceUpToDate: obs.ResourceUpToDate}
}

var assumedPaths = []struct{ name, reason, message string }{
	{"noverb", customcondition.ReasonAssumedUpToDate, "API call not found for FindBy"},
	{"nilbody", "Available", "Returned body is nil"},
}

// CONTROL: with NO edit the path is silent and keeps its own reason. Also the SETUP guard that proves each
// fixture really reaches the path it is named for.
func TestAssumedUpToDatePathsStaySilentWithoutAnEdit(t *testing.T) {
	for _, p := range assumedPaths {
		t.Run(p.name, func(t *testing.T) {
			a := newAssumedEnv(t, p.name)
			a.e.create()
			obs := a.observe()
			obs2 := a.observe()
			ready := a.e.ready()
			require.NotNil(t, ready, "SETUP: no Ready condition persisted")
			assert.Equal(t, p.reason, ready.Reason, "SETUP: this must be the %s path; message=%q", p.name, ready.Message)
			assert.Contains(t, ready.Message, p.message, "SETUP: this must be the %s path", p.name)
			assert.Equal(t, metav1.ConditionTrue, ready.Status, "CONTROL: no edit, so Ready stays True")
			assert.True(t, obs.ResourceExists && obs2.ResourceExists)
			assert.True(t, obs.ResourceUpToDate && obs2.ResourceUpToDate,
				"CONTROL: ResourceUpToDate must stay TRUE; false makes the runtime report UpdateNotDeclared on every healthy create-only kind")
		})
	}
}

// SUBJECT: an edit on a kind with no update verb is reported, naming the field.
func TestSpecEditOnAssumedUpToDatePathsOfANoUpdateKindIsReported(t *testing.T) {
	for _, p := range assumedPaths {
		t.Run(p.name, func(t *testing.T) {
			a := newAssumedEnv(t, p.name)
			a.e.create()
			a.observe()
			require.Equal(t, p.reason, a.e.ready().Reason, "SETUP: pre-edit the path must read its own assumed reason")

			a.e.edit("retention", "90d", 2)
			obs := a.observe()

			ready := a.e.ready()
			require.NotNil(t, ready)
			assert.Equal(t, customcondition.ReasonSpecChangeNoUpdateVerb, ready.Reason, "SUBJECT: reason; message=%q", ready.Message)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Contains(t, ready.Message, "spec.retention", "the message must name the changed field")
			assert.Contains(t, ready.Message, "generation 2")
			assert.Contains(t, ready.Message, "declares no update verb")
			for _, c := range unstructuredtools.GetConditions(a.e.cr()) {
				if c.Type == rtcondition.TypeSynced {
					assert.NotEqual(t, metav1.ConditionFalse, c.Status, "Synced must not be failed by a spec change")
				}
			}
			assert.True(t, obs.ResourceExists)
			assert.True(t, obs.ResourceUpToDate,
				"CONTROL: ResourceUpToDate must stay TRUE on a report too: it keeps the runtime from overwriting this reason with UpdateNotDeclared")
		})
	}
}

// CONTROL: ResourceUpToDate is TRUE on both paths, on the quiet pass and the reported one. Named so a flip
// reads as the decision it is: false would make every healthy create-only kind report UpdateNotDeclared.
func TestAssumedUpToDatePathsKeepResourceUpToDateTrue(t *testing.T) {
	for _, p := range assumedPaths {
		t.Run(p.name, func(t *testing.T) {
			a := newAssumedEnv(t, p.name)
			a.e.create()
			assert.True(t, a.observe().ResourceUpToDate, "ResourceUpToDate must be true (quiet pass)")
			a.e.edit("retention", "90d", 2)
			assert.True(t, a.observe().ResourceUpToDate, "ResourceUpToDate must be true (reported pass)")
		})
	}
}
