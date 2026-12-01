//go:build unit || integration

package restResources

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/pb33f/libopenapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic/fake"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	rtcondition "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
)

// #1050. A spec edit a kind cannot apply used to leave Ready=True/Available and stamped observedGeneration at
// the new generation. These drive the REAL finishObservation (the tail of Observe, where the check and the
// stamp live) and the real Update/Create recorders against a fake apiserver, reading every verdict back out
// of the stored object. The vendor and the OAS-driven head of Observe are not needed: the head only decides
// that the comparison agreed, which finishObservation takes as an input.

const specChangeWidgetName = "w1"

type scEnv struct {
	t    *testing.T
	h    *handler
	dyn  *fake.FakeDynamicClient
	cs   *clientSet
	info *getter.Info
}

type scKind struct {
	// actions the RestDefinition declares (and the runtime is told about).
	actions      []string
	compareScope string
	identifiers  []string
	// updateBody are the top-level properties of the update verb's request body.
	updateBody []string
}

func newSCEnv(t *testing.T, k scKind, spec map[string]interface{}, annotations map[string]string) *scEnv {
	t.Helper()
	mg := driftMG(1, annotations)
	require.NoError(t, unstructured.SetNestedMap(mg.Object, spec, "spec"))
	// Seeded so assertSyncedNotFailed has something to read: see its comment. The runtime owns Synced,
	// not this handler, so a fixture that never sets it makes "Synced is untouched" true by construction.
	require.NoError(t, unstructuredtools.SetConditions(mg, metav1.Condition{
		Type:               rtcondition.TypeSynced,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             "ReconcileSuccess",
	}), "SETUP: seeding Synced")
	h, dyn := driftHandler(t, mg)
	h.eventRecorder = event.NewNopRecorder()
	h.logger = logging.NewNopLogger()

	res := getter.Resource{CompareScope: k.compareScope, Identifiers: k.identifiers}
	for _, a := range k.actions {
		res.VerbsDescription = append(res.VerbsDescription, getter.VerbsDescription{Action: a, Method: "PUT", Path: "/w"})
	}
	verbs, err := getter.DeclaredVerbsOf(res)
	require.NoError(t, err, "SETUP: the fixture's verbsDescription must map")
	h.SetDeclaredVerbs(verbs)

	props := ""
	for _, p := range k.updateBody {
		props += fmt.Sprintf("                %s: {type: string}\n", p)
	}
	doc, err := libopenapi.NewDocument([]byte(`
openapi: 3.0.3
info: {title: w, version: "1.0"}
paths:
  /w:
    put:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
` + props + `
      responses: {"200": {description: ok}}
`))
	require.NoError(t, err)
	model, errs := doc.BuildV3Model()
	require.Empty(t, errs)
	info := &getter.Info{URL: "doc", Resource: res}
	cs := newClientSetWithClients(info, map[string]restclient.UnstructuredClientInterface{
		"doc": &restclient.UnstructuredClient{DocScheme: model},
	})
	return &scEnv{t: t, h: h, dyn: dyn, cs: cs, info: info}
}

func (e *scEnv) cr() *unstructured.Unstructured {
	e.t.Helper()
	got, err := e.dyn.Resource(widgetGVR).Namespace("default").Get(context.Background(), specChangeWidgetName, metav1.GetOptions{})
	require.NoError(e.t, err, "SETUP: the seeded object must be readable")
	return got
}

// create is what Create does after the POST lands: record the applied spec.
func (e *scEnv) create() {
	e.t.Helper()
	cr := e.cr()
	e.h.recordAppliedSpec(context.Background(), cr, nil, e.h.logger)
	require.Contains(e.t, e.cr().GetAnnotations(), annotationAppliedSpecDigest,
		"SETUP: the create recorded no digest, so nothing below is about an edit")
}

// edit is a user's `kubectl patch`: a new spec value and a generation bump, nothing else.
func (e *scEnv) edit(field, value string, generation int64) {
	e.t.Helper()
	cr := e.cr()
	require.NoError(e.t, unstructured.SetNestedField(cr.Object, value, "spec", field))
	cr.SetGeneration(generation)
	_, err := e.dyn.Resource(widgetGVR).Namespace("default").Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(e.t, err)
}

func (e *scEnv) observe() controllerObs {
	e.t.Helper()
	obs, err := e.h.finishObservation(context.Background(), e.cr(), e.cs, e.info, true, e.h.logger)
	require.NoError(e.t, err)
	return controllerObs{ResourceExists: obs.ResourceExists, ResourceUpToDate: obs.ResourceUpToDate}
}

type controllerObs struct{ ResourceExists, ResourceUpToDate bool }

func (e *scEnv) ready() *metav1.Condition {
	for _, c := range unstructuredtools.GetConditions(e.cr()) {
		if c.Type == rtcondition.TypeReady {
			c := c
			return &c
		}
	}
	return nil
}

func (e *scEnv) observedGeneration() int64 {
	g, _ := observedGenerationOf(e.t, e.cr())
	return g
}

var noUpdateKind = scKind{actions: []string{"get", "create", "delete"}, compareScope: compareScopeIdentifiersAndStatus, identifiers: []string{"name"}}

// SUBJECT A: no update verb, spec edited after create.
func TestSpecEditOnAKindWithNoUpdateVerbReportsSpecChangeNoUpdateVerb(t *testing.T) {
	e := newSCEnv(t, noUpdateKind, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.create()
	e.observe()
	require.Equal(t, int64(1), e.observedGeneration(),
		"SETUP: the pre-edit observe must stamp generation 1, or 'not advanced' below proves nothing")

	e.edit("retention", "90d", 2)
	obs := e.observe()

	ready := e.ready()
	require.NotNil(t, ready, "SETUP: no Ready condition persisted")
	assert.Equal(t, customcondition.ReasonSpecChangeNoUpdateVerb, ready.Reason, "SUBJECT: reason; message=%q", ready.Message)
	assert.Equal(t, "SpecChangeNoUpdateVerb", ready.Reason, "the wire literal is a cross-repo contract")
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assertSyncedNotFailed(t, e)
	assert.Contains(t, ready.Message, "spec.retention", "the message must name the changed field")
	assert.Contains(t, ready.Message, "declares no update verb")
	assert.Contains(t, ready.Message, "revert the change or declare one in the RestDefinition")
	assert.NotContains(t, ready.Message, "compareScope", "the no-update cause must not read as the compareScope cause")
	assert.True(t, obs.ResourceUpToDate, "nothing an update could do; also what keeps the runtime from overwriting Ready")
	assert.Equal(t, int64(1), e.observedGeneration(), "SUBJECT: observedGeneration advanced to a generation whose change was never sent")
	assert.NotContains(t, e.cr().GetAnnotations()[annotationAppliedSpecDigest], "90d", "the annotation must hold digests, never values")
}

// SUBJECT B: update declared, but the edited field is outside compareScope AND outside the update body.
func TestSpecEditOutsideCompareScopeAndUpdateBodyReportsTheCompareScopeRemedy(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}, updateBody: []string{"name"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.create()
	e.observe()
	require.Equal(t, int64(1), e.observedGeneration(), "SETUP: pre-edit stamp")

	e.edit("retention", "90d", 2)
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonSpecChangeOutsideCompareScope, ready.Reason, "SUBJECT: reason; message=%q", ready.Message)
	assert.Equal(t, "SpecChangeOutsideCompareScope", ready.Reason, "the wire literal is a cross-repo contract")
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assertSyncedNotFailed(t, e)
	assert.Contains(t, ready.Message, "spec.retention")
	assert.Contains(t, ready.Message, "is outside this kind's compareScope, so the change is never compared; revert it or widen compareScope")
	assert.NotContains(t, ready.Message, "no update verb", "an update IS declared; the remedies differ")
	assert.Equal(t, int64(1), e.observedGeneration(), "SUBJECT: the stamp must be withheld")
}

// Several dropped fields: the message pluralises, names every field spec.-prefixed and comma-joined, and each
// cause still picks its own reason.
func TestSpecChangeNamesEveryDroppedFieldAndPluralises(t *testing.T) {
	spec := map[string]interface{}{"name": "n", "retention": "30d", "tier": "gold"}
	edit := func(e *scEnv) {
		e.edit("retention", "90d", 2)
		e.edit("tier", "silver", 3)
		e.observe()
	}

	e := newSCEnv(t, noUpdateKind, spec, nil)
	e.create()
	e.observe()
	edit(e)
	ready := e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonSpecChangeNoUpdateVerb, ready.Reason, "message=%q", ready.Message)
	assert.Contains(t, ready.Message, "spec.retention, spec.tier changed at generation 3")
	assertSyncedNotFailed(t, e)

	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}, updateBody: []string{"name"}}
	e2 := newSCEnv(t, k, spec, nil)
	e2.create()
	e2.observe()
	edit(e2)
	ready = e2.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonSpecChangeOutsideCompareScope, ready.Reason, "message=%q", ready.Message)
	assert.Contains(t, ready.Message, "spec.retention, spec.tier changed at generation 3; spec.retention, spec.tier are outside this kind's compareScope")
	assertSyncedNotFailed(t, e2)
}

// isSpecChangeReason is true for either of the two #1050 reasons.
func isSpecChangeReason(r string) bool {
	return r == customcondition.ReasonSpecChangeNoUpdateVerb || r == customcondition.ReasonSpecChangeOutsideCompareScope
}

// assertSyncedNotFailed: the reconcile succeeded, so this path must not turn Synced into a failure. It reads the
// stored object, so a Synced=False written anywhere on the way would show.
// assertSyncedNotFailed pins the asymmetry this condition exists for: a dropped spec edit is reported on
// Ready, and Synced keeps saying the reconcile succeeded, because it did -- nothing failed.
//
// THE PRECONDITION IS ASSERTED, NOT ASSUMED. newSCEnv seeds Synced=True, so the loop below always has a
// condition to inspect. Without that seed this helper iterated a CR that carries no Synced condition at
// all: the body never ran, every caller passed, and a path that set Synced=False would not have been
// caught. A guard that cannot fail reports success, so the "found" requirement is the load-bearing line.
func assertSyncedNotFailed(t *testing.T, e *scEnv) {
	t.Helper()
	found := false
	for _, c := range unstructuredtools.GetConditions(e.cr()) {
		if c.Type == rtcondition.TypeSynced {
			found = true
			assert.NotEqual(t, metav1.ConditionFalse, c.Status, "Synced must not be failed by a spec change: %+v", c)
		}
	}
	require.True(t, found, "SETUP: no Synced condition on the CR, so this assertion proved nothing")
}

// CLEARS ON REVERT: the case no generation comparison can detect.
func TestRevertingTheSpecClearsTheConditionAndTheStampAdvancesAgain(t *testing.T) {
	e := newSCEnv(t, noUpdateKind, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.create()
	e.observe()
	e.edit("retention", "90d", 2)
	e.observe()
	require.Equal(t, customcondition.ReasonSpecChangeNoUpdateVerb, e.ready().Reason, "SETUP: the condition must exist before it can clear")

	e.edit("retention", "30d", 3) // generation 3, spec identical to what was applied
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason), "SUBJECT: the condition survived a revert")
	assert.Equal(t, rtcondition.Available().Reason, ready.Reason)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, int64(3), e.observedGeneration(), "SUBJECT: observedGeneration must advance again once the spec matches what was applied")
}

// CONTROL (load-bearing): a kind that CAN apply the change behaves as before. Update carries the field, the
// comparison does not cover it. Observe must not report it, and must stamp.
func TestControlAKindThatCanApplyTheChangeIsNotReported(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}, updateBody: []string{"name", "retention"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.create()
	e.observe()
	require.Equal(t, int64(1), e.observedGeneration(), "SETUP: pre-edit stamp")

	e.edit("retention", "90d", 2)
	// Observe lands in the window between the edit and the update the runtime dispatches for it.
	e.observe()
	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason),
		"CONTROL: a kind whose update body carries the field was reported as dropping it; message=%q", ready.Message)
	assert.Equal(t, int64(2), e.observedGeneration(), "CONTROL: observedGeneration must be stamped exactly as before")

	// The update goes out and records what it sent; the next observe is still silent.
	e.h.recordAppliedSpec(context.Background(), e.cr(), e.h.updateCarriedField(context.Background(), e.cs, &e.info.Resource), e.h.logger)
	e.observe()
	assert.False(t, isSpecChangeReason(e.ready().Reason), "CONTROL: after the update recorded")
	assert.Equal(t, int64(2), e.observedGeneration())
	assert.NotContains(t, e.cr().GetAnnotations()[annotationAppliedSpecDigest], "90d")
}

// CONTROL: a field the comparison DOES cover (an identifier) is not reported either, and is adopted.
func TestControlACompareCoveredFieldIsNotReported(t *testing.T) {
	e := newSCEnv(t, noUpdateKind, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.create()
	e.observe()
	e.edit("name", "n2", 2) // `name` is an identifier: compared, so the comparison (agreeing) answered for it
	e.observe()
	assert.False(t, isSpecChangeReason(e.ready().Reason), "CONTROL: a covered field must not be reported")
	assert.Equal(t, int64(2), e.observedGeneration())
}

// CONTROL: a no-update kind with NO edit is healthy; the new reason must not fire because a kind cannot update.
func TestControlANoUpdateKindWithNoEditStaysHealthy(t *testing.T) {
	e := newSCEnv(t, noUpdateKind, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.create()
	for i := 0; i < 3; i++ {
		e.observe()
	}
	ready := e.ready()
	require.NotNil(t, ready, "SETUP: no Ready condition persisted")
	assert.Equal(t, rtcondition.Available().Reason, ready.Reason, "CONTROL: a no-update kind nobody edited must stay healthy")
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, int64(1), e.observedGeneration(), "CONTROL: stamped")
	assert.True(t, e.h.updateNotDeclared(), "SETUP: this fixture must be the no-update kind, or the control is not about one")
}

// BASELINE ON UPGRADE: a CR with no recorded digest must not report on its first observe, and records one.
func TestACRWithNoRecordedDigestRecordsABaselineInsteadOfReporting(t *testing.T) {
	// Spec already differs from anything a digest could say; there is simply no digest.
	e := newSCEnv(t, noUpdateKind, map[string]interface{}{"name": "n", "retention": "90d"}, nil)
	require.NotContains(t, e.cr().GetAnnotations(), annotationAppliedSpecDigest, "SETUP: the CR must predate the feature")

	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason), "SUBJECT: the first observe after upgrade reported a change")
	assert.Equal(t, int64(1), e.observedGeneration(), "SUBJECT: and must stamp as before")
	rec, ok := recordedSpecDigests(e.cr())
	require.True(t, ok, "SUBJECT: the first observe must record the baseline")
	assert.Equal(t, specFieldDigests(e.cr()), rec, "the baseline is the CURRENT spec")

	// The baseline is live: an edit AFTER it is detected. (An edit dropped BEFORE the upgrade is the stated limitation.)
	e.edit("retention", "120d", 2)
	e.observe()
	assert.Equal(t, customcondition.ReasonSpecChangeNoUpdateVerb, e.ready().Reason, "the baseline must make later edits detectable")
}

func TestTheDigestIsStableAndNamesOnlyTopLevelFields(t *testing.T) {
	a := driftMG(1, nil)
	b := driftMG(1, nil)
	require.NoError(t, unstructured.SetNestedMap(a.Object, map[string]interface{}{"x": map[string]interface{}{"p": "1", "q": "2"}, "y": "z"}, "spec"))
	require.NoError(t, unstructured.SetNestedMap(b.Object, map[string]interface{}{"y": "z", "x": map[string]interface{}{"q": "2", "p": "1"}}, "spec"))
	assert.Equal(t, specFieldDigests(a), specFieldDigests(b), "key order must not move a digest")
	assert.Equal(t, []string{"x"}, changedSpecFields(map[string]string{"x": "1", "y": "2"}, map[string]string{"x": "9", "y": "2"}))
	assert.Equal(t, []string{"a", "b"}, changedSpecFields(map[string]string{"a": "1"}, map[string]string{"b": "1"}), "added and removed fields count")
}

// THE CALL SITES. A recorder nobody calls reads green on every other test here (the unit tests call it
// themselves), so assert that production does, and that the stamp comes AFTER the check.
func TestTheSpecChangeMachineryIsWiredIntoCreateUpdateAndObserve(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "restResources.go", nil, 0)
	require.NoError(t, err)
	calls := map[string][]string{}
	pos := map[string]token.Pos{}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok {
				if se, ok := ce.Fun.(*ast.SelectorExpr); ok {
					calls[fd.Name.Name] = append(calls[fd.Name.Name], se.Sel.Name)
					pos[fd.Name.Name+"."+se.Sel.Name] = ce.Pos()
				}
			}
			return true
		})
	}
	has := func(fn, callee string) bool {
		for _, c := range calls[fn] {
			if c == callee {
				return true
			}
		}
		return false
	}
	assert.True(t, has("CreateWithResult", "recordAppliedSpec"), "Create must record the applied spec")
	assert.True(t, has("Update", "recordAppliedSpec"), "Update must record the applied spec")
	assert.True(t, has("Observe", "finishObservation"), "Observe must reach finishObservation")
	require.True(t, has("finishObservation", "assessSpecChange"), "finishObservation must run the spec-change check")
	require.True(t, has("finishObservation", "SetObservedGeneration"))
	assert.Less(t, pos["finishObservation.assessSpecChange"], pos["finishObservation.SetObservedGeneration"],
		"the check must run before the stamp, so a reported state returns without stamping")
	assert.True(t, strings.HasPrefix(annotationAppliedSpecDigest, "krateo.io/"))
}
