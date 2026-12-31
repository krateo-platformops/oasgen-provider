//go:build unit

package restResources

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/pb33f/libopenapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	rtcondition "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// ISSUE 1224. A spec edit is dispatched to Update with no Observe, so Update must not send a body that cannot
// carry the edit. These tests assert on what a REAL HTTP vendor received, never on what the controller
// believed, and drive the real handler.Update.
//
// The update body here carries `name` and `adminPassword`; `retention` is NOT in it. The vendor's GET answer
// (used for the observe that follows) never returns adminPassword, which is the write-only shape.

const updateCarriedDoc = `
openapi: 3.0.3
info: {title: things, version: "1"}
paths:
  /things:
    put:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
                adminPassword: {type: string}
      responses: {"200": {description: ok}}
`

type putRecorder struct {
	mu   sync.Mutex
	puts []map[string]interface{}
}

func (p *putRecorder) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.puts)
}

func (p *putRecorder) last() map[string]interface{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.puts) == 0 {
		return nil
	}
	return p.puts[len(p.puts)-1]
}

type carriedEditEnv struct {
	t      *testing.T
	h      *handler
	vendor *putRecorder
	info   *getter.Info
	cs     *clientSet
}

func newCarriedEditEnv(t *testing.T, scope string, spec map[string]interface{}) *carriedEditEnv {
	t.Helper()
	rec := &putRecorder{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/spec.yaml"):
			_, _ = io.WriteString(w, strings.Replace(updateCarriedDoc, "paths:", "servers:\n  - url: "+srv.URL+"\npaths:", 1))
		case r.Method == http.MethodPut && r.URL.Path == "/things":
			b, _ := io.ReadAll(r.Body)
			var got map[string]interface{}
			_ = json.Unmarshal(b, &got)
			rec.mu.Lock()
			rec.puts = append(rec.puts, got)
			rec.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"name":"n"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	mg := driftMG(1, nil)
	mg.Object["spec"] = spec
	require.NoError(t, unstructuredtools.SetConditions(mg, metav1.Condition{
		Type: rtcondition.TypeSynced, Status: metav1.ConditionTrue, LastTransitionTime: metav1.Now(), Reason: "ReconcileSuccess",
	}))
	h, _ := latchedHandler(t, mg)
	h.logger = logging.NewNopLogger()
	res := getter.Resource{
		Kind: "Widget", CompareScope: scope, Identifiers: []string{"name"},
		VerbsDescription: []getter.VerbsDescription{{Action: "update", Method: "PUT", Path: "/things"}},
	}
	verbs, err := getter.DeclaredVerbsOf(res)
	require.NoError(t, err)
	h.SetDeclaredVerbs(verbs)
	info := &getter.Info{URL: srv.URL + "/spec.yaml", ServerURL: srv.URL, Resource: res}
	h.swaggerInfoGetter = stubGetter{info: info}

	doc, err := libopenapi.NewDocument([]byte(updateCarriedDoc))
	require.NoError(t, err)
	model, errs := doc.BuildV3Model()
	require.Empty(t, errs)
	cs := newClientSetWithClients(info, map[string]restclient.UnstructuredClientInterface{
		info.URL: &restclient.UnstructuredClient{DocScheme: model},
	})
	env := &carriedEditEnv{t: t, h: h, vendor: rec, info: info, cs: cs}
	// The create sent the whole spec: record it as applied, so the next change is an EDIT.
	h.recordAppliedSpec(context.Background(), env.cr(), nil, h.logger)
	require.Contains(t, env.cr().GetAnnotations(), annotationAppliedSpecDigest, "SETUP: no baseline recorded")
	return env
}

func (e *carriedEditEnv) cr() *unstructured.Unstructured {
	e.t.Helper()
	got, err := e.h.dynamicClient.Resource(widgetGVR).Namespace("default").Get(context.Background(), "w1", metav1.GetOptions{})
	require.NoError(e.t, err)
	return got
}

func (e *carriedEditEnv) edit(field, value string) {
	e.t.Helper()
	cr := e.cr()
	require.NoError(e.t, unstructured.SetNestedField(cr.Object, value, "spec", field))
	cr.SetGeneration(cr.GetGeneration() + 1)
	_, err := e.h.dynamicClient.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(e.t, err)
}

func (e *carriedEditEnv) update() {
	e.t.Helper()
	require.NoError(e.t, e.h.Update(context.Background(), e.cr()))
}

func (e *carriedEditEnv) ready() *metav1.Condition {
	for _, c := range unstructuredtools.GetConditions(e.cr()) {
		if c.Type == rtcondition.TypeReady {
			c := c
			return &c
		}
	}
	return nil
}

func baseSpec() map[string]interface{} {
	return map[string]interface{}{"name": "n", "adminPassword": "old", "retention": "30d"}
}

// THE CRITICAL CONTROL. An edit to a field the vendor never returns, under the default fullSpec, MUST still be
// written. Running Observe before Update would have stopped it: the comparison skips a key absent from the
// response, so the edit reads "up to date" and nothing would send it.
func TestAnEditToAWriteOnlyFieldTheUpdateCarriesIsStillWrittenUnderFullSpec(t *testing.T) {
	e := newCarriedEditEnv(t, compareScopeFullSpec, baseSpec())
	e.edit("adminPassword", "rotated")
	e.update()
	require.Equal(t, 1, e.vendor.count(), "the vendor must receive exactly one write")
	assert.Equal(t, "rotated", e.vendor.last()["adminPassword"], "and it must carry the edited value")
}

// SUBJECT. An edit to a field no update can carry produces no vendor write.
func TestAnEditToAFieldTheUpdateCannotCarryProducesNoVendorWrite(t *testing.T) {
	for _, scope := range []string{compareScopeFullSpec, compareScopeIdentifiersAndStatus} {
		t.Run(scope, func(t *testing.T) {
			e := newCarriedEditEnv(t, scope, baseSpec())
			before := e.cr().GetAnnotations()[annotationAppliedSpecDigest]
			e.edit("retention", "90d")
			e.update()
			assert.Equal(t, 0, e.vendor.count(), "SUBJECT: the vendor received a write with nothing of the edit in it")
			assert.Equal(t, before, e.cr().GetAnnotations()[annotationAppliedSpecDigest],
				"the digest must not be adopted for an edit that was not acted on, or it would stop being reported")
		})
	}
}

// CONTROL. An edit to an in-scope, carried field still writes exactly once, carrying the new value.
func TestAnEditToAnInScopeCarriedFieldStillWritesExactlyOnce(t *testing.T) {
	t.Attr("okf-feature", "drift-comparison")
	e := newCarriedEditEnv(t, compareScopeIdentifiersAndStatus, baseSpec())
	e.edit("name", "renamed")
	e.update()
	require.Equal(t, 1, e.vendor.count())
	assert.Equal(t, "renamed", e.vendor.last()["name"])
}

// CONTROL. Suppressing the write does not suppress the diagnosis: the Observe that follows reports the edit.
func TestTheSuppressedEditStillReachesSpecChangeOutsideCompareScope(t *testing.T) {
	e := newCarriedEditEnv(t, compareScopeIdentifiersAndStatus, baseSpec())
	e.edit("retention", "90d")
	e.update()
	require.Equal(t, 0, e.vendor.count(), "SETUP: the write must have been suppressed")
	_, err := e.h.finishObservation(context.Background(), e.cr(), e.cs, e.info, true, map[string]interface{}{"name": "n"}, "get", e.h.logger)
	require.NoError(t, err)
	ready := e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonSpecChangeOutsideCompareScope, ready.Reason, "message=%q", ready.Message)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Contains(t, ready.Message, "spec.retention")
}

// CONTROL. An Update queued by an Observe that found drift is not an edit: a drift signature on the object
// means the write must go ahead even when the only digest difference is a field the update cannot carry.
func TestADriftFollowUpIsNotSuppressedByAnUncarriedEdit(t *testing.T) {
	e := newCarriedEditEnv(t, compareScopeFullSpec, baseSpec())
	e.edit("retention", "90d")
	cr := e.cr()
	require.NoError(t, e.h.patchAnnotations(context.Background(), cr, map[string]interface{}{annotationDriftSignature: "gen=2;field=name"}))
	e.update()
	assert.Equal(t, 1, e.vendor.count(), "a drift-driven update must still be sent")
}

// CONTROL. No edit at all (no digest difference): the write is untouched, as it is for a resync-driven update.
func TestAnUpdateWithNoSpecEditIsStillSent(t *testing.T) {
	e := newCarriedEditEnv(t, compareScopeFullSpec, baseSpec())
	e.update()
	assert.Equal(t, 1, e.vendor.count())
}
