//go:build unit

package restResources

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

// THE OTHER HALF OF THE CALL SITE (issue 1314): Observe is where the agreement is learnt, and the decision
// tests cannot see whether anything learns it. A fieldsToOmit that is never fed would leave the feature
// permanently inert -- every field "not agreed", every update carrying everything, and no test, build or vet
// the wiser. These arms drive the real handler.Observe and read the annotation it persisted.
//
// THE VENDOR DISAGREES ON EXACTLY ONE OF THE TWO DECLARED FIELDS, so one assertion separates four things at
// once: that Observe computes the set, that it records it, that agreement is asked per field, and that a
// differing field is excluded.
func observeAgreement(t *testing.T, declared []string) (string, bool) {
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
  /w:
    put:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
                size: {type: string}
      responses: {"200": {description: ok}}
  /w/{name}:
    get:
      parameters:
        - {name: name, in: path, required: true, schema: {type: string}}
      responses:
        "200": {description: ok, content: {application/json: {schema: {type: object, properties: {name: {type: string}, size: {type: string}}}}}}
`)
		case "/w/n":
			atomic.AddInt32(&gets, 1)
			w.Header().Set("Content-Type", "application/json")
			// `name` matches the spec; `size` does not. Both are declared.
			_, _ = io.WriteString(w, `{"name":"n","size":"large"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer vendor.Close()

	k := scKind{actions: []string{"get", "update", "create", "delete"}, compareScope: compareScopeFullSpec,
		identifiers: []string{"name"}, getParam: "name", updateBody: []string{"name", "size"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "size": "small"}, nil)

	res := e.info.Resource
	for i := range res.VerbsDescription {
		if strings.EqualFold(res.VerbsDescription[i].Action, "update") {
			res.VerbsDescription[i].OmitUnchanged = declared
		}
	}
	e.h.swaggerInfoGetter = stubGetter{info: &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: res}}
	e.h.logger = logging.NewNopLogger()

	obs, err := e.h.Observe(context.Background(), e.cr())
	require.NoError(t, err, "SETUP: the observe must complete; a returned error is not a verdict")
	require.Equal(t, int32(1), atomic.LoadInt32(&gets),
		"SETUP: the vendor served %d GETs, so this observe never read the remote body",
		atomic.LoadInt32(&gets))
	require.True(t, obs.ResourceExists,
		"SETUP: the observe did not find the resource, so nothing was compared")

	got := persisted(t, e.h, e.cr())
	raw, found := got.GetAnnotations()[annotationUpdateAgreedFields]
	return raw, found
}

// SUBJECT: Observe records the field the vendor agrees with, and only that one.
func TestObserveRecordsWhichDeclaredFieldsTheVendorAgreesWith(t *testing.T) {
	raw, found := observeAgreement(t, []string{"name", "size"})
	require.True(t, found, "Observe recorded no agreement at all, so the feature is inert however correct the decision is")

	var agreed []string
	require.NoError(t, json.Unmarshal([]byte(raw), &agreed))
	require.Equal(t, []string{"name"}, agreed,
		"`name` matches the vendor and `size` does not: agreement is per field, not per resource")
}

// THE NO-COST CONTROL: a verb that declares nothing has nothing recorded, so a resource that does not use
// the feature pays no annotation write on its observe path. This arm fails if the recording is made
// unconditional, which is the easy way to write it and the one that costs every kind a write per reconcile.
func TestAVerbThatDeclaresNoOmitUnchangedRecordsNothing(t *testing.T) {
	raw, found := observeAgreement(t, nil)
	require.False(t, found, "nothing was declared, so nothing should have been written; got %q", raw)
}
