//go:build unit || integration

package restResources

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/shortid"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/util/workqueue"

	ucontroller "github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// readyAfterCreateOutcome runs the REAL runtime controller (New + Run over an in-memory dynamic client)
// on a CR carrying an unanswered create marker, with a handler whose Observe returns observeErr, and
// returns the Ready condition the runtime wrote. The harness is the one unanswerable_delete_release_test.go
// uses; it differs in reading Ready instead of the finalizer.
func readyAfterCreateOutcome(t *testing.T, observeErr error) metav1.Condition {
	t.Helper()
	// See runDeleteProbe: the gate must go through its Set path, not the environment.
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)
	gvr := schema.GroupVersionResource{Group: "test.example.org", Version: "v1", Resource: "gitpushes"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "GitPushList"})
	res := dyn.Resource(gvr).Namespace("ns")

	handler := &deleteProbeClient{observe: observeErr}
	rec := &probeRecorder{}
	sid, err := shortid.New(1, shortid.DefaultABC, 2342)
	require.NoError(t, err, "SETUP: shortid")
	ctrl, err := ucontroller.New(sid, ucontroller.Options{
		Client: dyn, GVR: gvr, Namespace: "ns", ResyncInterval: time.Hour,
		Recorder: rec, ThrottledRecorder: rec, Logger: logging.NewNopLogger(),
		Pluralizer: probePluralizer{}, GlobalRateLimiter: workqueue.DefaultTypedControllerRateLimiter[any](),
	})
	require.NoError(t, err, "SETUP: the runtime refused our Options")
	ctrl.SetExternalClient(handler)

	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("test.example.org/v1")
	obj.SetKind("GitPush")
	obj.SetName("outcome")
	obj.SetNamespace("ns")
	// 5 minutes: past the recovery grace period, inside the escalation bound, so the reason is the
	// plain one and not CreateOutcomeUnresolved.
	meta.SetExternalCreatePending(obj, time.Now().Add(-5*time.Minute))
	obj.SetFinalizers([]string{runtimeFinalizer})
	_, err = res.Create(context.Background(), obj, metav1.CreateOptions{})
	require.NoError(t, err, "SETUP: creating the CR")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = ctrl.Run(ctx, 1) }()
	t.Cleanup(func() { cancel(); <-done })

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := res.Get(context.Background(), "outcome", metav1.GetOptions{})
		require.NoError(t, err)
		for _, c := range unstructuredtools.GetConditions(cur) {
			if c.Type == condition.TypeReady && c.Reason != "" {
				return c
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	handler.mu.Lock()
	defer handler.mu.Unlock()
	t.Fatalf("SETUP: no Ready condition within 10s (Observe called %d times); zero means the controller never started", handler.observed)
	return metav1.Condition{}
}

// TestEachCreateOutcomeStateReportsItsOwnReason pins the mapping from a create-outcome state to the
// Ready reason the runtime reports for it.
//
// WHY IT EXISTS: unstructured-runtime v1.40.0 moved the permanently-unanswerable state from
// CreateOutcomeUnknown to CreateOutcomeUnanswerable, and bumping to it changed what every kind whose
// existence check can never answer reports. Nothing here noticed: all 9 occurrences of
// CreateOutcomeUnknown in this module's test files were comments or failure-message strings, not one an
// assertion, and the consumers' reason-matching probes were the only check that would have. Against
// v1.39.0 BOTH rows below read CreateOutcomeUnknown, so the unanswerable row fails there: a future move
// of either state is now a deliberate edit to this table rather than a silent one.
//
// The reasons are the runtime's exported constants, so a rename upstream is a compile error. The
// message needles are asserted too, because two consumer fleets classify on them.
func TestEachCreateOutcomeStateReportsItsOwnReason(t *testing.T) {
	t.Attr("okf-feature", "create-safety")
	// The error our code really returns for a kind whose existence check can never answer.
	stranded := getter.Resource{
		Kind: "GitPush",
		VerbsDescription: []getter.VerbsDescription{
			{Action: "get", Method: "GET", Path: "/pushes/{pushId}",
				FieldMapping: []getter.FieldMappingItem{{InPath: "pushId", InCustomResource: "status.pushId"}}},
		},
	}
	unanswerable := markIfPermanentlyUnanswerable(stranded, errors.New("existence cannot be read"))
	require.True(t, ucontroller.IsExistenceUnanswerable(unanswerable),
		"SETUP: our marker did not produce the sentinel, so the first row is not the unanswerable state")
	incomplete := errors.New("transport failure")
	require.False(t, ucontroller.IsExistenceUnanswerable(incomplete),
		"SETUP: the incomplete row's error must be unmarked")

	for _, tc := range []struct {
		name       string
		observeErr error
		wantReason string
		wantNeedle string
	}{
		{"marked unanswerable (IsExistenceUnanswerable true)", unanswerable,
			condition.ReasonCreateOutcomeUnanswerable, "and never will"},
		{"incomplete (unmarked, checked again on every resync)", incomplete,
			condition.ReasonCreateOutcomeUnknown, "checked again on every resync"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready := readyAfterCreateOutcome(t, tc.observeErr)
			require.Equal(t, metav1.ConditionFalse, ready.Status, "BEHAVIOUR: both create-outcome states are Ready=False")
			require.Equal(t, tc.wantReason, ready.Reason,
				"BEHAVIOUR: the runtime reports a different reason for this create-outcome state than the one "+
					"consumers match on (message: %q)", ready.Message)
			require.Contains(t, ready.Message, tc.wantNeedle,
				"BEHAVIOUR: the message needle consumer fleets classify on is gone")
		})
	}
}
