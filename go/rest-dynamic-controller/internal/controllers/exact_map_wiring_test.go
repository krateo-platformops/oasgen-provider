//go:build unit

package restResources

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

// ISSUE 1305, THE WIRING. The comparison package's own tests prove the exact-map arm works when a
// Comparer is handed the paths. They cannot see whether anything HANDS it those paths: a declaration
// that reached the Comparer but not restResources.go's single build site would be dead configuration,
// the document would accept it, and nothing would read it. That failure is invisible to build, to vet
// and to every test in the comparison package.
//
// So this drives the real handler.Observe against an httptest vendor, with the marker declared in the
// UPDATE verb's request body (which is where the derivation reads it) and the GET returning a map with
// one key the custom resource does not name.
//
// THE ARMS DIFFER IN ONE CHARACTER OF THE DOCUMENT -- whether `x-kubernetes-map-type: atomic` is
// present -- and nothing else. Same CR, same vendor body, same verbs. That is what makes the drift
// verdict evidence about the declaration rather than about the fixture.
func observeExactMap(t *testing.T, marked bool) (bool, bool) {
	t.Helper()
	var gets int32
	mapType := ""
	if marked {
		mapType = "                  x-kubernetes-map-type: atomic\n"
	}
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
                metadata:
                  type: object
`+mapType+`                  additionalProperties: {type: string}
      responses: {"200": {description: ok}}
  /w/{name}:
    get:
      parameters:
        - {name: name, in: path, required: true, schema: {type: string}}
      responses:
        "200": {description: ok, content: {application/json: {schema: {type: object, properties: {name: {type: string}, metadata: {type: object, additionalProperties: {type: string}}}}}}}
`)
		case "/w/n":
			atomic.AddInt32(&gets, 1)
			w.Header().Set("Content-Type", "application/json")
			// The remote holds `stray`, which the custom resource does not name.
			_, _ = io.WriteString(w, `{"name":"n","metadata":{"owner":"team-a","stray":"x"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer vendor.Close()

	k := scKind{actions: []string{"get", "update", "create", "delete"}, compareScope: compareScopeFullSpec,
		identifiers: []string{"name"}, getParam: "name"}
	e := newSCEnv(t, k, map[string]interface{}{
		"name":     "n",
		"metadata": map[string]interface{}{"owner": "team-a"},
	}, nil)
	info := &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: e.info.Resource}
	e.h.swaggerInfoGetter = stubGetter{info: info}
	e.h.logger = logging.NewNopLogger()

	obs, err := e.h.Observe(context.Background(), e.cr())
	require.NoError(t, err, "SETUP: the observe must complete; a returned error is not a verdict")
	require.Equal(t, int32(1), atomic.LoadInt32(&gets),
		"SETUP: the vendor served %d GETs, so this observe never read the remote map",
		atomic.LoadInt32(&gets))
	require.True(t, obs.ResourceExists,
		"SETUP: the observe did not find the resource, so its up-to-date verdict is not about the map")
	return obs.ResourceExists, obs.ResourceUpToDate
}

// SUBJECT: the declaration reaches the comparison through Observe's own derivation.
func TestObserveReadsTheExactMapDeclarationFromTheDocument(t *testing.T) {
	_, upToDate := observeExactMap(t, true)
	require.False(t, upToDate,
		"SUBJECT: the update verb's body declares metadata as an exactly-owned map and the remote holds a "+
			"key the custom resource does not name, but Observe reported up to date: the derivation at "+
			"restResources.go's single comparer build site is not wired (issue 1305)")
}

// CONTROL: the same CR and the same vendor body with the marker absent. Without this, a comparer that
// reported drift on any map with any remote key would satisfy the subject and break every kind whose
// vendor sets its own keys.
func TestObserveLeavesAnUndeclaredMapAlone(t *testing.T) {
	_, upToDate := observeExactMap(t, false)
	require.True(t, upToDate,
		"CONTROL: with no marker the extra remote key must stay invisible, as it has always been")
}
