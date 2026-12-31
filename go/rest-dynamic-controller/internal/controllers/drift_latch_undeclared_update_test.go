//go:build unit || integration

package restResources

import (
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// #1046. A kind that declares NO update verb reported Ready=True/UpdateNotDeclared, then after
// maxDriftRepeats drift checks flipped to Ready=False/DriftNotConverging and stayed there. The latch returns
// ResourceUpToDate=true, and that is the one input that stops the runtime writing UpdateNotDeclared, so the
// handler's DriftNotConverging stood alone. For a kind that cannot update by design, "not converging" is the
// permanent intended state, not a failure.
//
// THE FIX IS A SKIP, NOT A RELABEL: with no update declared the drift bookkeeping and the latch do not run at
// all (the latch exists to stop issuing futile updates; this kind issues none).
//
// These tests run the REAL handler.observeDrift -- the production bookkeeping and latch -- under the REAL
// unstructured-runtime controller, with the runtime resyncing every 100ms so that more than maxDriftRepeats
// observes happen in a couple of seconds. Observe is the only canned part: it reports the same drift every
// pass, which is the shape the consumer measured (a GET that differs on one field every time).
//
// THE CONTROL (the same drift, update declared, must still latch) is load-bearing: a skip that is
// accidentally unconditional passes the subject test and breaks every kind that CAN update.

// driftingProbe builds the real handler declared from verbsDescription, wired to write through the
// controller's own fake client, observing the same difference on every pass.
func driftingProbe(t *testing.T, actions ...string) *dvProbe {
	t.Helper()
	p := probeFor(t, drifted, true, actions...)
	res := notEqualAt([]string{"spec", "field1"}, "values differ")
	p.drift = &res
	p.resync = 100 * time.Millisecond
	p.wire = func(c *dynamicfake.FakeDynamicClient) {
		p.handler.dynamicClient = c
		p.handler.pluralizer = dvPluralizer{}
		p.handler.logger = logging.NewNopLogger()
		p.handler.eventRecorder = event.NewNopRecorder()
	}
	return p
}

// readyHistory records every Ready reason a poll of the CR ever saw, so "DriftNotConverging must never
// appear" is asserted over the whole run and not just its final state (a later pass could overwrite it).
type readyHistory struct {
	mu     sync.Mutex
	seen   map[string]bool
	status map[string]metav1.ConditionStatus
}

func (h *readyHistory) note(r *dvRun, t *testing.T) *metav1.Condition {
	c := condOf(r.cr(t), condition.TypeReady)
	if c != nil {
		h.mu.Lock()
		if h.seen == nil {
			h.seen = map[string]bool{}
			h.status = map[string]metav1.ConditionStatus{}
		}
		h.seen[c.Reason] = true
		h.status[c.Reason] = c.Status
		h.mu.Unlock()
	}
	return c
}

func (h *readyHistory) reasons() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for k := range h.seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// THE SUBJECT: no update verb, the same drift on every observe, well past the latch threshold.
func TestAKindDeclaringNoUpdateVerbStaysUpdateNotDeclaredPastTheDriftLatch(t *testing.T) {
	p := driftingProbe(t, "get", "create", "delete") // NO update
	var hist readyHistory
	run := runController(t, p, func(r *dvRun) bool {
		c := hist.note(r, t)
		// Past the latch threshold AND showing the runtime's outcome, so a pass that never got that far
		// fails as SETUP/SUBJECT below instead of passing vacuously.
		if c != nil && c.Reason == customcondition.ReasonDriftNotConverging {
			return true // the defect: settle so the assertion below names it, rather than timing out
		}
		return p.observed.Load() >= int32(maxDriftRepeats)+3 && c != nil && c.Reason == managementpolicy.ReasonUpdateNotDeclared
	}, 600*time.Millisecond)

	require.GreaterOrEqual(t, p.observed.Load(), int32(maxDriftRepeats)+1,
		"SETUP: fewer than %d+1 observes ran, so the latch threshold was never crossed and nothing below says anything",
		maxDriftRepeats)
	hist.note(run, t)

	assert.NotContains(t, hist.reasons(), customcondition.ReasonDriftNotConverging,
		"SUBJECT: Ready was DriftNotConverging at some point; a kind that cannot update must stay UpdateNotDeclared. reasons seen=%v",
		hist.reasons())
	// ASSERTED OVER THE HISTORY, NOT ONE FINAL READ. For a kind with no update verb TWO writers touch Ready
	// on every pass: the handler persists its own Ready=False/ResourceNotUpToDate (observeDrift reports the
	// drift honestly), then the runtime overwrites it with Ready=True/UpdateNotDeclared. A single read can
	// land between the two and see ResourceNotUpToDate, so asserting the final reason is a race, not a
	// contract. ResourceNotUpToDate appearing transiently is CORRECT; do not "fix" this back to one read.
	// The contract is that the runtime's verdict is reached, and that DriftNotConverging never appears.
	assert.Contains(t, hist.reasons(), managementpolicy.ReasonUpdateNotDeclared,
		"SUBJECT: Ready never reached UpdateNotDeclared; reasons seen=%v", hist.reasons())
	hist.mu.Lock()
	st := hist.status[managementpolicy.ReasonUpdateNotDeclared]
	hist.mu.Unlock()
	assert.Equal(t, metav1.ConditionTrue, st, "SUBJECT: UpdateNotDeclared is a healthy state")
	assert.Zero(t, p.updated.Load(), "SUBJECT: the verb gate must still keep Update from being called; unlatched drift must not cause a write loop")

	// THE BOOKKEEPING IS SKIPPED, not merely ignored: nothing was counted or persisted.
	ann := run.cr(t).GetAnnotations()
	assert.NotContains(t, ann, annotationDriftRepeats,
		"SUBJECT: the drift-repeat counter was written for a kind that cannot update; annotations=%v", ann)
	assert.NotContains(t, ann, annotationDriftSignature,
		"SUBJECT: the drift signature was written for a kind that cannot update; annotations=%v", ann)
}

// THE CONTROL, and the load-bearing one: the SAME drift on a kind that DOES declare update must still latch
// at maxDriftRepeats, report Ready=False/DriftNotConverging, and keep its bookkeeping. If the skip were
// unconditional the subject above would still pass; only this fails.
func TestControlTheSameDriftWithUpdateDeclaredStillLatchesAndReportsDriftNotConverging(t *testing.T) {
	t.Attr("okf-feature", "unfixable-drift")
	p := driftingProbe(t, "get", "create", "update", "delete")
	var hist readyHistory
	run := runController(t, p, func(r *dvRun) bool {
		c := hist.note(r, t)
		return c != nil && c.Reason == customcondition.ReasonDriftNotConverging
	}, 300*time.Millisecond)

	ready := condOf(run.cr(t), condition.TypeReady)
	require.NotNil(t, ready, "SETUP: no Ready condition at all; reasons seen=%v", hist.reasons())
	assert.Equal(t, customcondition.ReasonDriftNotConverging, ready.Reason,
		"CONTROL: the latch no longer fires for a kind that declares update; reasons seen=%v", hist.reasons())
	assert.Equal(t, metav1.ConditionFalse, ready.Status, "CONTROL: DriftNotConverging is not Ready")
	assert.Greater(t, p.updated.Load(), int32(0),
		"CONTROL: Update was never called, so this kind never exercised the update path the latch protects")
	assert.Less(t, p.updated.Load(), int32(maxDriftRepeats),
		"CONTROL: Update kept being called past the latch (updates=%d); the latch must stop them", p.updated.Load())

	// And the bookkeeping the subject asserts ABSENT is present here, so its absence there is a fact about
	// the skip and not about an instrument that cannot see annotations.
	ann := run.cr(t).GetAnnotations()
	assert.Contains(t, ann, annotationDriftRepeats, "CONTROL: a kind that can update counts its drift; annotations=%v", ann)
	assert.Contains(t, ann, annotationDriftSignature, "CONTROL: a kind that can update records the signature; annotations=%v", ann)
}

// The no-verb-information state (nil set) is NOT "declares no update": the runtime reports UpdateNotDeclared
// only when told the set, so the latch must still apply. Pins updateNotDeclared's nil arm.
func TestNoVerbInformationDoesNotSkipTheLatch(t *testing.T) {
	h := &handler{}
	assert.False(t, h.updateNotDeclared(), "nil declared set means no information; the latch stays")
	h.SetDeclaredVerbs([]managementpolicy.Verb{managementpolicy.Observe, managementpolicy.Create})
	assert.True(t, h.updateNotDeclared())
	h.SetDeclaredVerbs([]managementpolicy.Verb{managementpolicy.Observe, managementpolicy.Update})
	assert.False(t, h.updateNotDeclared())
}
