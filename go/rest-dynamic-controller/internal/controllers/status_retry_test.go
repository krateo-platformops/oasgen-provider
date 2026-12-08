//go:build unit

package restResources

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	runtimecondition "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// WHICH FAKE, AND WHY A REACTOR. Every test in this package drives client-go's DYNAMIC fake
// (observeAuthzHandler). That fake's tracker stores whatever it is given and does not compare
// resourceVersion, so it can never produce a 409 by itself -- unlike controller-runtime's fake, which
// bumps resourceVersion on a no-op Update and checks it on the next. TestDynamicFakeNeverConflictsOnItsOwn
// proves that here instead of asserting it in a comment, because the whole file rests on it: without a
// reactor, "the retry worked" and "no conflict ever happened" produce identical output.
//
// The conflict is therefore injected by a reactor on the status subresource, which also records every
// attempt (and the resourceVersion it carried), and simulates the concurrent writer whose write caused the
// conflict by landing a NEWER object in the tracker first.

const concurrentManaged = int64(57)

// retryHarness wires a handler to a dynamic fake seeded with a stale object, and counts what the retry does.
type retryHarness struct {
	h        *handler
	dyn      *fake.FakeDynamicClient
	attempts []string // resourceVersion carried by each status write the apiserver saw
	gets     int      // refetches
	// genAfter maps the 1-based number of a conflicting write to the metadata.generation the concurrent
	// writer's object carries (a spec edit). Unlisted conflicts keep the generation unchanged.
	genAfter map[int]int64
}

// newRetryHarness seeds the object at resourceVersion "1" and injects `conflicts` conflicts on the status
// subresource (a negative value conflicts forever); `failWith`, when set, is returned instead of a conflict.
func newRetryHarness(t *testing.T, conflicts int, failWith error) *retryHarness {
	t.Helper()
	seed := driftMG(1, nil)
	seed.SetResourceVersion("1")
	require.NoError(t, unstructured.SetNestedField(seed.Object, "old", "status", "note"))
	h, dyn := observeAuthzHandler(t, seed)
	rh := &retryHarness{h: h, dyn: dyn}

	dyn.PrependReactor("get", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		rh.gets++
		return false, nil, nil
	})
	dyn.PrependReactor("update", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "status" {
			return false, nil, nil
		}
		obj := a.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
		rh.attempts = append(rh.attempts, obj.GetResourceVersion())
		n := len(rh.attempts)
		if failWith != nil {
			return true, nil, failWith
		}
		if conflicts >= 0 && n > conflicts {
			return false, nil, nil // let the fake accept it
		}
		// The concurrent writer: a newer object, at a newer resourceVersion, carrying a field this
		// caller never read. Landed in the tracker (which bypasses reactors) before the 409 is returned.
		cur, cerr := dyn.Tracker().Get(widgetGVR, "default", "w1")
		require.NoError(t, cerr)
		newer := cur.(*unstructured.Unstructured).DeepCopy() // built from the STORE, never from the attempted write
		newer.SetResourceVersion(fmt.Sprint(n + 1))
		if g, ok := rh.genAfter[n]; ok {
			newer.SetGeneration(g)
		}
		_ = unstructured.SetNestedField(newer.Object, concurrentManaged, "status", "managed")
		_ = unstructured.SetNestedField(newer.Object, "newer", "status", "note")
		_ = unstructuredtools.SetConditions(newer, metav1.Condition{
			Type: runtimecondition.TypeSynced, Status: metav1.ConditionTrue, Reason: "ReconcileSuccess",
		})
		require.NoError(t, dyn.Tracker().Update(widgetGVR, newer, "default"))
		return true, nil, apierrors.NewConflict(
			schema.GroupResource{Group: widgetGVR.Group, Resource: widgetGVR.Resource}, "w1",
			errors.New("the object has been modified; please apply your changes to the latest version"))
	})
	return rh
}

// intended builds the stale in-memory object the way a handler does: set its Ready condition, then persist.
func (rh *retryHarness) intended() (*unstructured.Unstructured, statusReapply) {
	mg := driftMG(1, nil)
	mg.SetResourceVersion("1")
	cond := runtimecondition.Unavailable()
	cond.Reason = "IntendedByTheCaller"
	cond.Message = "the condition this reconcile computed"
	if err := unstructuredtools.SetConditions(mg, cond); err != nil {
		panic(err)
	}
	return mg, reapplyConditionTypes(mg, runtimecondition.TypeReady)
}

// persisted reads the object back OUT OF THE FAKE, so only a write that was actually sent can satisfy it.
func (rh *retryHarness) persisted(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	got, err := rh.dyn.Resource(widgetGVR).Namespace("default").Get(context.Background(), "w1", metav1.GetOptions{})
	require.NoError(t, err)
	return got
}

func readyReason(u *unstructured.Unstructured) string {
	for _, c := range unstructuredtools.GetConditions(u) {
		if c.Type == runtimecondition.TypeReady {
			return c.Reason
		}
	}
	return ""
}

// CONTROL. The fake alone does not conflict: a write carrying a resourceVersion the store has moved past is
// accepted. This is what forces the reactor, and it fails loudly if a client-go bump ever changes it.
func TestDynamicFakeNeverConflictsOnItsOwn(t *testing.T) {
	seed := driftMG(1, nil)
	seed.SetResourceVersion("1")
	h, dyn := observeAuthzHandler(t, seed)
	newer := seed.DeepCopy()
	newer.SetResourceVersion("2")
	require.NoError(t, dyn.Tracker().Update(widgetGVR, newer, "default"))

	stale := seed.DeepCopy() // still at resourceVersion "1"
	_, err := tools.UpdateStatus(context.Background(), stale, tools.UpdateOptions{Pluralizer: h.pluralizer, DynamicClient: h.dynamicClient})
	assert.NoError(t, err, "if this conflicts, the reactor in the other arms is no longer the only source of 409s")
}

// ARM 1, and the five-way assertion. A conflict on attempt 1, success on attempt 2.
func TestStatusRetryRecoversFromOneConflict(t *testing.T) {
	rh := newRetryHarness(t, 1, nil)
	mg, reapply := rh.intended()

	got, err := rh.h.updateStatusRetrying(context.Background(), mg, reapply)
	require.NoError(t, err)

	// THE CONFLICT FIRED: two writes reached the apiserver, the first at the stale version, and the retry
	// carried the NEWER one (it was not a replay of the stale resourceVersion), after exactly one refetch.
	require.Equal(t, []string{"1", "2"}, rh.attempts, "attempt 1 must carry the stale version and attempt 2 the refetched one")
	assert.Equal(t, 1, rh.gets, "exactly one refetch")

	// THE INTENDED STATUS IS ON THE OBJECT THE FAKE HOLDS, not merely on the struct passed in.
	stored := rh.persisted(t)
	assert.Equal(t, "IntendedByTheCaller", readyReason(stored))
	assert.Equal(t, "IntendedByTheCaller", readyReason(got), "and the returned object is the one the server accepted")

	// WHAT THE CALLER DID NOT SET IS PRESERVED, not overwritten by the stale stanza.
	managed, _, _ := unstructured.NestedInt64(stored.Object, "status", "managed")
	assert.Equal(t, concurrentManaged, managed, "the concurrent writer's field must survive the retry")
	note, _, _ := unstructured.NestedString(stored.Object, "status", "note")
	assert.Equal(t, "newer", note, "a field the caller did not set keeps the newer writer's value")
	var synced bool
	for _, c := range unstructuredtools.GetConditions(stored) {
		synced = synced || c.Type == runtimecondition.TypeSynced
	}
	assert.True(t, synced, "a condition of another type, written concurrently, must survive")
}

// ARM 2. Every attempt conflicts: the bound is exact and the last error is returned, still the dependency's.
func TestStatusRetryGivesUpAtTheBound(t *testing.T) {
	rh := newRetryHarness(t, -1, nil)
	mg, reapply := rh.intended()

	_, err := rh.h.updateStatusRetrying(context.Background(), mg, reapply)
	require.Error(t, err)
	assert.True(t, errors.Is(err, tools.ErrStatusConflict), "the runtime's deferral keys on this")
	assert.True(t, apierrors.IsConflict(err))
	assert.Len(t, rh.attempts, statusWriteAttempts, "exactly the bound, no more")
	assert.Equal(t, statusWriteAttempts, 3, "the documented bound")
	assert.Equal(t, statusWriteAttempts-1, rh.gets, "one refetch per retry")
	assert.NotEqual(t, "IntendedByTheCaller", readyReason(rh.persisted(t)), "nothing was written, so nothing is claimed")
}

// ARM 3. No conflict: one write, no refetch.
func TestStatusRetryCostsNothingWithoutAConflict(t *testing.T) {
	rh := newRetryHarness(t, 0, nil)
	mg, reapply := rh.intended()

	_, err := rh.h.updateStatusRetrying(context.Background(), mg, reapply)
	require.NoError(t, err)
	assert.Equal(t, []string{"1"}, rh.attempts, "one write")
	assert.Zero(t, rh.gets, "no refetch")
	assert.Equal(t, "IntendedByTheCaller", readyReason(rh.persisted(t)), "and it landed")
}

// ARM 4. An error that is not a conflict is returned at once and never retried.
func TestStatusRetryDoesNotRetryOtherErrors(t *testing.T) {
	boom := apierrors.NewInternalError(errors.New("etcd unavailable"))
	rh := newRetryHarness(t, 0, boom)
	mg, reapply := rh.intended()

	_, err := rh.h.updateStatusRetrying(context.Background(), mg, reapply)
	require.Error(t, err)
	assert.False(t, errors.Is(err, tools.ErrStatusConflict))
	assert.True(t, apierrors.IsInternalError(err))
	assert.Len(t, rh.attempts, 1)
	assert.Zero(t, rh.gets)
}

// The three exempt helpers must keep surfacing a conflict instead of retrying it away: if one were moved to
// the wrapper, a single injected conflict would be absorbed and this would report success.
func TestExemptHelpersStillObserveASingleConflict(t *testing.T) {
	rh := newRetryHarness(t, 1, nil)
	handled, err := rh.h.stopOnAuthorizationDenied(context.Background(), driftMG(1, nil), "get", deniedErr(), rh.h.logger)
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err))
	assert.False(t, handled)
	assert.Len(t, rh.attempts, 1, "one write, never retried")
}

// generationHarness is newRetryHarness with a spec edit landing on the given conflicts. The dynamic fake
// neither assigns nor bumps metadata.generation (it stores what it is given), so the generations are set
// explicitly, and the fixture is checked to start at the generation the caller's object carries.
func generationHarness(t *testing.T, conflicts int, genAfter map[int]int64) *retryHarness {
	t.Helper()
	rh := newRetryHarness(t, conflicts, nil)
	rh.genAfter = genAfter
	seeded, err := rh.dyn.Tracker().Get(widgetGVR, "default", "w1")
	require.NoError(t, err)
	require.Equal(t, int64(1), seeded.(*unstructured.Unstructured).GetGeneration())
	return rh
}

// GUARD, SUBJECT. The generation moves between the first write and the refetch: the verdict was computed
// against the old spec, so NO write of it may happen, and the error still defers.
func TestStatusRetryRefusesToReapplyAcrossAGenerationChange(t *testing.T) {
	rh := generationHarness(t, 1, map[int]int64{1: 2})
	mg, reapply := rh.intended()

	_, err := rh.h.updateStatusRetrying(context.Background(), mg, reapply)
	require.Error(t, err)
	assert.True(t, errors.Is(err, tools.ErrStatusConflict), "the runtime's deferral keys on this")

	// What the apiserver RECEIVED: only the first write; the refetch happened, the re-write did not.
	assert.Equal(t, []string{"1"}, rh.attempts, "only the first write may reach the apiserver")
	assert.Equal(t, 1, rh.gets, "the refetch is what revealed the new generation")
	stored := rh.persisted(t)
	assert.Equal(t, int64(2), stored.GetGeneration(), "the fixture really moved the generation")
	assert.NotEqual(t, "IntendedByTheCaller", readyReason(stored), "no Ready about the old spec beside the new generation")
}

// GUARD, BASELINE. The edit lands between attempts 2 and 3, not before attempt 2: the baseline must come
// from the original object, not from the previous attempt's refetch.
func TestStatusRetryBaselineIsTheOriginalObjectNotThePreviousRefetch(t *testing.T) {
	rh := generationHarness(t, -1, map[int]int64{2: 2})
	mg, reapply := rh.intended()

	_, err := rh.h.updateStatusRetrying(context.Background(), mg, reapply)
	require.Error(t, err)
	assert.True(t, errors.Is(err, tools.ErrStatusConflict))
	assert.Equal(t, []string{"1", "2"}, rh.attempts, "attempt 3 must not be written")
	assert.Equal(t, 2, rh.gets)
}

// GUARD, CONTROL. The generation is unchanged across the conflict (a status-only writer): the retry
// re-applies and writes exactly as before. Fails if the guard is too strict, e.g. keyed on resourceVersion.
func TestStatusRetryStillReappliesWhenTheGenerationIsUnchanged(t *testing.T) {
	rh := generationHarness(t, 1, nil)
	mg, reapply := rh.intended()

	_, err := rh.h.updateStatusRetrying(context.Background(), mg, reapply)
	require.NoError(t, err)
	assert.Equal(t, []string{"1", "2"}, rh.attempts, "the retry wrote")
	stored := rh.persisted(t)
	assert.Equal(t, int64(1), stored.GetGeneration())
	assert.Equal(t, "IntendedByTheCaller", readyReason(stored))
}
