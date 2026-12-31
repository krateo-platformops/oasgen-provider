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
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// ISSUE 972, THE CONDITION. The update prune reports what it dropped on a condition of its own,
// UpdateBodyComplete, and never on Ready (see prune_announce.go for why). Production path throughout.

// pruneCallInfoWith builds the real CallInfo for pruneDoc with the given pruneUpdateBody setting
// (nil = field absent).
func pruneCallInfoWith(t *testing.T, prune *bool) *builder.CallInfo {
	t.Helper()
	doc, err := libopenapi.NewDocument([]byte(pruneDoc))
	require.NoError(t, err)
	model, errs := doc.BuildV3Model()
	require.Empty(t, errs)
	info := &getter.Info{Resource: getter.Resource{
		Kind:            "Widget",
		PruneUpdateBody: prune,
		VerbsDescription: []getter.VerbsDescription{
			{Action: string(apiaction.Update), Method: "PUT", Path: "/things"},
		},
	}}
	_, ci, err := builder.APICallBuilder(&restclient.UnstructuredClient{DocScheme: model}, info, apiaction.Update)
	require.NoError(t, err)
	require.NotNil(t, ci)
	return ci
}

func boolPtr(b bool) *bool { return &b }

func updateBodyCondition(t *testing.T, mg *unstructured.Unstructured) metav1.Condition {
	t.Helper()
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == customcondition.TypeUpdateBodyComplete {
			return c
		}
	}
	t.Fatalf("no %s condition on the CR; conditions: %+v", customcondition.TypeUpdateBodyComplete, unstructuredtools.GetConditions(mg))
	return metav1.Condition{}
}

func bodyConfig(t *testing.T, conf *restclient.RequestConfiguration) map[string]interface{} {
	t.Helper()
	body, ok := conf.Body.(map[string]interface{})
	require.True(t, ok, "SETUP: the update must build an object body, got %T", conf.Body)
	cfg, _ := body["config"].(map[string]interface{})
	require.NotNil(t, cfg, "SETUP: config must be in the body")
	return cfg
}

// BACKWARD COMPATIBILITY: an absent pruneUpdateBody prunes exactly as before the field existed. This arm
// asserts only on the body, so it is meaningful against the code that predates the field.
func TestAbsentPruneUpdateBodyStillPrunes(t *testing.T) {
	t.Attr("okf-feature", "update-body-pruning")
	ci := pruneCallInfoWith(t, nil)
	conf := confFor(t, ci, pruneMG(specLeavesOnly))
	cfg := bodyConfig(t, conf)
	assert.Equal(t, "k", cfg["keep"], "SETUP: the declared key survives")
	assert.NotContains(t, cfg, "junk", "absent pruneUpdateBody must prune, as it always did")
}

func TestConditionNamesThePrunedPathWithItsDenominator(t *testing.T) {
	t.Attr("okf-feature", "update-body-pruning")
	ci := pruneCallInfoWith(t, nil)
	mg := pruneMG(specLeavesOnly)
	h, _ := latchedHandler(t, mg)
	conf := confFor(t, ci, mg)
	require.Equal(t, []string{"config.junk"}, conf.Pruned.Removed, "SETUP: the fixture prunes exactly config.junk")

	announceTo(t, h, mg, conf)

	c := updateBodyCondition(t, mg)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, customcondition.ReasonUpdateBodyPruned, c.Reason)
	assert.Contains(t, c.Message, "config.junk", "the condition must NAME the dropped path")
	// name, config, config.keep, config.junk
	assert.Contains(t, c.Message, "1 of 4 request-body paths", "the denominator must be stated: N of M")
}

func TestConditionCleanStatesWhatWasInspected(t *testing.T) {
	ci := pruneCallInfoWith(t, nil)
	mg := pruneMG(map[string]interface{}{"name": "n", "config": map[string]interface{}{"keep": "k"}})
	h, _ := latchedHandler(t, mg)
	conf := confFor(t, ci, mg)
	require.Equal(t, 3, conf.Pruned.Inspected, "SETUP: three keys are inspected (name, config, config.keep)")

	announceTo(t, h, mg, conf)

	c := updateBodyCondition(t, mg)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Contains(t, c.Message, "0 of 3 request-body paths")
}

// A REPORTER THAT INSPECTED NOTHING MUST NOT REPORT CLEAN.
func TestConditionIsNeverCleanWhenNothingWasInspected(t *testing.T) {
	cond, ok := pruneConditionFor(restclient.PruneReport{Ran: true}, restclient.UnsendableReport{})
	require.True(t, ok)
	assert.NotEqual(t, metav1.ConditionTrue, cond.Status, "0 pruned of 0 inspected is not a clean result")
	assert.Equal(t, customcondition.ReasonUpdateBodyNothingInspected, cond.Reason)
	assert.Contains(t, cond.Message, "0 of 0")

	// and through the real builder: an empty spec assembles an empty body.
	ci := pruneCallInfoWith(t, nil)
	mg := pruneMG(map[string]interface{}{})
	h, _ := latchedHandler(t, mg)
	announceTo(t, h, mg, confFor(t, ci, mg))
	c := updateBodyCondition(t, mg)
	assert.NotEqual(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, customcondition.ReasonUpdateBodyNothingInspected, c.Reason)
}

func TestOptOutSendsTheFullBodyAndSaysThePruneIsOff(t *testing.T) {
	t.Attr("okf-feature", "update-body-pruning")
	ci := pruneCallInfoWith(t, boolPtr(false))
	mg := pruneMG(specLeavesOnly)
	h, _ := latchedHandler(t, mg)
	conf := confFor(t, ci, mg)

	assert.Equal(t, "j", bodyConfig(t, conf)["junk"], "pruneUpdateBody=false must send the FULL body")

	announceTo(t, h, mg, conf)
	c := updateBodyCondition(t, mg)
	assert.Equal(t, metav1.ConditionUnknown, c.Status)
	assert.Equal(t, customcondition.ReasonUpdateBodyPruneDisabled, c.Reason)
	assert.Contains(t, c.Message, "OFF")
}

func TestExplicitTrueBehavesLikeAbsent(t *testing.T) {
	ci := pruneCallInfoWith(t, boolPtr(true))
	assert.NotContains(t, bodyConfig(t, confFor(t, ci, pruneMG(specLeavesOnly))), "junk")
}

// THE REGRESSION THAT WOULD HOLD A COMPOSITION PARENT AT Creating: a prune must leave Ready alone, and the
// prune condition must not BE a Ready condition.
func TestPruneConditionNeverTouchesReady(t *testing.T) {
	for name, prune := range map[string]*bool{"pruning": nil, "opted-out": boolPtr(false)} {
		t.Run(name, func(t *testing.T) {
			mg := pruneMG(specLeavesOnly)
			require.NoError(t, unstructuredtools.SetConditions(mg, condition.Available()))
			readyBefore := readyOf(t, mg)
			h, _ := latchedHandler(t, mg)
			announceTo(t, h, mg, confFor(t, pruneCallInfoWith(t, prune), mg))

			assert.Equal(t, readyBefore, readyOf(t, mg), "a prune must not change Ready")
			assert.NotEqual(t, "Ready", updateBodyCondition(t, mg).Type, "the prune condition must not be Ready")
			assert.Equal(t, 2, countConditions(mg), "exactly Ready + UpdateBodyComplete")
		})
	}
}

func readyOf(t *testing.T, mg *unstructured.Unstructured) metav1.Condition {
	t.Helper()
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == "Ready" {
			return c
		}
	}
	t.Fatalf("no Ready condition")
	return metav1.Condition{}
}

func countConditions(mg *unstructured.Unstructured) int {
	return len(unstructuredtools.GetConditions(mg))
}

// The message follows the set: a changed pruned set must replace a stale message under the same
// status and reason.
func TestConditionMessageFollowsTheRemovedSet(t *testing.T) {
	ci := pruneCallInfoWith(t, nil)
	mg := pruneMG(specLeavesOnly)
	h, _ := latchedHandler(t, mg)
	announceTo(t, h, mg, confFor(t, ci, mg))
	require.Contains(t, updateBodyCondition(t, mg).Message, "config.junk")

	require.NoError(t, unstructured.SetNestedField(mg.Object, "j", "spec", "config", "other"))
	announceTo(t, h, mg, confFor(t, ci, mg))
	m := updateBodyCondition(t, mg).Message
	assert.Contains(t, m, "config.other")
	assert.Contains(t, m, "2 of 5")
}

// THE WIRING: handler.Update itself writes the condition, against a real vendor.
func TestUpdateWritesTheUpdateBodyCondition(t *testing.T) {
	for _, tc := range []struct {
		name       string
		prune      *bool
		wantJunk   bool
		wantStatus metav1.ConditionStatus
		wantText   string
	}{
		{"pruning", nil, false, metav1.ConditionFalse, "config.junk"},
		{"opted-out", boolPtr(false), true, metav1.ConditionUnknown, "OFF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu   sync.Mutex
				sent map[string]interface{}
			)
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/spec.yaml"):
					_, _ = io.WriteString(w, strings.Replace(pruneDoc, "paths:", "servers:\n  - url: "+srv.URL+"\npaths:", 1))
				case r.Method == http.MethodPut && r.URL.Path == "/things":
					b, _ := io.ReadAll(r.Body)
					mu.Lock()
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
			h, _ := latchedHandler(t, mg)
			h.logger = logging.NewNopLogger()
			h.swaggerInfoGetter = stubGetter{info: &getter.Info{
				URL: srv.URL + "/spec.yaml", ServerURL: srv.URL,
				Resource: getter.Resource{
					Kind: "Widget", PruneUpdateBody: tc.prune,
					VerbsDescription: []getter.VerbsDescription{{Action: string(apiaction.Update), Method: "PUT", Path: "/things"}},
				},
			}}
			require.NoError(t, h.Update(context.Background(), mg))

			mu.Lock()
			cfg, _ := sent["config"].(map[string]interface{})
			mu.Unlock()
			require.Equal(t, "k", cfg["keep"], "SETUP: the vendor received the body")
			_, hasJunk := cfg["junk"]
			require.Equal(t, tc.wantJunk, hasJunk, "SETUP: wire body matches the opt-out setting")

			c := updateBodyCondition(t, mg)
			assert.Equal(t, tc.wantStatus, c.Status)
			assert.Contains(t, c.Message, tc.wantText)
			assert.NotEqual(t, "Ready", c.Type)
		})
	}
}
