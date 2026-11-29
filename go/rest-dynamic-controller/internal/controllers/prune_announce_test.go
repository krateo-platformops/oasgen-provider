//go:build unit

package restResources

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/pb33f/libopenapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// ISSUE 972. The update prune announces what it removed, once per change in the removed set.
//
// Everything here drives the PRODUCTION path: a real libopenapi document, APICallBuilder deriving the real
// BodyShape, and the real BuildCallConfig producing the real RequestConfiguration the announcement reads. A
// hand-built PruneReport would assert that the announcer formats a list, not that the prune ever produces
// one.
const pruneDoc = `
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
                config:
                  type: object
                  properties:
                    keep: {type: string}
                webhook:
                  type: object
                  properties:
                    url: {type: string}
                items:
                  type: array
                  items:
                    type: object
                    properties:
                      id: {type: string}
      responses: {"200": {description: ok}}
`

func pruneCallInfo(t *testing.T) *builder.CallInfo {
	t.Helper()
	doc, err := libopenapi.NewDocument([]byte(pruneDoc))
	require.NoError(t, err)
	model, errs := doc.BuildV3Model()
	require.Empty(t, errs)
	cli := &restclient.UnstructuredClient{DocScheme: model}
	info := &getter.Info{Resource: getter.Resource{
		Kind: "Widget",
		VerbsDescription: []getter.VerbsDescription{
			{Action: string(apiaction.Update), Method: "PUT", Path: "/things"},
		},
	}}
	_, ci, err := builder.APICallBuilder(cli, info, apiaction.Update)
	require.NoError(t, err)
	require.NotNil(t, ci)
	// THE PREMISE: without a shape nothing is pruned and every arm below would pass vacuously.
	require.NotNil(t, ci.BodyShape, "the update verb must carry a BodyShape or the prune never runs")
	return ci
}

// pruneMG is a CR whose spec is `spec`, seeded in the fake cluster so the fingerprint annotation can
// actually be written and read back.
func pruneMG(spec map[string]interface{}) *unstructured.Unstructured {
	mg := driftMG(1, nil)
	mg.Object["spec"] = spec
	return mg
}

func confFor(t *testing.T, ci *builder.CallInfo, mg *unstructured.Unstructured) *restclient.RequestConfiguration {
	t.Helper()
	conf := builder.BuildCallConfig(context.Background(), ci, mg, nil, nil)
	require.NotNil(t, conf)
	return conf
}

var (
	// leavesOnly: config.junk is pruned; config.keep survives, so config is NOT emptied.
	specLeavesOnly = map[string]interface{}{
		"name":   "n",
		"config": map[string]interface{}{"keep": "k", "junk": "j"},
	}
	// emptiedParent: webhook carries two keys, the schema lists neither, so webhook goes out as {}.
	specEmptiedParent = map[string]interface{}{
		"name":    "n",
		"config":  map[string]interface{}{"keep": "k", "junk": "j"},
		"webhook": map[string]interface{}{"secret": "s", "token": "t"},
	}
)

func announceTo(t *testing.T, h *handler, mg *unstructured.Unstructured, conf *restclient.RequestConfiguration) bool {
	t.Helper()
	return h.announcePrune(context.Background(), mg, conf, logging.NewNopLogger())
}

func TestPruneIsAnnouncedOncePerDistinctRemovedSet(t *testing.T) {
	ci := pruneCallInfo(t)
	mg := pruneMG(specLeavesOnly)
	h, evs := latchedHandler(t, mg)

	require.True(t, announceTo(t, h, mg, confFor(t, ci, mg)),
		"the first reconcile that prunes something must announce it")
	require.Len(t, evs.all(), 1)

	// A second reconcile, a fresh build, the SAME removed set: silent.
	assert.False(t, announceTo(t, h, mg, confFor(t, ci, mg)),
		"the same removed set again must be silent: a kind that prunes on every update would otherwise "+
			"speak at every resync forever")
	assert.Len(t, evs.all(), 1, "no second event for an unchanged set")

	// A DIFFERENT set announces again.
	mg.Object["spec"] = map[string]interface{}{
		"name":   "n",
		"config": map[string]interface{}{"keep": "k", "junk": "j", "junk2": "j2"},
	}
	assert.True(t, announceTo(t, h, mg, confFor(t, ci, mg)), "a different removed set must announce again")
	assert.Len(t, evs.all(), 2)
}

func TestAnEmptiedParentReadsDifferentlyFromPrunedLeaves(t *testing.T) {
	ci := pruneCallInfo(t)

	leafMG := pruneMG(specLeavesOnly)
	hL, evL := latchedHandler(t, leafMG)
	leafConf := confFor(t, ci, leafMG)
	require.Empty(t, leafConf.Pruned.Emptied, "premise: config keeps `keep`, so nothing is emptied here")
	require.True(t, announceTo(t, hL, leafMG, leafConf))

	emptyMG := pruneMG(specEmptiedParent)
	hE, evE := latchedHandler(t, emptyMG)
	emptyConf := confFor(t, ci, emptyMG)
	require.Equal(t, []string{"webhook"}, emptyConf.Pruned.Emptied,
		"premise: exactly webhook is emptied; config still carries `keep` and must not be named")
	require.True(t, announceTo(t, hE, emptyMG, emptyConf))

	leaf, empty := evL.all()[0], evE.all()[0]

	assert.NotEqual(t, leaf.Reason, empty.Reason,
		"the REASON is the channel read alone, so the emptied-parent case must have its own")
	assert.Equal(t, "UpdateBodyObjectEmptied", string(empty.Reason))
	assert.Equal(t, "UpdateBodyPruned", string(leaf.Reason))

	// The emptied case names the PARENT, says it is sent as {}, and still lists the leaves.
	assert.Contains(t, empty.Message, "webhook sent as {}")
	assert.Contains(t, empty.Message, "webhook.secret")
	assert.Contains(t, empty.Message, "webhook.token")
	assert.NotContains(t, empty.Message, "config sent as {}", "config keeps a key and is not emptied")

	// The leaves-only case must NOT carry the emptied reading.
	assert.NotContains(t, leaf.Message, "{}")
	assert.NotContains(t, leaf.Message, "OBJECT SENT EMPTY")
	assert.Contains(t, leaf.Message, "config.junk")
}

func TestThePruneFingerprintIsStableAcrossArrayIndices(t *testing.T) {
	ci := pruneCallInfo(t)

	// The same logical set -- `items[].junk` -- removed from element 0 in one run and element 3 in another.
	oneElem := map[string]interface{}{
		"items": []interface{}{map[string]interface{}{"id": "a", "junk": "x"}},
	}
	fourElem := map[string]interface{}{
		"items": []interface{}{
			map[string]interface{}{"id": "a"},
			map[string]interface{}{"id": "b"},
			map[string]interface{}{"id": "c"},
			map[string]interface{}{"id": "d", "junk": "x"},
		},
	}
	mgA, mgB := pruneMG(oneElem), pruneMG(fourElem)
	confA, confB := confFor(t, ci, mgA), confFor(t, ci, mgB)
	require.Equal(t, []string{"items[].junk"}, confA.Pruned.Removed, "premise: indices are normalised")
	require.Equal(t, confA.Pruned.Removed, confB.Pruned.Removed)
	assert.Equal(t, pruneFingerprint(confA.Pruned), pruneFingerprint(confB.Pruned))

	h, evs := latchedHandler(t, mgA)
	require.True(t, announceTo(t, h, mgA, confA))
	assert.False(t, announceTo(t, h, mgA, confB),
		"the same logical set at a different index must NOT re-announce (issue 970: a signature built from "+
			"something that progresses resets itself)")
	assert.Len(t, evs.all(), 1)
}

func TestNothingPrunedIsSilentAndWritesNothing(t *testing.T) {
	ci := pruneCallInfo(t)
	mg := pruneMG(map[string]interface{}{"name": "n", "config": map[string]interface{}{"keep": "k"}})
	h, evs := latchedHandler(t, mg)
	conf := confFor(t, ci, mg)
	require.True(t, conf.Pruned.IsEmpty(), "premise: this CR prunes nothing")

	assert.False(t, announceTo(t, h, mg, conf))
	assert.Empty(t, evs.all())
	assert.NotContains(t, mg.GetAnnotations(), annotationPruneAnnounced)
}

func TestAPruneThatStopsIsAnnouncedAgainIfItReturns(t *testing.T) {
	ci := pruneCallInfo(t)
	mg := pruneMG(specLeavesOnly)
	h, evs := latchedHandler(t, mg)

	require.True(t, announceTo(t, h, mg, confFor(t, ci, mg)))
	require.Contains(t, mg.GetAnnotations(), annotationPruneAnnounced)

	// The author fixes the schema or the CR: nothing is pruned any more. The record must go.
	clean := pruneMG(map[string]interface{}{"name": "n"})
	clean.SetAnnotations(mg.GetAnnotations())
	assert.False(t, announceTo(t, h, mg, confFor(t, ci, clean)))
	assert.NotContains(t, mg.GetAnnotations(), annotationPruneAnnounced,
		"a prune that stops must clear the record, or the same set returning later is silent forever")

	assert.True(t, announceTo(t, h, mg, confFor(t, ci, mg)), "the set returned and must be announced again")
	assert.Len(t, evs.all(), 2)
}

// THE ANNOUNCEMENT MUST NOT CHANGE WHAT IS SENT. The body is serialised before and after the announcement
// and compared byte for byte, and ALSO against the body the prune alone produces (BodyShape.Prune, the
// pre-existing entry point, over the same assembled input), so "unchanged by the announcer" and "unchanged
// by the signature change" are separate facts. Neither comparison reads an announcement string.
func TestTheSentBodyIsByteIdenticalWithAndWithoutTheAnnouncement(t *testing.T) {
	ci := pruneCallInfo(t)
	mg := pruneMG(specEmptiedParent)
	h, evs := latchedHandler(t, mg)

	conf := confFor(t, ci, mg)
	before, err := json.Marshal(conf.Body)
	require.NoError(t, err)

	// Premise: the prune really did something to this body, or identity would be trivial.
	require.NotContains(t, string(before), "junk")
	require.Contains(t, string(before), `"webhook":{}`, "premise: the emptied parent is on the wire as {}")

	require.True(t, announceTo(t, h, mg, conf))
	require.Len(t, evs.all(), 1, "premise: the announcement fired, so this compares a body that was announced about")
	after, err := json.Marshal(conf.Body)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "announcing must not touch the body")

	// The pre-existing Prune over the same unpruned input yields the same bytes.
	unpruned := map[string]interface{}{
		"name":    "n",
		"config":  map[string]interface{}{"keep": "k", "junk": "j"},
		"webhook": map[string]interface{}{"secret": "s", "token": "t"},
	}
	legacy, err := json.Marshal(ci.BodyShape.Prune(unpruned))
	require.NoError(t, err)
	assert.Equal(t, string(legacy), string(before),
		"the report-returning walk must send exactly what the walk that returns only the body sends")
}

func TestTheEventNoteStaysUnderTheAPIServerLimitAndKeepsTheEmptiedSentence(t *testing.T) {
	var removed []string
	for i := 0; i < 300; i++ {
		removed = append(removed, fmt.Sprintf("config.some.deeply.nested.field%03d", i))
	}
	_, msg := pruneEventMessage(restclient.PruneReport{Removed: removed, Emptied: []string{"webhook"}})

	// 1024 is the longest Event note the API server accepts; it refuses a longer one WITHOUT retry (issue 967).
	assert.LessOrEqual(t, len(msg), 1024, "an over-long note is lost silently")
	assert.LessOrEqual(t, len(msg), pruneEventBudget+len(" (+9999 more, see the controller log). "),
		"the note must stay inside the budget it claims")
	assert.Contains(t, msg, "webhook sent as {}", "the emptied sentence is the one that must survive truncation")
	assert.Contains(t, msg, "more, see the controller log", "a truncated list must say so")
	assert.True(t, strings.Contains(msg, "300 field(s)"), "the count of what was removed is not truncated")
}
