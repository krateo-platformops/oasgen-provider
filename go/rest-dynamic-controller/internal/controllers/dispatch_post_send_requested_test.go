//go:build unit || integration

package restResources

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

// Issue 1208. A dispatch whose request WENT OUT has three post-send outcomes, and every one of them must
// report Requested:true: the runtime's worker (v1.43.1, worker.go:1806) treats `!created.Requested` as a
// create failure, skips the existence-confirm gate and retries directly -- re-invoking a dispatch that is
// not idempotent. One of the three (the Creating condition failing to be set) returned CreateResult{}.
//
// The arms differ in exactly one variable each:
//
//	arm 1  the dispatch lands, SetConditions fails                  -> Requested:true  (the bug)
//	arm 2  the dispatch lands, SetConditions ok, UpdateStatus fails -> Requested:true  (twin control)
//	arm 3  the dispatch never goes out (no correlation token)       -> Requested:false (negative control)
//
// The vendor mock counts the dispatch POSTs, so "went out" and "did not go out" are read from the server
// and not from the controller's own return value.

func newDispatchPostSendEnv(t *testing.T, storedStatus interface{}, token string, failStatusWrite bool) (*handler, *atomic.Int64, *unstructured.Unstructured) {
	t.Helper()
	var posts atomic.Int64
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oas.yaml" {
			_, _ = w.Write([]byte(`
openapi: 3.0.3
info: {title: w, version: "1.0"}
servers: [{url: "http://` + r.Host + `"}]
paths:
  /fire:
    post:
      requestBody:
        content:
          application/json:
            schema: {type: object, properties: {token: {type: string}}}
      responses: {"204": {description: none}}
  /runs:
    get:
      responses: {"200": {description: ok}}
`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/fire" {
			posts.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(vendor.Close)

	mg := driftMG(1, nil)
	spec := map[string]interface{}{}
	if token != "" {
		spec["token"] = token
	}
	require.NoError(t, unstructured.SetNestedMap(mg.Object, spec, "spec"))
	// What the runtime hands Create is the object it read (clean status). createDispatch's annotation patch
	// rebinds mg to the STORED copy afterwards, so a status that cannot take a condition is stored, and is
	// only reached AFTER the send -- the pre-send request build reads the clean copy and succeeds.
	stored := mg.DeepCopy()
	if storedStatus != nil {
		stored.Object["status"] = storedStatus
	}
	h, dyn := driftHandler(t, stored)
	h.eventRecorder = &recordingEvents{}
	h.logger = logging.NewNopLogger()
	if failStatusWrite {
		dyn.PrependReactor("update", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if a.GetSubresource() == "status" {
				return true, nil, errors.New("status write refused")
			}
			return false, nil, nil
		})
	}

	res := getter.Resource{VerbsDescription: []getter.VerbsDescription{{
		Action: "dispatch", Method: "POST", Path: "/fire",
		Correlation: &getter.Correlation{
			FromSpec: "token",
			EchoedAt: "token",
			Observe:  getter.CorrelationObserve{Method: "GET", Path: "/runs"},
		},
	}}}
	h.swaggerInfoGetter = stubGetter{info: &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: res}}
	return h, &posts, mg
}

func TestDispatchPostSendOutcomesAllReportRequested(t *testing.T) {
	t.Run("arm 1: the dispatch landed and the Creating condition could not be set", func(t *testing.T) {
		h, posts, mg := newDispatchPostSendEnv(t, "not-a-map", "tok-1", false)

		res, _ := h.CreateWithResult(context.Background(), mg)

		require.EqualValues(t, 1, posts.Load(), "SETUP: the vendor must have received the dispatch, "+
			"or this arm is not post-send")
		assert.True(t, res.Requested,
			"a dispatch that reached the vendor must be Requested:true. Requested:false makes the runtime "+
				"skip the existence-confirm gate and retry directly, re-invoking a non-idempotent action (#1208)")
	})

	t.Run("arm 2 (twin control): the dispatch landed, the condition was set, the status write failed", func(t *testing.T) {
		h, posts, mg := newDispatchPostSendEnv(t, nil, "tok-2", true)

		res, _ := h.CreateWithResult(context.Background(), mg)

		require.EqualValues(t, 1, posts.Load(), "SETUP: the vendor must have received the dispatch")
		assert.True(t, res.Requested, "the status-write failure after a landed dispatch is Requested:true")
	})

	t.Run("arm 3 (negative control): nothing went out", func(t *testing.T) {
		h, posts, mg := newDispatchPostSendEnv(t, "not-a-map", "", false)

		res, err := h.CreateWithResult(context.Background(), mg)

		require.Error(t, err, "SETUP: a missing correlation token must refuse the dispatch")
		require.EqualValues(t, 0, posts.Load(), "the vendor must have received nothing: this arm is PRE-send")
		assert.False(t, res.Requested, "a dispatch that never went out must stay Requested:false")
	})
}
