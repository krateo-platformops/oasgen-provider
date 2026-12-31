//go:build unit || integration

package restResources

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	"github.com/krateo-platformops/plumbing/shortid"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfeatures "k8s.io/client-go/features"
	"k8s.io/client-go/util/workqueue"
)

// #1012. THE TWO HALVES, EACH DRIVEN THROUGH THE REAL unstructured-runtime CONTROLLER.
//
// A DeclaredVerbs that covered only the create path would leave the UPDATE path broken, and nothing would
// fail: a kind with no update verb has Update log "API action update not found" and return nil, and the
// runtime reads nil as success (worker.go handleUpdate: ReconcileSuccess, "Successfully requested update
// of external resource", a Normal UpdatedExternalResource event). That is the runtime's contract, not a
// bug -- it cannot know a write did not happen when the handler says it did -- so the fix is to declare
// the verbs and let the runtime not call Update.
//
// So these tests do not read the handler's answer and stop. They run controller.Run against a fake
// cluster, with the REAL handler's DeclaredVerbs as the handler's answer, and watch what the runtime DOES:
// whether Update was called, and which events and conditions it recorded. Each scenario has a control
// (the same drift under a full declaration) so an absent event reads as "not recorded", never as "the
// instrument cannot see it".

var (
	gvrDV = schema.GroupVersionResource{Group: "test.example.org", Version: "v1", Resource: "tests"}
	dvNS  = "dv-ns"
)

type dvPluralizer struct{}

func (dvPluralizer) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: strings.ToLower(gvk.Kind) + "s"}, nil
}

// dvRecorder records every event the runtime emits.
type dvRecorder struct {
	mu     sync.Mutex
	events []event.Event
}

func (r *dvRecorder) Event(_ runtime.Object, e event.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *dvRecorder) reasons() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Distinct, in first-seen order: a runtime that loops would otherwise print one entry per pass.
	var out []string
	seen := map[string]bool{}
	for _, e := range r.events {
		k := fmt.Sprintf("%s/%s", e.Type, e.Reason)
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func (r *dvRecorder) has(reason string) bool {
	for _, s := range r.reasons() {
		if strings.HasSuffix(s, "/"+reason) {
			return true
		}
	}
	return false
}

// dvProbe is the REAL handler (so DeclaredVerbs is the production one, promoted) with its four verbs
// replaced by counters. Update returns nil exactly as restResources.go does for a kind with no update
// verb, so a controller that calls it gets the false success the issue measured.
type dvProbe struct {
	*handler
	observation controller.ExternalObservation
	// drift, when set, makes Observe run the REAL handler.observeDrift on the current CR with this
	// comparison result (#1046): the drift bookkeeping and the latch are then the production code, driven
	// by the real controller. nil keeps the canned observation above.
	drift *comparison.ComparisonResult
	// resync overrides the one-hour resync, so a test can have the runtime observe many times in a second.
	resync time.Duration
	// wire hands the controller's fake client to the real handler, which writes through it.
	wire     func(*dynamicfake.FakeDynamicClient)
	observed atomic.Int32
	created  atomic.Int32
	updated  atomic.Int32
	deleted  atomic.Int32
	// deleteErr, when set, is what Delete returns after counting the call.
	deleteErr error
}

func (p *dvProbe) Observe(ctx context.Context, mg *unstructured.Unstructured) (controller.ExternalObservation, error) {
	p.observed.Add(1)
	if p.drift != nil {
		return p.handler.observeDrift(ctx, mg, *p.drift, p.handler.logger)
	}
	return p.observation, nil
}
func (p *dvProbe) Create(context.Context, *unstructured.Unstructured) error {
	p.created.Add(1)
	return nil
}
func (p *dvProbe) CreateWithResult(context.Context, *unstructured.Unstructured) (controller.CreateResult, error) {
	p.created.Add(1)
	return controller.CreateResult{Requested: true}, nil
}

// Exists is promoted from the real handler, which would reach for a getter this probe does not have; the
// runtime asks it only while recovering an unanswered create, which no scenario here leaves pending.
func (p *dvProbe) Exists(context.Context, *unstructured.Unstructured) (bool, error) {
	return false, nil
}
func (p *dvProbe) Update(context.Context, *unstructured.Unstructured) error {
	p.updated.Add(1)
	return nil
}
func (p *dvProbe) Delete(context.Context, *unstructured.Unstructured) error {
	p.deleted.Add(1)
	return p.deleteErr
}

// probeFor builds the real handler declared from a RestDefinition's verbsDescription, the way main.go
// does. declare=false leaves SetDeclaredVerbs uncalled, the "no verb information" state.
func probeFor(t *testing.T, obs controller.ExternalObservation, declare bool, actions ...string) *dvProbe {
	t.Helper()
	h := &handler{}
	if declare {
		var res getter.Resource
		for _, a := range actions {
			res.VerbsDescription = append(res.VerbsDescription, getter.VerbsDescription{Action: a})
		}
		verbs, err := getter.DeclaredVerbsOf(res)
		require.NoError(t, err, "SETUP: the fixture's verbsDescription must map")
		h.SetDeclaredVerbs(verbs)
	}
	return &dvProbe{handler: h, observation: obs}
}

type dvRun struct {
	rec    *dvRecorder
	client *dynamicfake.FakeDynamicClient
	cancel context.CancelFunc
}

func (r *dvRun) cr(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	cur, err := r.client.Resource(gvrDV).Namespace(dvNS).Get(context.TODO(), "dv", metav1.GetOptions{})
	require.NoError(t, err)
	return cur
}

func condOf(el *unstructured.Unstructured, typ string) *metav1.Condition {
	for _, c := range unstructuredtools.GetConditions(el) {
		if c.Type == typ {
			return &c
		}
	}
	return nil
}

// runController starts the real controller over one seeded CR and returns once `settled` holds (or fails
// the test), then keeps it running for `quiet` so that an Update the runtime was ABOUT to make has time to
// arrive before the caller asserts it did not.
func runController(t *testing.T, p *dvProbe, settled func(*dvRun) bool, quiet time.Duration) *dvRun {
	t.Helper()
	return runControllerSeeded(t, p, nil, settled, quiet)
}

// runControllerSeeded is runController with a hook to shape the seeded CR (for a deletion: the finalizer and
// the deletionTimestamp, which is the state the worker sees when a pending delete is dequeued).
func runControllerSeeded(t *testing.T, p *dvProbe, shape func(*unstructured.Unstructured), settled func(*dvRun) bool, quiet time.Duration) *dvRun {
	t.Helper()
	disableWatchList(t)
	sch := runtime.NewScheme()
	gvk := schema.GroupVersionKind{Group: gvrDV.Group, Version: gvrDV.Version, Kind: "Test"}
	sch.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	sch.AddKnownTypeWithName(schema.GroupVersionKind{Group: gvk.Group, Version: gvk.Version, Kind: "TestList"}, &unstructured.UnstructuredList{})

	seed := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "test.example.org/v1", "kind": "Test",
		"metadata": map[string]interface{}{"name": "dv", "namespace": dvNS, "resourceVersion": "1"},
		"spec":     map[string]interface{}{"field1": "value1"},
	}}
	if shape != nil {
		shape(seed)
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(sch,
		map[schema.GroupVersionResource]string{gvrDV: "TestList"}, seed)

	rec := &dvRecorder{}
	sid, err := shortid.New(1, shortid.DefaultABC, 2342)
	require.NoError(t, err)
	ctrl, err := controller.New(sid, controller.Options{
		Client:            client,
		GVR:               gvrDV,
		Namespace:         dvNS,
		ResyncInterval:    resyncOr(p.resync),
		Recorder:          rec,
		ThrottledRecorder: rec,
		Logger:            logging.NewNopLogger(),
		Pluralizer:        dvPluralizer{},
		GlobalRateLimiter: workqueue.DefaultTypedControllerRateLimiter[any](),
	})
	require.NoError(t, err, "SETUP: the runtime refused the controller options")
	if p.wire != nil {
		p.wire(client)
	}
	ctrl.SetExternalClient(p)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = ctrl.Run(ctx, 1) }()

	run := &dvRun{rec: rec, client: client, cancel: cancel}
	deadline := time.Now().Add(20 * time.Second)
	for !settled(run) {
		if time.Now().After(deadline) {
			// Two different failures, told apart by the one counter that only a running controller moves.
			if p.observed.Load() == 0 && len(rec.reasons()) == 0 { // a deletion pass legitimately never observes
				t.Fatalf("SETUP: the controller neither observed nor recorded anything, so nothing below says anything about the subject; events=%v", rec.reasons())
			}
			t.Fatalf("SUBJECT: the controller ran (observed=%d) but never reached the state this scenario expects; created=%d updated=%d events=%v",
				p.observed.Load(), p.created.Load(), p.updated.Load(), rec.reasons())
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(quiet)
	return run
}

// disableWatchList switches client-go's reflector back to list-then-watch for the duration of the test.
// WatchListClient is on by default since client-go v0.35 and the fake dynamic client never emits the
// BOOKMARK it waits for, so the informer would never sync (the runtime's own main_test.go does the same,
// binary-wide). Restored afterwards, because the gate is process-global and this binary holds other suites.
func disableWatchList(t *testing.T) {
	t.Helper()
	fg, ok := clientfeatures.FeatureGates().(interface {
		Set(clientfeatures.Feature, bool) error
	})
	require.True(t, ok, "SETUP: the client-go feature gate is not settable")
	prev := clientfeatures.FeatureGates().Enabled(clientfeatures.WatchListClient)
	require.NoError(t, fg.Set(clientfeatures.WatchListClient, false), "SETUP: cannot disable WatchListClient")
	t.Cleanup(func() { _ = fg.Set(clientfeatures.WatchListClient, prev) })
}

var (
	drifted = controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: false}
	absent  = controller.ExternalObservation{ResourceExists: false}
)

// THE UPDATE HALF -- the one the issue was filed about twice.
func TestAKindDeclaringNoUpdateVerbNeverHasUpdateCalled(t *testing.T) {
	t.Attr("okf-feature", "resource-lifecycle")
	p := probeFor(t, drifted, true, "get", "create", "delete") // NO update
	run := runController(t, p, func(r *dvRun) bool {
		c := condOf(r.cr(t), condition.TypeReady)
		// Settles on EITHER outcome, so a runtime that calls Update reaches the assertions below and fails
		// there by name, instead of timing out waiting for a reason it will never write.
		return p.updated.Load() > 0 || (c != nil && c.Reason == managementpolicy.ReasonUpdateNotDeclared)
	}, 1500*time.Millisecond)

	assert.Zero(t, p.updated.Load(),
		"SUBJECT: the runtime called Update on a kind that declares no update verb; the handler's nil return would read as success")
	assert.False(t, run.rec.has("UpdatedExternalResource"),
		"SUBJECT: a Normal UpdatedExternalResource event claims an update was requested; events=%v", run.rec.reasons())

	cr := run.cr(t)
	ready, synced := condOf(cr, condition.TypeReady), condOf(cr, condition.TypeSynced)
	require.NotNil(t, ready)
	assert.Equal(t, managementpolicy.ReasonUpdateNotDeclared, ready.Reason, "the operator-facing outcome names the missing verb")
	assert.Equal(t, metav1.ConditionTrue, ready.Status, "the resource exists and works; only drift is uncorrected")
	require.NotNil(t, synced)
	assert.Equal(t, metav1.ConditionTrue, synced.Status)
	assert.NotContains(t, ready.Message+synced.Message, "Successfully requested update")
}

// CONTROL for the above: the same drift with update declared. If this does not see Update and the event,
// the absence asserted above proves nothing.
func TestControlTheSameDriftWithUpdateDeclaredCallsUpdateAndRecordsTheEvent(t *testing.T) {
	p := probeFor(t, drifted, true, "get", "create", "update", "delete")
	run := runController(t, p, func(r *dvRun) bool { return r.rec.has("UpdatedExternalResource") }, 0)
	assert.GreaterOrEqual(t, p.updated.Load(), int32(1), "CONTROL: a declared update must be called")
	assert.True(t, run.rec.has("UpdatedExternalResource"), "CONTROL: the instrument must be able to see the event")
}

// THE ROW THE ISSUE'S TABLE DOES NOT HAVE, AND WHY IT IS REQUIRED. A kind with an updateApiRef and NO update
// verb works today: Update() calls cs.For(update) first, clientSet.oasPathFor falls back to the
// definition-level c.info.URL when no verb names an oasPath, so the client builds and Update() reaches the
// UpdateApiRef branch. A set built from verbsDescription alone would omit Update for it, the runtime would
// set Ready=True/UpdateNotDeclared, and a working kind would silently stop updating.
func TestAKindWithAnUpdateApiRefAndNoUpdateVerbStillHasUpdateCalled(t *testing.T) {
	verbs, err := getter.DeclaredVerbsOf(getter.Resource{
		VerbsDescription: []getter.VerbsDescription{{Action: "get"}, {Action: "create"}, {Action: "delete"}}, // NO update verb
		UpdateApiRef:     &getter.ApiRef{},
	})
	require.NoError(t, err, "SETUP: the fixture must map")
	h := &handler{}
	h.SetDeclaredVerbs(verbs)
	p := &dvProbe{handler: h, observation: drifted}

	run := runController(t, p, func(r *dvRun) bool {
		c := condOf(r.cr(t), condition.TypeReady)
		return p.updated.Load() > 0 || (c != nil && c.Reason == managementpolicy.ReasonUpdateNotDeclared)
	}, 500*time.Millisecond)

	assert.GreaterOrEqual(t, p.updated.Load(), int32(1), "SUBJECT: a kind that updates through updateApiRef must have Update called")
	assert.True(t, run.rec.has("UpdatedExternalResource"))
	ready := condOf(run.cr(t), condition.TypeReady)
	if ready != nil {
		assert.NotEqual(t, managementpolicy.ReasonUpdateNotDeclared, ready.Reason, "SUBJECT: a working kind was reported UpdateNotDeclared")
	}
}

// THE CREATE HALF.
func TestAKindDeclaringNoCreateVerbNeverHasCreateCalledAndSaysSo(t *testing.T) {
	p := probeFor(t, absent, true, "get", "update", "delete") // NO create
	run := runController(t, p, func(r *dvRun) bool {
		c := condOf(r.cr(t), condition.TypeReady)
		return p.created.Load() > 0 || (c != nil && c.Reason == managementpolicy.ReasonCreateNotDeclared)
	}, 1500*time.Millisecond)

	assert.Zero(t, p.created.Load(), "SUBJECT: the runtime called Create on a kind that declares no create verb")
	assert.False(t, run.rec.has("CreatedExternalResource"), "SUBJECT: a phantom create event; events=%v", run.rec.reasons())

	ready := condOf(run.cr(t), condition.TypeReady)
	require.NotNil(t, ready)
	assert.Equal(t, managementpolicy.ReasonCreateNotDeclared, ready.Reason,
		"the operator-facing outcome names the missing verb, not a client-build failure")
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Contains(t, ready.Message, "declares no create verb")
}

// CONTROL: an absent resource with create declared is created.
func TestControlTheSameAbsenceWithCreateDeclaredCallsCreate(t *testing.T) {
	p := probeFor(t, absent, true, "get", "create", "update", "delete")
	runController(t, p, func(*dvRun) bool { return p.created.Load() >= 1 }, 0)
	assert.GreaterOrEqual(t, p.created.Load(), int32(1), "CONTROL: a declared create must be called")
}

// THE CREATE HALF OF THE APIREF ROW. A kind with a createApiRef and NO create verb creates through the
// RESTAction. If the declared set omitted Create, the runtime would set Ready=False/CreateNotDeclared and
// never call Create: the external resource is never made. Asserted on what the runtime DOES (Create was
// called, no CreateNotDeclared condition, the create event recorded), not on the verb set the mapping test owns.
func TestAKindWithACreateApiRefAndNoCreateVerbStillHasCreateCalled(t *testing.T) {
	verbs, err := getter.DeclaredVerbsOf(getter.Resource{
		VerbsDescription: []getter.VerbsDescription{{Action: "get"}, {Action: "update"}, {Action: "delete"}}, // NO create verb
		CreateApiRef:     &getter.ApiRef{},
	})
	require.NoError(t, err, "SETUP: the fixture must map")
	h := &handler{}
	h.SetDeclaredVerbs(verbs)
	p := &dvProbe{handler: h, observation: absent}

	run := runController(t, p, func(r *dvRun) bool {
		c := condOf(r.cr(t), condition.TypeReady)
		return p.created.Load() > 0 || (c != nil && c.Reason == managementpolicy.ReasonCreateNotDeclared)
	}, 500*time.Millisecond)

	assert.GreaterOrEqual(t, p.created.Load(), int32(1), "SUBJECT: a kind that creates through createApiRef must have Create called")
	assert.True(t, run.rec.has("CreatedExternalResource"), "SUBJECT: no create event; events=%v", run.rec.reasons())
	ready := condOf(run.cr(t), condition.TypeReady)
	if ready != nil {
		assert.NotEqual(t, managementpolicy.ReasonCreateNotDeclared, ready.Reason, "SUBJECT: a working kind was reported CreateNotDeclared")
	}
}

// A kind declaring everything: behaviour unchanged.
func TestAKindDeclaringEverythingBehavesAsBefore(t *testing.T) {
	h := &handler{}
	verbs, err := getter.DeclaredVerbsOf(getter.Resource{VerbsDescription: []getter.VerbsDescription{
		{Action: "get"}, {Action: "create"}, {Action: "update"}, {Action: "delete"}}})
	require.NoError(t, err)
	h.SetDeclaredVerbs(verbs)
	got, err := h.DeclaredVerbs(context.Background(), nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []managementpolicy.Verb{managementpolicy.Observe, managementpolicy.Create, managementpolicy.Update, managementpolicy.Delete}, got)

	d := managementpolicy.For(nil, got)
	for _, v := range []managementpolicy.Verb{managementpolicy.Create, managementpolicy.Update, managementpolicy.Delete} {
		assert.True(t, d.May(v), "SUBJECT: %s withheld although declared", v)
	}
}

// NIL STAYS REACHABLE. No verb information -> nil (never an empty slice), and the runtime then lets the
// policy alone decide, which for an unannotated object is every verb: today's behaviour.
func TestNoVerbInformationIsNilAndTheRuntimeAssumesAllFour(t *testing.T) {
	h := &handler{}
	got, err := h.DeclaredVerbs(context.Background(), nil)
	require.NoError(t, err)
	assert.Nil(t, got, "SUBJECT: an unset handler must answer nil, not an empty slice (which would mean 'declares nothing')")

	// And the runtime, driven for real, calls Update on that handler: nothing is withheld.
	p := probeFor(t, drifted, false)
	run := runController(t, p, func(r *dvRun) bool { return r.rec.has("UpdatedExternalResource") }, 0)
	assert.GreaterOrEqual(t, p.updated.Load(), int32(1), "nil must leave every verb to the policy, which allows Update")
	assert.True(t, run.rec.has("UpdatedExternalResource"))
}

// The empty set is NOT reachable from a definition: it would read as "declares nothing" and withhold
// every write, which is the strong statement only a deliberate caller should make.
func TestDeclaredVerbsNeverReturnsANonNilEmptySet(t *testing.T) {
	for _, res := range []getter.Resource{
		{},
		{VerbsDescription: []getter.VerbsDescription{{Action: "get"}}},
		{VerbsDescription: []getter.VerbsDescription{{Action: "findby"}, {Action: "list"}}},
	} {
		verbs, err := getter.DeclaredVerbsOf(res)
		require.NoError(t, err)
		if verbs != nil {
			assert.NotEmpty(t, verbs, "SUBJECT: a non-nil EMPTY set means 'declares nothing'")
		}
	}
}

// THE DELETE HALF. Without DeclaredVerbs the finalizer is ALREADY released and the external resource ALREADY
// kept: handler.Delete has its own no-delete-verb branch that logs at Info and returns nil (#291). So those two
// outcomes are true on both versions and are REGRESSION GUARDS here, not the subject. What DeclaredVerbs
// changes, and what this asserts: the handler's Delete is never entered (and Observe is not run before the
// release), and a Warning DeleteNotDeclared event is recorded, a channel with no equivalent before.
//
// The runtime gate (worker.go: WasDeleted && !mgmt.May(Delete)) is load-bearing for orphan behaviour: without
// its return, a pending delete is re-enqueued as a Delete event and reaches handleDelete, so the external
// resource can be destroyed on the very pass that honoured the orphan policy.
const dvFinalizer = "composition.krateo.io/finalizer" // the runtime's finalizerName (worker.go:39), unexported

func deleting(el *unstructured.Unstructured) {
	el.SetFinalizers([]string{dvFinalizer})
	now := metav1.Now()
	el.SetDeletionTimestamp(&now)
}

func TestAKindDeclaringNoDeleteVerbKeepsTheExternalResourceAndReleasesTheFinalizer(t *testing.T) {
	p := probeFor(t, controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, true, "get", "create", "update") // NO delete
	run := runControllerSeeded(t, p, deleting, func(r *dvRun) bool {
		return p.deleted.Load() > 0 || len(r.cr(t).GetFinalizers()) == 0
	}, 1000*time.Millisecond)

	assert.Zero(t, p.deleted.Load(), "SUBJECT: the handler's Delete was entered for a kind that declares no delete verb")
	assert.Empty(t, run.cr(t).GetFinalizers(),
		"REGRESSION GUARD (true without #1012 too): the finalizer must be released so the CR can go")
	assert.True(t, run.rec.has("DeleteNotDeclared"), "SUBJECT: no DeleteNotDeclared event; events=%v", run.rec.reasons())
}

// CONTROL: the same deletion on a kind that declares delete. Without it, "Delete called zero times" could be
// an instrument that cannot see the call at all.
func TestControlTheSameDeletionWithDeleteDeclaredCallsDelete(t *testing.T) {
	p := probeFor(t, controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, true, "get", "create", "update", "delete")
	run := runControllerSeeded(t, p, deleting, func(r *dvRun) bool { return p.deleted.Load() > 0 }, 500*time.Millisecond)

	assert.GreaterOrEqual(t, p.deleted.Load(), int32(1), "CONTROL: a declared delete must be called")
	assert.False(t, run.rec.has("DeleteNotDeclared"), "CONTROL: DeleteNotDeclared on a kind that declares delete")
}

// THE DELETE HALF OF THE APIREF ROW, AND THE EXPENSIVE ONE. A kind with a deleteApiRef and NO delete verb
// deletes through the RESTAction. If the declared set omitted Delete, the runtime takes the not-declared
// branch: it keeps the external resource and RELEASES THE FINALIZER, so the CR vanishes, nothing retries,
// and the external resource stays alive. Asserted on the observable: Delete was called, and the finalizer
// is still held while the external resource still exists (Delete answers "in progress").
func TestAKindWithADeleteApiRefAndNoDeleteVerbStillHasDeleteCalled(t *testing.T) {
	verbs, err := getter.DeclaredVerbsOf(getter.Resource{
		VerbsDescription: []getter.VerbsDescription{{Action: "get"}, {Action: "create"}, {Action: "update"}}, // NO delete verb
		DeleteApiRef:     &getter.ApiRef{},
	})
	require.NoError(t, err, "SETUP: the fixture must map")
	h := &handler{}
	h.SetDeclaredVerbs(verbs)
	// deleteErr: Delete answers "still in progress", the way a multi-stage delegated delete does while its
	// attachments are being removed. The external resource therefore still exists, and a nil return (which
	// the runtime reads as "gone") would be the wrong answer.
	p := &dvProbe{handler: h, observation: controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true},
		deleteErr: fmt.Errorf("external resource still present: delete in progress")}

	run := runControllerSeeded(t, p, deleting, func(r *dvRun) bool {
		return p.deleted.Load() > 0 || len(r.cr(t).GetFinalizers()) == 0
	}, 500*time.Millisecond)

	assert.GreaterOrEqual(t, p.deleted.Load(), int32(1), "SUBJECT: a kind that deletes through deleteApiRef must have Delete called")
	assert.Equal(t, []string{dvFinalizer}, run.cr(t).GetFinalizers(),
		"SUBJECT: the finalizer was released while the external resource still exists (orphan)")
	assert.False(t, run.rec.has("DeleteNotDeclared"), "SUBJECT: DeleteNotDeclared on a kind that deletes through deleteApiRef; events=%v", run.rec.reasons())
}

func resyncOr(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return time.Hour
}
