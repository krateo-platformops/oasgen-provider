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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// ISSUE 972, THE WIRING. Every other prune test calls announcePrune directly, so the one line in Update that
// calls it could be deleted with the suite staying green -- and issue 972's whole subject is the silence that
// line ends. This drives handler.Update itself against a real httptest vendor serving the real document.
//
// TWO assertions, kept apart on purpose so they fail differently:
//
//	SETUP   the vendor received a body from which the undeclared key was really removed. If this fails the
//	        fixture prunes nothing, and the event assertion below would be meaningless.
//	SUBJECT the prune Event was recorded by Update.
func TestUpdateAnnouncesThePruneItPerformed(t *testing.T) {
	var (
		mu   sync.Mutex
		sent map[string]interface{}
		puts int
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/spec.yaml"):
			_, _ = io.WriteString(w, strings.Replace(pruneDoc, "paths:", "servers:\n  - url: "+srv.URL+"\npaths:", 1))
		case r.Method == http.MethodPut && r.URL.Path == "/things":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			puts++
			_ = json.Unmarshal(b, &sent)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"name":"n"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mg := pruneMG(specLeavesOnly)
	carried, _, _ := unstructured.NestedMap(mg.Object, "spec", "config")
	require.Contains(t, carried, "junk", "SETUP: the CR must carry the undeclared key, or there is nothing to prune")
	h, _ := latchedHandler(t, mg)
	evs := h.eventRecorder.(*recordingEvents)
	h.logger = logging.NewNopLogger()
	h.swaggerInfoGetter = stubGetter{info: &getter.Info{
		URL:       srv.URL + "/spec.yaml",
		ServerURL: srv.URL,
		Resource: getter.Resource{
			Kind: "Widget",
			VerbsDescription: []getter.VerbsDescription{
				{Action: string(apiaction.Update), Method: "PUT", Path: "/things"},
			},
		},
	}}

	require.NoError(t, h.Update(context.Background(), mg))

	// SETUP CONTROL: the fixture really pruned. config.junk is undeclared and must be absent on the wire.
	mu.Lock()
	gotPuts, gotBody := puts, sent
	mu.Unlock()
	require.Equal(t, 1, gotPuts, "SETUP: the vendor must have received exactly one PUT, or nothing was sent to inspect")
	cfg, _ := gotBody["config"].(map[string]interface{})
	require.Equal(t, "k", cfg["keep"], "SETUP: the declared key must survive")
	require.NotContains(t, cfg, "junk",
		"SETUP: the fixture did not prune anything (config.junk reached the vendor), so the event assertion "+
			"below would be vacuous")

	// SUBJECT: Update announced it.
	var found bool
	for _, e := range evs.all() {
		if e.Reason == reasonUpdatePruned && strings.Contains(e.Message, "config.junk") {
			found = true
		}
	}
	assert.True(t, found, "SUBJECT: Update pruned config.junk but emitted no prune Event: the removal is "+
		"silent again (issue 972). events: %+v", evs.all())
}
