package restResources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// recoverDeleteIdentifier re-derives an unresolved identifier through findby, and the controller then
// DELETES by what it wrote. So an ambiguous findby must be refused here, not resolved to one of the
// candidates: adopting item 1 of two is a delete authorisation over an object the CR may not own
// (issue 994). The refusal itself is findItemInList's `matched > 1`; it had a test on the observe path
// and none on this one.
//
// THE CLIENT IS REAL. A mock FindBy would pass whatever the matcher does, so it would assert the mock.
// The seam used is the one the package already has, newClientSetWithClients' map shape: a real
// restclient.BuildClient over an OAS document served by httptest, aimed at a vendor httptest server.
// recoverDeleteIdentifier dials with a bare &http.Client{}, which is why the vendor is a real listener
// rather than a fake transport. No production code is changed.

const recoveryDoc = `openapi: 3.0.0
info:
  title: things
  version: "1.0"
servers:
  - url: VENDOR_URL
paths:
  /things:
    get:
      operationId: listThings
      responses:
        "200":
          description: ok
  /things/{id}:
    get:
      operationId: getThing
      parameters:
        - name: id
          in: path
          required: true
          schema:
            type: string
      responses:
        "200":
          description: ok
    delete:
      operationId: deleteThing
      parameters:
        - name: id
          in: path
          required: true
          schema:
            type: string
      responses:
        "204":
          description: gone
`

// recoveryFixture serves the OAS document and a vendor list endpoint returning listBody, and returns a
// configured clientSet plus a CR whose create is recorded as succeeded and whose {id} is unresolved.
func recoveryFixture(t *testing.T, listBody string) (*clientSet, *getter.Info, *unstructured.Unstructured) {
	t.Helper()
	var doc string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oas.yaml":
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = w.Write([]byte(doc))
		case "/things":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(listBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	doc = strings.ReplaceAll(recoveryDoc, "VENDOR_URL", srv.URL)

	info := &getter.Info{
		URL: srv.URL + "/oas.yaml",
		Resource: getter.Resource{
			Identifiers:            []string{"name"},
			AdditionalStatusFields: []string{"id"},
			VerbsDescription: []getter.VerbsDescription{
				{Action: "get", Method: "GET", Path: "/things/{id}"},
				{Action: "delete", Method: "DELETE", Path: "/things/{id}"},
				{Action: "findby", Method: "GET", Path: "/things"},
			},
		},
	}

	cr := crWithCreateMarkers(time.Now().Add(-time.Minute), time.Now().Add(-30*time.Second), time.Time{})
	cr.SetKind("Thing")
	require.NoError(t, unstructured.SetNestedField(cr.Object, "alpha", "spec", "name"))
	require.Equal(t, createSucceeded, classifyCreateOutcome(cr), "fixture must be on the createSucceeded branch")

	kube := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	cli, err := restclient.BuildClient(context.Background(), kube, info.URL, "", hostpolicy.Config{})
	require.NoError(t, err)
	cs := &clientSet{
		info: info, mg: cr, logger: logging.NewNopLogger(),
		byPath: map[string]restclient.UnstructuredClientInterface{info.URL: cli},
	}
	cs.configure(cli)
	return cs, info, cr
}

func TestRecoverDeleteIdentifierRefusesAnAmbiguousFindByMatch(t *testing.T) {
	cs, info, cr := recoveryFixture(t, `[{"name":"alpha","id":"id-1"},{"name":"alpha","id":"id-2"},{"name":"beta","id":"id-3"}]`)

	ok, err := (&handler{}).recoverDeleteIdentifier(context.Background(), cs, info, cr, logging.NewNopLogger())

	require.Error(t, err, "two items match the declared identifiers: recovery must refuse, not pick one")
	assert.False(t, ok)
	assert.Contains(t, err.Error(), "findby matched 2 or more items",
		"the refusal must carry the match count, so the Event names why")
	assert.Contains(t, err.Error(), "exactly one is required")
	assert.Contains(t, err.Error(), "would adopt and later delete one the resource does not own", "the load-bearing reasoning stays pinned")
	assert.Contains(t, err.Error(), "an earlier version could not match this kind at all", "the upgrade cause")
	assert.Contains(t, err.Error(), "delete all but the intended one", "the remedy")

	_, found, _ := unstructured.NestedFieldNoCopy(cr.Object, "status")
	assert.False(t, found, "an ambiguous match must write NO identifier or status field: the delete would act on it")
}

// The pairing that makes the refusal above readable: the same fixture with exactly one match succeeds, so
// the test distinguishes "refuses ambiguity" from "refuses everything".
func TestRecoverDeleteIdentifierSucceedsOnASingleFindByMatch(t *testing.T) {
	cs, info, cr := recoveryFixture(t, `[{"name":"alpha","id":"id-1"},{"name":"beta","id":"id-3"}]`)

	ok, err := (&handler{}).recoverDeleteIdentifier(context.Background(), cs, info, cr, logging.NewNopLogger())

	require.NoError(t, err)
	assert.True(t, ok)
	id, _, _ := unstructured.NestedString(cr.Object, "status", "id")
	assert.Equal(t, "id-1", id, "the one matching item's id is what the delete will address")
	name, _, _ := unstructured.NestedString(cr.Object, "status", "name")
	assert.Equal(t, "alpha", name)
}
