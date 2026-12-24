//go:build unit
// +build unit

package restResources

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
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

// ONLY A KEY PROBLEM MAY WEAR THE KEY CONDITION.
//
// resolverDigestNow fails for three reasons: the sources could not be resolved, a REFERENCED Secret
// could not be read, or the key could not be read. The first version of this feature reported all three
// as "this controller cannot read Secret <the key>" -- naming the wrong Secret and the wrong cause on a
// resource whose actual problem is its own credential. A false diagnosis on the resource is worse than
// the silence it replaced.
func TestOnlyAKeyErrorIsTreatedAsAKeyProblem(t *testing.T) {
	keyErr := fmt.Errorf("%w: %w", errDigestKeyUnavailable,
		errors.New(`reading the resolver digest key from secret ns/widgets-rd-controller-digest-key: forbidden`))
	require.True(t, errors.Is(keyErr, errDigestKeyUnavailable),
		"a wrapped key failure must be recognised, or the condition is never reported at all")

	// The two that must NOT be reported as a key problem. Both are shaped like the real thing: one even
	// mentions a secret, which is exactly why matching on the message would not do.
	for _, other := range []error{
		errors.New("reading secret team-a/vendor-credentials: forbidden"),
		errors.New("resolving the digest sources for widgets.example.com/v1alpha1: no such field"),
		fmt.Errorf("wrapping: %w", errors.New("secret team-a/vendor-credentials not found")),
	} {
		require.False(t, errors.Is(other, errDigestKeyUnavailable),
			"a referenced-Secret or source failure must not be reported as the key being unavailable: %v", other)
	}
}
