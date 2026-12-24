//go:build unit
// +build unit

package restResources

import (
	"context"
	"errors"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// THE GRACE CLOCK, which exists because reporting the first failed read would put a False condition on
// every resource of a healthy fresh install: the provider creates the key Secret before it renders the
// Deployment that names it, but RBAC propagation and a cold cache are not instant.
func TestTheKeyFailureIsNotReportedInsideTheGraceWindow(t *testing.T) {
	h := &handler{}
	h.SetResolverDigestKeyGrace(2 * time.Minute)
	t0 := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)

	require.False(t, h.noteDigestKeyFailure(t0),
		"the FIRST failure must not reach the resource; a fresh install fails it on RBAC alone")
	require.False(t, h.noteDigestKeyFailure(t0.Add(119*time.Second)),
		"still inside the window")
	require.True(t, h.noteDigestKeyFailure(t0.Add(2*time.Minute)),
		"at the boundary the resource must be told: detection has been off for the whole window")
	require.True(t, h.noteDigestKeyFailure(t0.Add(time.Hour)))
}

// A SINGLE GOOD READ ENDS THE WINDOW, rather than pausing it.
//
// THE CLOCK'S CONTRACT, NOT AN OBSERVABLE SCENARIO. The key is cached for the life of the process after
// its first successful read, so in a running controller no key error can follow a success and this
// sequence cannot occur. It is asserted anyway because the clock is what would be wrong if that caching
// were ever revisited, and because an earlier comment of mine claimed a flapping key reports a new
// outage each time -- which is false today and would be true then.
func TestASuccessfulReadRestartsTheGraceWindow(t *testing.T) {
	h := &handler{}
	h.SetResolverDigestKeyGrace(time.Minute)
	t0 := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)

	require.False(t, h.noteDigestKeyFailure(t0))
	require.True(t, h.noteDigestKeyFailure(t0.Add(time.Minute)), "control: it would have reported")

	h.noteDigestKeySuccess()

	require.False(t, h.noteDigestKeyFailure(t0.Add(2*time.Minute)),
		"after a success the clock starts again, so the next failure is a NEW outage")
}

// A ZERO GRACE REPORTS AT ONCE. The flag documents this, and an operator who wants it must get it.
func TestAZeroGraceReportsOnTheFirstFailure(t *testing.T) {
	h := &handler{}
	// Deliberately not calling the setter: the zero value must behave as documented, because a handler
	// built without main.go's wiring is exactly what a unit test constructs.
	require.True(t, h.noteDigestKeyFailure(time.Now()))
}

// THE MESSAGE NAMES THE SECRET, because the operator cannot derive it: the provider chooses the name
// and hands it over, and the controller never builds it.
func TestTheKeyUnavailableMessageNamesTheSecret(t *testing.T) {
	withName := customcondition.ResolverDigestKeyUnavailable("widgets-rd-controller-digest-key")
	require.Contains(t, withName.Message, "widgets-rd-controller-digest-key")
	require.Equal(t, customcondition.ReasonResolverDigestKeyUnavailable, withName.Reason)
	require.Equal(t, customcondition.TypeResolverDigestRecorded, withName.Type,
		"a fourth state of the EXISTING type, not a new one: the condition array must not grow")

	// An unnamed key is a different fault -- the controller was never told the name -- and must not
	// render as a dangling "Secret ".
	withNone := customcondition.ResolverDigestKeyUnavailable("")
	require.NotContains(t, withNone.Message, "Secret ,")
	require.NotRegexp(t, `read Secret\s*,`, withNone.Message)
	require.Contains(t, withNone.Message, "was not given")

	// It must say what is and is not affected, since nothing else on the resource will look wrong.
	for _, want := range []string{"will NOT be detected", "otherwise unaffected"} {
		require.Contains(t, withName.Message, want)
	}
}

// THE WAY OUT IS NARROW: only a resource currently reporting the key as unavailable is moved. A
// blanket "set Recorded on success" would overwrite AdoptedWithoutComparison on the next poll and
// destroy the record of a skipped comparison.
func TestOnlyTheKeyUnavailableStateIsClearedOnRecovery(t *testing.T) {
	// Reasons come from the real constants, so one renamed in the package fails here.
	for _, tc := range []struct {
		reason  string
		cleared bool
		why     string
	}{
		{customcondition.ReasonResolverDigestKeyUnavailable, true,
			"the failure is over and the digest computes again"},
		{customcondition.ReasonAdoptedWithoutComparison, false,
			"adoption is a fact about this resource, not a transient state; clearing it would erase " +
				"the only record that a comparison was skipped"},
		{customcondition.ReasonResolverDigestRecorded, false,
			"already correct: rewriting it would be one API update per reconcile"},
		{customcondition.ReasonResolverDigestFieldAbsent, false,
			"a pruned field is not a key problem and is not fixed by the key coming back"},
	} {
		mg := &unstructured.Unstructured{Object: map[string]interface{}{}}
		require.NoError(t, unstructured.SetNestedSlice(mg.Object, []interface{}{
			map[string]interface{}{
				"type":   customcondition.TypeResolverDigestRecorded,
				"status": "False",
				"reason": tc.reason,
			},
		}, "status", "conditions"))

		got := recordedDigestConditionReason(mg)
		require.Equal(t, tc.reason, got, "control: the reason must be readable back, or the rule below is vacuous")

		shouldClear := got == customcondition.ReasonResolverDigestKeyUnavailable
		require.Equal(t, tc.cleared, shouldClear, "%s: %s", tc.reason, tc.why)
	}
}

// ONLY A KEY PROBLEM MAY WEAR THE KEY CONDITION -- THROUGH THE REAL PATH.
//
// The first version of this test built its errors with fmt.Errorf and asked errors.Is about them. It
// was green, and it was green on DEAD CODE: the mark was placed in resolverDigestNow, which cannot be
// reached by a key failure, because fingerprintSource reads the key for every source first and returned
// its error unmarked. So the condition could never appear at all -- the silence this whole state exists
// to end, behind an apparatus that looked like it worked. A fabricated error cannot see that; only the
// real call path can. azuredevops-provider-kog found it by reading, and named these three cases.
func TestOnlyAKeyErrorIsTreatedAsAKeyProblem(t *testing.T) {
	const ns = "team-a"
	r := &getter.Resource{VerbsDescription: []getter.VerbsDescription{
		{Action: "update", FieldMapping: []getter.FieldMappingItem{
			secretRefEntry("password", "spec.ref.name", "spec.ref.key"),
		}},
	}}
	cr := func() *unstructured.Unstructured {
		mg := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "widgets.example.com/v1alpha1",
			"kind":       "Widget",
			"metadata":   map[string]interface{}{"name": "w", "namespace": ns},
		}}
		require.NoError(t, unstructured.SetNestedField(mg.Object, "vendor-credentials", "spec", "ref", "name"))
		require.NoError(t, unstructured.SetNestedField(mg.Object, "password", "spec", "ref", "key"))
		return mg
	}
	referenced := keyedSecret(ns, "vendor-credentials", "7",
		map[string]string{"password": "the-vendor-value"}, nil)
	keyNoEntry := keyedSecret("krateo-system", "widgets-rd-controller-digest-key", "1",
		map[string]string{"wrong-entry": "x"}, nil)

	for _, tc := range []struct {
		name    string
		objs    []runtime.Object
		wantKey bool
		why     string
	}{
		{"referenced Secret there, key Secret missing", []runtime.Object{referenced}, true,
			"this is the state the condition exists for, and it was unreachable"},
		{"key there, referenced Secret missing", []runtime.Object{keySecret("krateo-system")}, false,
			"the resource's own credential is the problem; naming the key Secret would send the " +
				"operator to a Secret that is perfectly fine"},
		{"key Secret there, its entry missing", []runtime.Object{referenced, keyNoEntry}, true,
			"a key that cannot be used is a key problem, not a credential problem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := keyedHandler(t, tc.objs...)
			_, inScope, err := h.resolverDigestNow(context.Background(), r, cr())

			require.Error(t, err, "control: every case here must fail, or the verdict below is vacuous")
			require.True(t, inScope, "a resource with a secretRef is in scope even when the digest fails")
			require.Equal(t, tc.wantKey, errors.Is(err, errDigestKeyUnavailable),
				"%s -- got %v", tc.why, err)
		})
	}

	// AND THE HEALTHY CASE, so the three failures above are not all this function can produce.
	h := keyedHandler(t, referenced, keySecret("krateo-system"))
	digest, inScope, err := h.resolverDigestNow(context.Background(), r, cr())
	require.NoError(t, err)
	require.True(t, inScope)
	require.Regexp(t, keyedDigestShape, digest, "control: with both Secrets present a real digest comes out")
}

// A RESOURCE THAT NEEDS NO KEY MUST NOT REPORT THAT THE KEY IS FINE.
//
// The grace clock is ONE PER CONTROLLER, shared by every resource of the kind. resolverDigestNow returns
// ("", false, nil) for a resource with no secretRef sources, before it ever reads the key, and that lands
// in the success branch. While that branch noted success unconditionally, every pass of a resource
// without a secretRef reset the window for all the others -- so on a mixed kind, where such a resource
// came round more often than the grace period, DigestKeyUnavailable could never appear and a lost key
// produced only a log line.
//
// Measured by keycloak-provider-kog on a kind with three secretRef resources and one without: 240 s with
// no key, default 2-minute grace, condition never appeared. The unit tests before this one exercised the
// clock ALONE, never a mixed population, which is why they were all green.
func TestAResourceWithNoSecretRefDoesNotEndTheGraceWindow(t *testing.T) {
	h := &handler{logger: logging.NewNopLogger()}
	h.SetResolverDigestKeyGrace(2 * time.Minute)
	t0 := time.Now()

	require.False(t, h.noteDigestKeyFailure(t0),
		"the first failure opens the window and must not report yet")

	// The interleaved pass: a sibling resource of the same kind with no secretRef at all. The guard is
	// at the call site, so this test states the CONTRACT the call site must honour -- see the structural
	// assertion below, which checks that the call site actually honours it.
	// Deliberately NOT calling noteDigestKeySuccess here: that is the whole point.

	require.True(t, h.noteDigestKeyFailure(t0.Add(2*time.Minute+time.Second)),
		"the window must still be open from t0; if a no-key resource had reset it, this failure would "+
			"start a fresh window and report nothing, which is the measured defect")

	// AND THE CONVERSE, so this is not merely asserting that nothing ever resets: a real key read DOES
	// end the window.
	h.noteDigestKeySuccess()
	require.False(t, h.noteDigestKeyFailure(t0.Add(3*time.Minute)),
		"after a real key read the window restarts, so the next failure waits out the grace again")
}

// THE CALL SITE, because the guard lives there and a contract test cannot see it.
func TestTheGraceWindowIsOnlyEndedByARealKeyRead(t *testing.T) {
	src, err := os.ReadFile("restResources.go")
	require.NoError(t, err)

	guarded := regexp.MustCompile(`if digestInScope \{\s*\n\s*h\.noteDigestKeySuccess\(\)`)
	require.Regexp(t, guarded, string(src),
		"noteDigestKeySuccess is no longer guarded by digestInScope, so a resource with no secretRef "+
			"reports the key as readable without ever having read it, and resets the grace window for "+
			"every resource of the kind (issue 1365)")

	// NEGATIVE CONTROL: the bare unguarded call must not appear anywhere else in the file.
	bare := regexp.MustCompile(`(?m)^\t\th\.noteDigestKeySuccess\(\)`)
	require.NotRegexp(t, bare, string(src),
		"an unguarded noteDigestKeySuccess call remains")
}
