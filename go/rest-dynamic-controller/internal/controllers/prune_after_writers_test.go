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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// ISSUE 1152. The prune report was taken BEFORE the explicit field-mapping writers, which run after the prune
// and write unconditionally, so UpdateBodyPathsPruned named a path that WAS on the wire. The verdict now
// belongs to the assembled body (builder step 7), after every writer.
//
// Every arm drives handler.Update against an httptest vendor that records the PUT it receives, so the arms
// differ in what REACHES THE WIRE and not only in what the report says.

// specWithSecret carries config.secret, which pruneDoc's update schema does not list. Inspected keys:
// name, config, config.keep, config.secret = 4.
var specWithSecret = map[string]interface{}{
	"name":   "n",
	"config": map[string]interface{}{"keep": "k", "secret": "s3cret"},
}

// updateOverTheWire runs the real Update and returns the body the vendor received and the CR after Update.
func updateOverTheWire(t *testing.T, spec map[string]interface{}, mappings []getter.FieldMappingItem) (map[string]interface{}, *unstructured.Unstructured) {
	t.Helper()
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

	mg := pruneMG(spec)
	h, _ := latchedHandler(t, mg)
	h.logger = logging.NewNopLogger()
	h.swaggerInfoGetter = stubGetter{info: &getter.Info{
		URL:       srv.URL + "/spec.yaml",
		ServerURL: srv.URL,
		Resource: getter.Resource{
			Kind: "Widget",
			VerbsDescription: []getter.VerbsDescription{
				{Action: string(apiaction.Update), Method: "PUT", Path: "/things", FieldMapping: mappings},
			},
		},
	}}
	require.NoError(t, h.Update(context.Background(), mg))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, puts, "SETUP: the vendor must have received exactly one PUT")
	return sent, mg
}

var mapSecretIn = []getter.FieldMappingItem{{InCustomResource: "spec.config.secret", InBody: "config.secret"}}

// THE REPORTED SHAPE. config.secret is absent from the update schema and an explicit inBody writes it back.
func TestPruneReportDoesNotNameAPathAnExplicitMappingWroteBack(t *testing.T) {
	wire, mg := updateOverTheWire(t, specWithSecret, mapSecretIn)

	cfg, _ := wire["config"].(map[string]interface{})
	require.Equal(t, "s3cret", cfg["secret"], "SETUP: the path really reached the vendor")

	c := updateBodyCondition(t, mg)
	assert.Equal(t, metav1.ConditionTrue, c.Status, "a path that was sent must not be reported as pruned: %s", c.Message)
	assert.Equal(t, customcondition.ReasonUpdateBodyComplete, c.Reason)
	assert.Contains(t, c.Message, "0 of 4 request-body paths")

	// And against the assembled body itself, not the map the prune returned.
	ci := pruneCallInfoWith(t, nil)
	ci.FieldMapping = mapSecretIn
	conf := confFor(t, ci, mg)
	assert.Equal(t, "s3cret", bodyConfig(t, conf)["secret"], "SETUP: the assembled body carries the path")
	assert.Empty(t, conf.Pruned.Removed, "the report must agree with the assembled body")
}

// INVERSE ARM: pruned and NOT written back is still reported. Without this arm, a fix that empties Removed
// is indistinguishable from deleting the feature.
func TestPruneReportStillNamesAPathNothingWroteBack(t *testing.T) {
	wire, mg := updateOverTheWire(t, specWithSecret, nil)

	cfg, _ := wire["config"].(map[string]interface{})
	require.NotContains(t, cfg, "secret", "SETUP: the path really did not reach the vendor")

	c := updateBodyCondition(t, mg)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, customcondition.ReasonUpdateBodyPruned, c.Reason)
	assert.Contains(t, c.Message, "1 of 4 request-body paths")
	assert.Contains(t, c.Message, "config.secret")
}

// CONTROL: an ordinary kind with a genuinely pruned path and no mapping reports N of M exactly as before.
func TestPruneControlOrdinaryKindReportsNOfM(t *testing.T) {
	ci := pruneCallInfoWith(t, nil)
	mg := pruneMG(specLeavesOnly)
	conf := confFor(t, ci, mg)
	assert.Equal(t, []string{"config.junk"}, conf.Pruned.Removed)
	h, _ := latchedHandler(t, mg)
	announceTo(t, h, mg, conf)
	c := updateBodyCondition(t, mg)
	assert.Equal(t, customcondition.ReasonUpdateBodyPruned, c.Reason)
	assert.True(t, strings.HasPrefix(c.Message,
		"1 of 4 request-body paths were pruned from the last update because the update schema does not list them: config.junk"), c.Message)
}

// The remedy must not tell an author to add a field they excluded on purpose.
func TestPruneMessageDoesNotInstructAddingTheField(t *testing.T) {
	msg := customcondition.UpdateBodyPruned([]string{"config.secret"}, nil, 4).Message
	assert.NotContains(t, msg, "Add them to the update schema")
	assert.Contains(t, msg, "They were not sent")
	assert.Contains(t, msg, "deliberate")
}

// THE DISABLED ARM WITH A SHAPE PRESENT. The two were sequential ifs and the walk's report overwrote Disabled.
func TestPruneDisabledWinsEvenWhenABodyShapeIsPresent(t *testing.T) {
	ci := pruneCallInfoWith(t, nil)
	require.NotNil(t, ci.BodyShape, "SETUP: a shape is present")
	ci.PruneDisabled = true
	mg := pruneMG(specLeavesOnly)
	conf := confFor(t, ci, mg)
	assert.True(t, conf.Pruned.Disabled)
	assert.Equal(t, "j", bodyConfig(t, conf)["junk"], "disabled means the body is sent whole")

	h, _ := latchedHandler(t, mg)
	announceTo(t, h, mg, conf)
	c := updateBodyCondition(t, mg)
	assert.Equal(t, customcondition.ReasonUpdateBodyPruneDisabled, c.Reason)
}
