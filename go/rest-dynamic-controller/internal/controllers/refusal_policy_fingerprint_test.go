//go:build unit || integration

package restResources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
)

// Issue 1115, part 2. A create refused by the host policy (CreateFailed) is lifted by changing the policy,
// which touches neither the CR nor its spec. The refusal is stamped with the digest of the policy that
// refused it; Observe reports ResourceExists:false ONCE when the current digest differs.
//
// THE FIXTURE REFUSES FOR REAL. The vendor is an httptest server on 127.0.0.1, which the policy always
// refuses at the dial (loopback), so the create is refused by the real policy no matter what the allowlist
// says. That makes the "policy changed" arm re-refuse, which is exactly what bounds the retry -- and it
// means the vendor mock counts ZERO hits throughout, asserted as the ground truth that nothing was sent.
//
// A tiny runtime simulator mirrors worker.go:1600 (unstructured-runtime v1.43.1): an observe reporting
// !ResourceExists with create not withheld dispatches CreateWithResult. The dispatch COUNT is read from the
// Warning events the create path emits, not from Observe's return value or the controller's own state.

type loopEnv struct {
	t       *testing.T
	a       *assumedEnv
	vendor  *atomic.Int64 // non-document requests that reached the vendor
	creates func() int    // create refusals, read from emitted events
}

func newLoopEnv(t *testing.T) *loopEnv {
	t.Helper()
	var hits atomic.Int64
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oas.yaml" {
			_, _ = w.Write([]byte(`
openapi: 3.0.3
info: {title: w, version: "1.0"}
servers: [{url: "http://` + r.Host + `"}]
paths:
  /{a}/{b}:
    put:
      parameters:
        - {name: a, in: path, required: true, schema: {type: string}}
        - {name: b, in: path, required: true, schema: {type: string}}
      responses: {"200": {description: ok}}
`))
			return
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(vendor.Close)

	a := newAssumedEnv(t, "noverb")
	// The create's path is "/{a}/{b}" with a=".." eating the base host and b naming the replacement: the
	// real policy refuses the relocated host (#379 channel 1), so the create is refused BEFORE it is sent.
	res := a.e.info.Resource
	res.VerbsDescription = append([]getter.VerbsDescription(nil), res.VerbsDescription...)
	for i := range res.VerbsDescription {
		if res.VerbsDescription[i].Action == "create" {
			res.VerbsDescription[i].Path = "/{a}/{b}"
		}
	}
	cr := a.e.cr()
	require.NoError(t, unstructured.SetNestedField(cr.Object, "..", "spec", "a"))
	require.NoError(t, unstructured.SetNestedField(cr.Object, "evil.example.net", "spec", "b"))
	_, uerr := a.e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(t, uerr)
	info := &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: res}
	a.e.h.swaggerInfoGetter = stubGetter{info: info}
	a.e.h.logger = logging.NewNopLogger()
	a.e.info = info
	a.e.h.eventRecorder = a.e.events

	l := &loopEnv{t: t, a: a, vendor: &hits}
	l.creates = func() int {
		n := 0
		for _, ev := range a.e.events.all() {
			if ev.Type == event.TypeWarning && strings.Contains(ev.Message, "refused before it was sent") {
				n++
			}
		}
		return n
	}
	return l
}

// unstamped removes the runtime's external-create-succeeded stamp, the state a refused create leaves
// (the runtime stamps nothing for Requested:false), so the noverb Observe path reports not-exists.
func (l *loopEnv) unstamped() {
	l.t.Helper()
	cr := l.a.e.cr()
	ann := cr.GetAnnotations()
	delete(ann, "krateo.io/external-create-succeeded")
	cr.SetAnnotations(ann)
	_, err := l.a.e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(l.t, err)
}

// markRefused is what the runtime does after a refused create: close the pending marker.
func (l *loopEnv) markRefused() {
	l.t.Helper()
	cr := l.a.e.cr()
	meta.SetExternalCreatePending(cr, time.Now())
	meta.SetExternalCreateNotRequested(cr, time.Now())
	_, err := l.a.e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(l.t, err)
}

// pass is one reconcile as the runtime drives it: observe, and create when observe says it does not exist.
func (l *loopEnv) pass() (exists bool) {
	l.t.Helper()
	obs, err := l.a.e.h.Observe(context.Background(), l.a.e.cr())
	require.NoError(l.t, err)
	if !obs.ResourceExists {
		_, cerr := l.a.e.h.CreateWithResult(context.Background(), l.a.e.cr())
		require.NoError(l.t, cerr)
		l.markRefused()
	}
	return obs.ResourceExists
}

func (l *loopEnv) policy(allow ...string) {
	l.a.e.h.hostPolicyCfg = hostpolicy.Config{Allowlist: allow}
}

func (l *loopEnv) stamp() string { return l.a.e.cr().GetAnnotations()[annotationRefusedPolicyDigest] }

// SETUP GUARD + REPRODUCTION. The first pass must really be refused by the real policy and stamped.
func (l *loopEnv) firstRefusal() {
	l.t.Helper()
	l.unstamped()
	require.False(l.t, l.pass(), "SETUP: an unstamped noverb kind must report not-exists so create is dispatched")
	require.Equal(l.t, 1, l.creates(), "SETUP: the create must have been refused by the real policy")
	require.Equal(l.t, customcondition.ReasonCreateFailed, l.a.e.ready().Reason, "SETUP: CreateFailed recorded")
	require.NotEmpty(l.t, l.stamp(), "SUBJECT: the refusal must be stamped with the refusing policy's digest")
}

func TestAChangedPolicyRedispatchesARefusedCreateAndTheNewRefusalIsBounded(t *testing.T) {
	l := newLoopEnv(t)
	l.firstRefusal()
	first := l.stamp()

	// Same policy: the refusal stands, no create is dispatched. THE NO-LOOP ARM.
	for i := 0; i < 3; i++ {
		assert.True(t, l.pass(), "same digest must keep ResourceExists:true (pass %d)", i)
	}
	assert.Equal(t, 1, l.creates(), "NO-LOOP: an unchanged policy must not re-dispatch create")
	assert.Equal(t, customcondition.ReasonCreateFailed, l.a.e.ready().Reason, "the refusal must be kept")

	// The operator changes the allowlist and restarts: REPRODUCTION. Create is re-dispatched ONCE.
	l.policy("other.example.com")
	assert.False(t, l.pass(), "SUBJECT: a changed policy must report not-exists so create is re-dispatched")
	assert.Equal(t, 2, l.creates(), "the create must have been re-dispatched (and re-refused: loopback)")
	assert.NotEqual(t, first, l.stamp(), "the re-refusal must re-stamp the NEW policy digest")

	// ...and it is bounded: the same (new) policy no longer flips.
	for i := 0; i < 3; i++ {
		assert.True(t, l.pass(), "after the re-stamp the digests agree (pass %d)", i)
	}
	assert.Equal(t, 2, l.creates(), "NO-LOOP: exactly one re-dispatch per policy change")
	assert.Equal(t, int64(0), l.vendor.Load(), "GROUND TRUTH: nothing ever reached the vendor")
}

// A refusal with no stamp (recorded by a controller predating this) is kept, never retried.
func TestARefusalWithNoStampIsNotRetried(t *testing.T) {
	l := newLoopEnv(t)
	l.firstRefusal()
	cr := l.a.e.cr()
	ann := cr.GetAnnotations()
	delete(ann, annotationRefusedPolicyDigest)
	cr.SetAnnotations(ann)
	_, err := l.a.e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(t, err)

	l.policy("other.example.com")
	assert.True(t, l.pass())
	assert.Equal(t, 1, l.creates())
}

// NO-REGRESSION: a healthy create-only kind with no refusal is unchanged, whatever the policy does.
func TestAHealthyCreateOnlyKindIsUnaffectedByAPolicyChange(t *testing.T) {
	l := newLoopEnv(t) // newAssumedEnv leaves external-create-succeeded stamped: a healthy kind
	assert.True(t, l.pass())
	l.policy("other.example.com")
	assert.True(t, l.pass(), "no refusal recorded: existence must still be reported true")
	assert.Equal(t, 0, l.creates())
	assert.Equal(t, customcondition.ReasonAssumedUpToDate, l.a.e.ready().Reason)
	assert.Equal(t, int64(0), l.vendor.Load())
}

// AuthorizationDenied stays unclearable BY DESIGN: a server-side role grant lifts a 403 with no input this
// controller can observe, so there is nothing to key on. Even a stamp and a changed policy do not flip it.
func TestAnAuthorizationDeniedRefusalStaysUnclearable(t *testing.T) {
	l := newLoopEnv(t)
	l.unstamped()
	l.markRefused()
	res := l.a.e.h.createAuthorizationDeniedResult(l.a.e.cr(), "create", assert.AnError, l.a.e.h.logger)
	persistReady(t, l.a, res.Conditions[0])
	require.Equal(t, customcondition.ReasonAuthorizationDenied, l.a.e.ready().Reason, "SETUP")
	cr := l.a.e.cr()
	l.a.e.h.recordRefusedPolicy(context.Background(), cr, "stale-digest", l.a.e.h.logger)
	require.Equal(t, "stale-digest", l.stamp(), "SETUP: a differing stamp is present, so only the reason can hold it back")

	l.policy("other.example.com")
	assert.True(t, l.pass(), "a 403 must not be re-driven by a policy change")
	assert.Equal(t, 0, l.creates())
	assert.Equal(t, customcondition.ReasonAuthorizationDenied, l.a.e.ready().Reason)
}

// The re-drive must also fire when the operator ALSO edited the spec: on a kind with no update verb the
// refusal outranks the spec-change condition (issue 1115), so the digest check is reached.
func TestAChangedPolicyStillRedispatchesWhenTheSpecWasAlsoEdited(t *testing.T) {
	l := newLoopEnv(t)
	l.firstRefusal()
	// SETUP: one steady pass first, so the baseline digest is recorded BEFORE the edit; otherwise the edit
	// is adopted as the baseline and no spec-change condition exists to outrank (the test would be vacuous).
	require.True(t, l.pass(), "SETUP: the refusal stands on an unchanged policy")
	l.a.e.edit("retention", "90d", 2)

	l.policy("other.example.com")
	assert.False(t, l.pass(), "SUBJECT: a changed policy must re-dispatch even with a pending spec edit")
	assert.Equal(t, 2, l.creates())
}
