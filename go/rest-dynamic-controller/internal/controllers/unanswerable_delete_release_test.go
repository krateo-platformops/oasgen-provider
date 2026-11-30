//go:build unit || integration

package restResources

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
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

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// The runtime's finalizer, copied: it is unexported there. If the runtime renames it, the premise check in
// the probe (our finalizer is on the object before the delete) fails as a SETUP failure, not a behaviour one.
const runtimeFinalizer = "composition.krateo.io/finalizer"

type deleteProbeClient struct {
	mu       sync.Mutex
	observe  error
	deletes  int
	observed int
}

func (c *deleteProbeClient) Observe(context.Context, *unstructured.Unstructured) (ucontroller.ExternalObservation, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observed++
	return ucontroller.ExternalObservation{}, c.observe
}
func (c *deleteProbeClient) Create(context.Context, *unstructured.Unstructured) error { return nil }
func (c *deleteProbeClient) Update(context.Context, *unstructured.Unstructured) error { return nil }
func (c *deleteProbeClient) Delete(context.Context, *unstructured.Unstructured) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deletes++
	return nil
}

type probeRecorder struct {
	mu      sync.Mutex
	reasons []string
}

func (r *probeRecorder) Event(_ runtime.Object, ev event.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reasons = append(r.reasons, string(ev.Reason))
}
func (r *probeRecorder) WithAnnotations(...string) event.Recorder { return r }

type probePluralizer struct{}

func (probePluralizer) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: "gitpushes"}, nil
}

// runDeleteProbe drives the REAL unstructured-runtime controller (New + Run, informer fed by a fake
// dynamic client) with a handler whose Observe returns observeErr, over a CR carrying an unanswered
// create marker and NO krateo.io/deletion-policy annotation. It waits for the controller to see the live
// CR, marks the CR deleted, and returns whether our finalizer is still on the object afterwards.
func runDeleteProbe(t *testing.T, observeErr error) (finalizerKept bool, handler *deleteProbeClient, rec *probeRecorder) {
	t.Helper()
	// client-go's reflector otherwise waits for a bookmark event that the fake watch never sends. This MUST
	// go through the gate's Set path: the KUBE_FEATURE_* environment variables are read ONCE, at the first
	// Enabled() call in the process, so under CI's `integration` tag (earlier tests build real informers
	// first) a t.Setenv here is silently ignored. Measured: with the gate pre-read, the env var version
	// fails both tests at exactly 10.00s with zero Observe calls; this version does not.
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)
	gvr := schema.GroupVersionResource{Group: "test.example.org", Version: "v1", Resource: "gitpushes"}
	listKinds := map[schema.GroupVersionResource]string{gvr: "GitPushList"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds)
	res := dyn.Resource(gvr).Namespace("ns")

	handler = &deleteProbeClient{observe: observeErr}
	rec = &probeRecorder{}
	sid, err := shortid.New(1, shortid.DefaultABC, 2342)
	require.NoError(t, err, "SETUP: shortid")
	ctrl, err := ucontroller.New(sid, ucontroller.Options{
		Client: dyn, GVR: gvr, Namespace: "ns", ResyncInterval: time.Hour,
		Recorder: rec, ThrottledRecorder: rec, Logger: logging.NewNopLogger(),
		Pluralizer: probePluralizer{}, GlobalRateLimiter: workqueue.DefaultTypedControllerRateLimiter[any](),
	})
	require.NoError(t, err, "SETUP: the runtime refused our Options, so nothing below says anything about the release")
	ctrl.SetExternalClient(handler)

	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("test.example.org/v1")
	obj.SetKind("GitPush")
	obj.SetName("stranded")
	obj.SetNamespace("ns")
	// 5 minutes: past the recovery grace period, inside the escalation bound -- the state the message
	// describes. A second finalizer keeps the object readable after ours is removed (the fake never reaps).
	meta.SetExternalCreatePending(obj, time.Now().Add(-5*time.Minute))
	obj.SetFinalizers([]string{runtimeFinalizer, "test.example.org/hold"})
	_, err = res.Create(context.Background(), obj, metav1.CreateOptions{})
	require.NoError(t, err, "SETUP: creating the CR")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = ctrl.Run(ctx, 1) }()
	t.Cleanup(func() { cancel(); <-done })

	// SETUP GATE: the controller observed the live CR (so the informer and worker are wired). Without
	// this a never-started controller would read as "the finalizer was kept". It reports the OBSERVE
	// COUNT and elapsed time, so "never started" (0 calls) is told apart from "too slow" (some calls, late).
	const setupBudget = 10 * time.Second
	start := time.Now()
	observedCalls := func() int {
		handler.mu.Lock()
		defer handler.mu.Unlock()
		return handler.observed
	}
	if !func() bool {
		for time.Since(start) < setupBudget {
			if observedCalls() > 0 {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}() {
		t.Fatalf("SETUP: Observe was called %d times in %s. Zero means the informer/worker never started "+
			"(NOT a timing problem: raising the budget will not help; check the client-go feature gate and "+
			"the fake watch); a nonzero count means it started and was merely slow", observedCalls(), time.Since(start))
	}
	t.Logf("setup: first Observe within %s", time.Since(start))

	cur, err := res.Get(context.Background(), "stranded", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, slices.Contains(cur.GetFinalizers(), runtimeFinalizer),
		"SETUP: the runtime's finalizer %q is not on the CR, so 'released' could not be told from 'never held'", runtimeFinalizer)
	_, hasOrphan := cur.GetAnnotations()["krateo.io/deletion-policy"]
	require.False(t, hasOrphan, "SETUP: the CR must NOT carry the orphan annotation -- that is the whole claim")

	now := metav1.Now()
	cur.SetDeletionTimestamp(&now)
	_, err = res.Update(context.Background(), cur, metav1.UpdateOptions{})
	require.NoError(t, err, "SETUP: marking the CR deleted")

	// For the releasing arm we return as soon as the finalizer goes; the keeping arm waits out the window.
	released := func() bool {
		o, err := res.Get(context.Background(), "stranded", metav1.GetOptions{})
		return err == nil && !slices.Contains(o.GetFinalizers(), runtimeFinalizer)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !released() {
		time.Sleep(20 * time.Millisecond)
	}
	return !released(), handler, rec
}

// TestFakeClusterDeleteOfAStructurallyUnanswerableCRReleasesTheFinalizerWithoutTheOrphanAnnotation is the
// guard for the claim in the ExistenceAnswerable=False message (#1027): "a delete still releases the
// finalizer, and the external resource is kept, not deleted". That behaviour belongs to
// unstructured-runtime, not to this repo. The previous wording ("cannot be deleted without first
// annotating ...") was false from the release that introduced it (0.86.0 pinned a runtime that already
// released), so this check, run at authoring time, would have caught it; it also catches a later bump
// that removes the release.
//
// WHAT THE INSTRUMENT SEES: the real runtime controller (ucontroller.New + Run, not a reimplementation of
// the release), an in-memory dynamic client standing in for the API server, and OUR marker
// (markIfPermanentlyUnanswerable) producing the Observe error. It does NOT see a real cluster, a real
// vendor, or RDC's own Observe (a handler double returns the marked error), so it pins the runtime's
// response to our sentinel, which is exactly what the message describes.
func TestFakeClusterDeleteOfAStructurallyUnanswerableCRReleasesTheFinalizerWithoutTheOrphanAnnotation(t *testing.T) {
	// The error our code really returns for a kind that declares a status-sourced get and no findby.
	stranded := getter.Resource{
		Kind: "GitPush",
		VerbsDescription: []getter.VerbsDescription{
			{Action: "get", Method: "GET", Path: "/pushes/{pushId}",
				FieldMapping: []getter.FieldMappingItem{{InPath: "pushId", InCustomResource: "status.pushId"}}},
		},
	}
	unanswerable := markIfPermanentlyUnanswerable(stranded, errors.New("existence cannot be read"))
	require.True(t, ucontroller.IsExistenceUnanswerable(unanswerable),
		"SETUP: our marker did not produce the sentinel; the arms below would not be the unanswerable case")

	kept, handler, rec := runDeleteProbe(t, unanswerable)
	require.False(t, kept,
		"BEHAVIOUR: the runtime did NOT release the finalizer of a deleted, unanswerable CR with no orphan "+
			"annotation. The ExistenceAnswerable message says a delete still releases it; that sentence is now "+
			"false (see #1027) and must be rewritten before this is changed")
	handler.mu.Lock()
	deletes := handler.deletes
	handler.mu.Unlock()
	require.Zero(t, deletes, "the message says the external resource is KEPT, but the handler's Delete was called")
	rec.mu.Lock()
	reasons := slices.Clone(rec.reasons)
	rec.mu.Unlock()
	require.Contains(t, reasons, "ExternalResourceKeptExistenceUnanswerable",
		"the message promises the resource is kept; the runtime's event saying so is gone (events: %v)", reasons)
}

// TestFakeClusterDeleteOfACRWhoseExistenceCheckIsOnlyTransientlyUndeterminedKeepsTheFinalizer is the control:
// the same harness, one thing changed -- the Observe error is the TRANSIENT mark, not the permanent one.
// If the release arm above passed because this harness releases everything, this arm fails.
func TestFakeClusterDeleteOfACRWhoseExistenceCheckIsOnlyTransientlyUndeterminedKeepsTheFinalizer(t *testing.T) {
	kept, _, _ := runDeleteProbe(t, ucontroller.ExistenceUndetermined(errors.New("transport failure")))
	require.True(t, kept, "CONTROL: a transient existence error released the finalizer, so the harness releases "+
		"everything and the unanswerable arm proves nothing")
}
