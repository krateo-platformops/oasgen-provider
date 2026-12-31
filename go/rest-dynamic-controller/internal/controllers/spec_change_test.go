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

	"github.com/pb33f/libopenapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic/fake"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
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
	// response is the body the observe is told the vendor returned (#1064). It defaults to the identifiers, so
	// the pre-#1064 tests keep meaning what they meant.
	response map[string]interface{}
	events   *recordingEvents
}

type scKind struct {
	// actions the RestDefinition declares (and the runtime is told about).
	actions      []string
	compareScope string
	identifiers  []string
	// updateBody are the top-level properties of the update verb's request body.
	updateBody []string
	// getParam, when set, makes the get verb `GET /w/{getParam}`: the observe request is addressed by that path
	// parameter, which a spec field of the same name fills. Comma-separated names give several path parameters
	// (`GET /w/{a}/{b}`), the shape of a kind whose whole spec addresses its get.
	getParam string
	// requirePresent are the RestDefinition's requirePresentFields.
	requirePresent []string
}

// getPath is the get verb's path: one `{param}` segment per comma-separated getParam name.
func (k scKind) getPath() string {
	p := "/w"
	for _, n := range strings.Split(k.getParam, ",") {
		p += "/{" + n + "}"
	}
	return p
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
	evs := &recordingEvents{}
	h.eventRecorder = evs
	h.logger = logging.NewNopLogger()

	res := getter.Resource{CompareScope: k.compareScope, Identifiers: k.identifiers, RequirePresentFields: k.requirePresent}
	for _, a := range k.actions {
		vd := getter.VerbsDescription{Action: a, Method: "PUT", Path: "/w"}
		if a == "get" && k.getParam != "" {
			vd = getter.VerbsDescription{Action: a, Method: "GET", Path: k.getPath()}
		}
		res.VerbsDescription = append(res.VerbsDescription, vd)
	}
	verbs, err := getter.DeclaredVerbsOf(res)
	require.NoError(t, err, "SETUP: the fixture's verbsDescription must map")
	h.SetDeclaredVerbs(verbs)

	props := ""
	for _, p := range k.updateBody {
		props += fmt.Sprintf("                %s: {type: string}\n", p)
	}
	getDoc := ""
	if k.getParam != "" {
		getDoc = "  " + k.getPath() + ":\n    get:\n      parameters:\n"
		for _, n := range strings.Split(k.getParam, ",") {
			getDoc += "        - {name: " + n + ", in: path, required: true, schema: {type: string}}\n"
		}
		getDoc += "      responses: {\"200\": {description: ok}}\n"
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
` + getDoc))
	require.NoError(t, err)
	model, errs := doc.BuildV3Model()
	require.Empty(t, errs)
	info := &getter.Info{URL: "doc", Resource: res}
	cs := newClientSetWithClients(info, map[string]restclient.UnstructuredClientInterface{
		"doc": &restclient.UnstructuredClient{DocScheme: model},
	})
	resp := map[string]interface{}{}
	for _, id := range k.identifiers {
		resp[id] = "x"
	}
	return &scEnv{t: t, h: h, dyn: dyn, cs: cs, info: info, response: resp, events: evs}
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
	obs, err := e.h.finishObservation(context.Background(), e.cr(), e.cs, e.info, true, e.response, "get", e.h.logger)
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
	t.Attr("okf-feature", "unfixable-drift")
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
	t.Attr("okf-feature", "unfixable-drift")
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

// infoCapture records Info lines; every other level is a no-op.
type infoCapture struct {
	logging.Logger
	lines *[]string
}

func (c infoCapture) Info(msg string, kv ...any) { *c.lines = append(*c.lines, msg) }

// ---- #1064: covered must mean "the comparison looked at it".

// observeWarnings returns every Warning event recorded so far. The "carried but unconfirmable" event (#1069) was removed
// (it was unreachable on the normal edit path and false where reachable), so a spec edit must produce none.
func (e *scEnv) observeWarnings() []string {
	var out []string
	for _, ev := range e.events.all() {
		if ev.Type == event.TypeWarning {
			out = append(out, string(ev.Reason)+": "+ev.Message)
		}
	}
	return out
}

// THE CASE THAT WAS IMPOSSIBLE: a no-update kind on the DEFAULT scope. covered was unconditionally true there,
// so SpecChangeNoUpdateVerb's only reporting path was unreachable.
func TestFullSpecNoUpdateKindReportsAnEditToAFieldTheVendorDoesNotReturn(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "delete"}, compareScope: "", identifiers: []string{"name"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.response = map[string]interface{}{"name": "n"} // retention is NOT returned
	e.create()
	e.observe()

	e.edit("retention", "90d", 2)
	obs := e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonSpecChangeNoUpdateVerb, ready.Reason, "SUBJECT (#1064): message=%q", ready.Message)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Contains(t, ready.Message, "spec.retention")
	assert.True(t, obs.ResourceUpToDate)
	assert.Equal(t, int64(1), e.observedGeneration(), "the stamp must be withheld")
	assert.Empty(t, e.observeWarnings(), "a no-update kind reports through the Ready reason, not an event")
}

// NEGATIVE CONTROL: the same kind and edit, but the vendor DOES return the field, so it is compared and the
// comparison (which agreed) answered for it. Without this, "report everything" would pass the test above.
func TestFullSpecFieldTheVendorReturnsStaysSilent(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "delete"}, compareScope: "", identifiers: []string{"name"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.response = map[string]interface{}{"name": "n", "retention": "90d"}
	e.create()
	e.observe()

	e.edit("retention", "90d", 2)
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason), "CONTROL: a compared field was reported; message=%q", ready.Message)
	assert.Equal(t, int64(2), e.observedGeneration())
	assert.Empty(t, e.observeWarnings())
	rec, _ := recordedSpecDigests(e.cr())
	assert.Equal(t, specFieldDigests(e.cr())["retention"], rec["retention"], "CONTROL: the compared field must be adopted")
}

// updatable: the update body SENDS the field and the response does not return it. There is no signal for this
// shape (the "carried but unconfirmable" event of #1069 was removed): no event, no Ready reason, Ready untouched, and the
// field is neither adopted nor reported by Observe (the Update records it).
func TestUpdatableCarriedFieldAbsentFromTheResponseProducesNoSignalAndStaysReady(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: compareScopeUpdatable,
		identifiers: []string{"name"}, updateBody: []string{"name", "token"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "token": "a"}, nil)
	e.response = map[string]interface{}{"name": "n"} // token is write-only: never returned
	e.create()
	e.observe()

	// SETUP CONTROL: the fixture really is the carried-and-unreturned shape, or the assertions below pass
	// because the fixture missed the path.
	carried := func(f string) bool { return f == "name" || f == "token" }
	covered, unreturned, _, void := compareCoveredField(&getter.Resource{CompareScope: compareScopeUpdatable, Identifiers: []string{"name"}},
		carried, compareEvidence{Spec: map[string]interface{}{"name": "n", "token": "b"}, Observed: map[string]interface{}{"name": "n"}})
	require.True(t, unreturned("token"), "SETUP: token must be unreturned")
	require.True(t, carried("token"), "SETUP: token must be carried")
	require.False(t, covered("token"), "SETUP: token must not be covered")
	require.False(t, void, "SETUP: name is returned, so the evidence is not void")
	require.Empty(t, e.observeWarnings(), "SETUP: no warning before the edit")

	e.edit("token", "b", 2)
	obs := e.observe()

	assert.Empty(t, e.observeWarnings(), "SUBJECT: an edit to a carried, unreturned field must produce no event")
	ready := e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status, "Ready must be unaffected; reason=%q", ready.Reason)
	assert.False(t, isSpecChangeReason(ready.Reason), "SUBJECT: no SpecChange* Ready reason; message=%q", ready.Message)
	assert.True(t, obs.ResourceUpToDate)
	assert.Equal(t, int64(2), e.observedGeneration(), "stamped as before: nothing is withheld")

	// Neither adopted nor reported: Observe leaves the digest for the Update to record.
	rec, _ := recordedSpecDigests(e.cr())
	assert.NotEqual(t, specFieldDigests(e.cr())["token"], rec["token"], "the carried field is not adopted by Observe")
	for i := 0; i < 3; i++ {
		e.observe()
	}
	assert.Empty(t, e.observeWarnings(), "still silent on later observes")
}

// ADDRESS FIELDS: the request is built from the field, so it cannot drift undetectably. Reporting it would be
// noise on a structurally safe field (FeedPermission.subjectDescriptor and three more, in the consumer census).
func TestARequestAddressFieldAbsentFromTheResponseReportsNothing(t *testing.T) {
	// fullSpec, NOT updatable: under updatable a carried field is silent either way, so that scope cannot
	// tell the address union from its absence. Under fullSpec an address field must be COVERED (silent) while
	// a non-address absent field falls to `dropped` and REPORTS -- which is the live distinction the union
	// exists for, now that there is no event to observe.
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: "",
		identifiers: []string{"name"}, updateBody: []string{"name"}, getParam: "subjectDescriptor"}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "subjectDescriptor": "a"}, nil)
	e.response = map[string]interface{}{"name": "n"} // the GET never echoes the descriptor it was addressed by
	e.create()
	e.observe()

	e.edit("subjectDescriptor", "b", 2)
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason),
		"SUBJECT: an address field cannot drift undetectably, so it must not be reported; message=%q", ready.Message)
	assert.Empty(t, e.observeWarnings(), "SUBJECT: and no event either")

	// CONTROL, same fixture shape: a field that is absent from the response and NOT in the request address
	// DOES report. Without this the arm above would pass on any fixture that reports nothing at all -- which
	// is exactly what it degenerated into when the unconfirmable event was removed.
	e2 := newSCEnv(t, k, map[string]interface{}{"name": "n", "subjectDescriptor": "a", "region": "eu"}, nil)
	e2.response = map[string]interface{}{"name": "n"}
	e2.create()
	e2.observe()
	e2.edit("region", "eu-2", 2)
	e2.observe()
	r2 := e2.ready()
	require.NotNil(t, r2)
	require.True(t, isSpecChangeReason(r2.Reason),
		"CONTROL: a non-address absent field must report on this very fixture, or the SUBJECT proves nothing; message=%q", r2.Message)
}

// requirePresentFields: its absence is drift by construction, so the comparer DOES look at it.
func TestARequiredPathAbsentFromTheResponseCountsAsCovered(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "delete"}, compareScope: "", identifiers: []string{"name"},
		requirePresent: []string{"retention"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e.response = map[string]interface{}{"name": "n"}
	e.create()
	e.observe()

	e.edit("retention", "90d", 2)
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason), "SUBJECT: a required path was reported; message=%q", ready.Message)
	assert.Empty(t, e.observeWarnings())
	rec, _ := recordedSpecDigests(e.cr())
	assert.Equal(t, specFieldDigests(e.cr())["retention"], rec["retention"], "adopted")

	// CONTROL: the same edit without the declaration reports, so the arm above is the declaration's doing.
	k.requirePresent = nil
	e2 := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d"}, nil)
	e2.response = map[string]interface{}{"name": "n"}
	e2.create()
	e2.observe()
	e2.edit("retention", "90d", 2)
	e2.observe()
	assert.Equal(t, customcondition.ReasonSpecChangeNoUpdateVerb, e2.ready().Reason, "CONTROL")
}

// A vendor that omits a key BECAUSE IT IS EMPTY agrees with a declared empty value (the comparer's own rule).
func TestAFieldDeclaredEmptyAndOmittedByTheVendorIsNotReported(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "delete"}, compareScope: "", identifiers: []string{"name"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "tags": "x"}, nil)
	e.response = map[string]interface{}{"name": "n"}
	e.create()
	e.observe()

	e.edit("tags", "", 2)
	e.observe()

	assert.False(t, isSpecChangeReason(e.ready().Reason), "SUBJECT: an emptied field the vendor omits was reported")
	assert.Empty(t, e.observeWarnings())
}

// THE VOID. A response that shares NO top-level key with the spec is a mapping or transform problem, not N
// dropped edits. Reporting on it would turn every changed field red at once on a kind that looks fine.
func TestAResponseReturningNoCandidateFieldIsAVoidInstrumentNotAReport(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: "", identifiers: []string{"name"},
		updateBody: []string{"token"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d", "token": "a"}, nil)
	e.response = map[string]interface{}{"data": map[string]interface{}{"name": "n"}} // nothing lines up
	var lines []string
	e.h.logger = infoCapture{Logger: logging.NewNopLogger(), lines: &lines}
	e.create()
	e.observe()

	e.edit("retention", "90d", 2) // not carried: would be SpecChangeOutsideCompareScope
	e.edit("token", "b", 3)       // carried, unreturned
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason), "SUBJECT: reported on an unreadable response; message=%q", ready.Message)
	assert.Empty(t, e.observeWarnings(), "SUBJECT: event emitted on an unreadable response")
	found := false
	for _, l := range lines {
		found = found || strings.Contains(l, "unreadable instrument, NOT evidence")
	}
	assert.True(t, found, "SUBJECT: the VOID must say so in the log; lines=%v", lines)
	rec, _ := recordedSpecDigests(e.cr())
	assert.NotEqual(t, specFieldDigests(e.cr())["retention"], rec["retention"], "the digest must be left alone so the next pass re-evaluates")

	// And it recovers: once the response is readable the withheld edit reports.
	e.response = map[string]interface{}{"name": "n"}
	e.observe()
	assert.True(t, isSpecChangeReason(e.ready().Reason), "the withheld verdict must come back when the evidence is usable")
}

// THE VOID'S OTHER BRANCH, and the one that stops it being a blanket escape. Under identifiersAndStatus a
// field outside the scope BY DESIGN is reported without consulting the response at all: the scope already
// says the comparison never looks at it. So that verdict does not rest on the response's silence and must
// survive the VOID. A guard written as "void -> skip everything" would silence it, which is why this test
// exists next to the fullSpec one rather than being assumed from it.
func TestTheVoidDoesNotSilenceAVerdictThatDoesNotRestOnTheResponse(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}, updateBody: []string{"token"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d", "token": "a"}, nil)
	e.response = map[string]interface{}{"data": map[string]interface{}{"name": "n"}} // VOID: nothing lines up
	var lines []string
	e.h.logger = infoCapture{Logger: logging.NewNopLogger(), lines: &lines}
	e.create()
	e.observe()

	// `retention` is outside identifiers+status, so it is not a candidate and not `unreturned`.
	e.edit("retention", "90d", 2)
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonSpecChangeOutsideCompareScope, ready.Reason,
		"SUBJECT: the VOID silenced a verdict that never consulted the response; message=%q", ready.Message)

	// SETUP CONTROL: the evidence really was void on this pass, or the subject above proves nothing -- it
	// would just be the ordinary reporting path with a readable response. Asserted on the return value, NOT on
	// the log: the log is gated on something being withheld, and nothing is here (`retention` is not a candidate).
	_, _, _, void := compareCoveredField(&getter.Resource{CompareScope: compareScopeIdentifiersAndStatus, Identifiers: []string{"name"}},
		func(f string) bool { return f == "token" },
		compareEvidence{Spec: map[string]interface{}{"name": "n", "retention": "90d", "token": "a"},
			Observed: map[string]interface{}{"data": map[string]interface{}{"name": "n"}}})
	require.True(t, void, "SETUP: the evidence was NOT void, so this test did not exercise the guard")
	for _, l := range lines {
		assert.NotContains(t, l, "unreadable instrument, NOT evidence", "nothing was withheld, so there is nothing to warn about")
	}
}

// CONTROL that keeps the VOID honest: one candidate field IS returned, so the evidence is usable and the other
// changed fields report as before.
func TestAResponseReturningOneCandidateFieldStillReports(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: "", identifiers: []string{"name"},
		updateBody: []string{"token"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d", "token": "a"}, nil)
	e.response = map[string]interface{}{"name": "n"} // ONE candidate returned
	e.create()
	e.observe()

	e.edit("retention", "90d", 2)
	e.edit("token", "b", 3)
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.Equal(t, customcondition.ReasonSpecChangeOutsideCompareScope, ready.Reason, "CONTROL: message=%q", ready.Message)
	assert.Empty(t, e.observeWarnings(), "the carried field (token) has no signal; only retention reports, as a Ready reason")
}

// AN ADDRESS-ONLY KIND IS NOT A VOID. Every candidate field is a path parameter of the get (the fleet's
// Workflow: owner, repo, workflow_id), so none is ever echoed back, yet every one is legitimately looked at.
// The guard still says VOID (the response returned none of them); the log is gated on something being
// WITHHELD, and an address-only kind withholds nothing.
func TestAnAddressOnlyKindIsVoidButHasNothingToWarnAbout(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: "", identifiers: []string{"workflow_id"},
		updateBody: []string{"owner", "repo", "workflow_id"}, getParam: "owner,repo,workflow_id"}
	e := newSCEnv(t, k, map[string]interface{}{"owner": "o", "repo": "r", "workflow_id": "1"}, nil)
	e.response = map[string]interface{}{"name": "ci"} // returns none of the spec keys
	var lines []string
	e.h.logger = infoCapture{Logger: logging.NewNopLogger(), lines: &lines}
	e.create()
	e.observe()

	e.edit("repo", "r2", 2)
	e.observe()

	for _, l := range lines {
		assert.NotContains(t, l, "unreadable instrument, NOT evidence", "SUBJECT: cry-wolf VOID on an address-only kind")
	}
	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason), "SUBJECT: reported; message=%q", ready.Message)
	assert.Empty(t, e.observeWarnings(), "SUBJECT: event emitted")

	// SETUP CONTROL: the fixture really is address-only. Every spec field is covered, none is returned, and
	// the guard saw all three candidates.
	ev := compareEvidence{
		Spec:     map[string]interface{}{"owner": "o", "repo": "r2", "workflow_id": "1"},
		Observed: map[string]interface{}{"name": "ci"},
		Address:  func(f string) bool { return f == "owner" || f == "repo" || f == "workflow_id" },
	}
	res := &getter.Resource{CompareScope: ""}
	covered, unreturned, candidates, void := compareCoveredField(res, func(string) bool { return true }, ev)
	require.Equal(t, 3, candidates, "SETUP: three candidates")
	for f := range ev.Spec {
		require.True(t, covered(f), "SETUP: %s must read as covered", f)
		require.False(t, unreturned(f), "SETUP: %s must not be unreturned", f)
		_, returned := ev.Observed[f]
		require.False(t, returned, "SETUP: %s must not be returned", f)
	}
	assert.True(t, void, "SETUP: the response returned none of the candidates, so the state is void; the log gate, not the state, is under test")
}

// THE CASE THAT REFUTED "count looked as evidence": an unreadable response on a kind with one
// requirePresentFields candidate. looked() is true for the required field on ANY response, so a guard built on
// it could never be void here and every other field would report at once. It must stay VOID, withhold the
// others, and say so.
func TestAnUnreadableResponseOnAKindWithARequiredFieldIsStillVoid(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: "", identifiers: []string{"name"},
		updateBody: []string{"token"}, requirePresent: []string{"retention"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "retention": "30d", "token": "a", "region": "eu"}, nil)
	e.response = map[string]interface{}{"data": map[string]interface{}{"name": "n"}} // nothing lines up
	var lines []string
	e.h.logger = infoCapture{Logger: logging.NewNopLogger(), lines: &lines}
	e.create()
	e.observe()

	e.edit("token", "b", 2)   // carried, unreturned
	e.edit("region", "us", 3) // neither: would be SpecChangeOutsideCompareScope
	e.observe()

	ready := e.ready()
	require.NotNil(t, ready)
	assert.False(t, isSpecChangeReason(ready.Reason), "SUBJECT: reported on an unreadable response; message=%q", ready.Message)
	assert.Empty(t, e.observeWarnings(), "SUBJECT: event emitted on an unreadable response")
	found := false
	for _, l := range lines {
		found = found || strings.Contains(l, "unreadable instrument, NOT evidence")
	}
	assert.True(t, found, "SUBJECT: the VOID must say so in the log; lines=%v", lines)
	rec, _ := recordedSpecDigests(e.cr())
	assert.NotEqual(t, specFieldDigests(e.cr())["region"], rec["region"], "the withheld digest must be left alone")

	// SETUP CONTROL: the required field really is a candidate that looked() admits, and the guard is void.
	ev := compareEvidence{
		Spec:     map[string]interface{}{"name": "n", "retention": "30d", "token": "b", "region": "us"},
		Observed: map[string]interface{}{"data": map[string]interface{}{"name": "n"}},
	}
	covered, unreturned, _, void := compareCoveredField(&getter.Resource{CompareScope: "", RequirePresentFields: []string{"retention"}},
		func(f string) bool { return f == "token" }, ev)
	require.True(t, covered("retention"), "SETUP: the required field must be covered, or this is not the shape that refuted looked()")
	require.True(t, unreturned("region") && unreturned("token"), "SETUP: the other fields are unreturned")
	require.True(t, void, "SETUP: the guard must be void")
}

// The exact text of the fullSpec remedy for a field that is neither returned nor sent.
func TestFullSpecUnsentUnreturnedFieldMessage(t *testing.T) {
	k := scKind{actions: []string{"get", "create", "update", "delete"}, compareScope: "", identifiers: []string{"name"},
		updateBody: []string{"name"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "region": "eu"}, nil)
	e.response = map[string]interface{}{"name": "n"}
	e.create()
	e.observe()
	e.edit("region", "us", 2)
	e.observe()
	assert.Equal(t, "spec.region changed at generation 2; spec.region is neither returned by the vendor's response nor sent "+
		"by this kind's update, so the change is never compared and never applied; revert it, or -- if the vendor's "+
		"update accepts this field -- declare it in the update body", e.ready().Message)
	assert.Equal(t, customcondition.ReasonSpecChangeOutsideCompareScope, e.ready().Reason)
}
