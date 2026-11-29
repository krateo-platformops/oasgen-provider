//go:build unit

package restResources

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	ucontroller "github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var lagT0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// strandedObject is a CR whose create was dispatched at pending and never recorded an outcome.
func strandedObject(pending time.Time) *unstructured.Unstructured {
	mg := &unstructured.Unstructured{Object: map[string]interface{}{}}
	meta.SetExternalCreatePending(mg, pending)
	return mg
}

var errNoMatch = errors.New("existence check: findby listed successfully but no item matched")

// Before the bound elapses the error is returned exactly as it was: same value, not unanswerable.
func TestNoMatchWithinTheLagIsTheExistingError(t *testing.T) {
	mg := strandedObject(lagT0)
	got := escalateNoMatchAfterLag(mg, getter.Resource{MaxListingLag: "10m"}, errNoMatch, lagT0.Add(9*time.Minute))
	if got != errNoMatch {
		t.Fatalf("inside the window the error must be returned unchanged, got %v", got)
	}
	if ucontroller.IsExistenceUnanswerable(got) {
		t.Fatal("inside the window the check must not be declared unanswerable")
	}
}

// After the bound it is unanswerable per the runtime's own predicate, the message is unchanged, and it is
// still an error (never (false, nil), which would license a re-create).
func TestNoMatchPastTheLagIsUnanswerable(t *testing.T) {
	mg := strandedObject(lagT0)
	got := escalateNoMatchAfterLag(mg, getter.Resource{MaxListingLag: "10m"}, errNoMatch, lagT0.Add(11*time.Minute))
	if got == nil {
		t.Fatal("past the window the result must still be an error")
	}
	if !ucontroller.IsExistenceUnanswerable(got) {
		t.Fatalf("past the window the runtime must see it as unanswerable, got %v", got)
	}
	if got.Error() != errNoMatch.Error() {
		t.Fatalf("the message must not change, got %q", got.Error())
	}
	if !errors.Is(got, errNoMatch) {
		t.Fatal("the handler's own error must stay reachable")
	}
}

// THE TEST THAT ENCODES ISSUE 947. The same number of passes with different elapsed times must give
// different outcomes, and a different number of passes with the same elapsed time must give the same one.
// The object is never mutated between passes, so a counter-based implementation cannot tell the passes
// apart and could not satisfy both halves.
func TestTheBoundIsTimeNotPasses(t *testing.T) {
	res := getter.Resource{MaxListingLag: "10m"}
	mg := strandedObject(lagT0)

	const passes = 5
	run := func(elapsed time.Duration, n int) bool {
		var last error
		for i := 0; i < n; i++ {
			last = escalateNoMatchAfterLag(mg, res, errNoMatch, lagT0.Add(elapsed))
		}
		return ucontroller.IsExistenceUnanswerable(last)
	}

	if run(1*time.Minute, passes) {
		t.Error("5 passes spread over 1 minute must not escalate")
	}
	if !run(30*time.Minute, passes) {
		t.Error("5 passes spread over 30 minutes must escalate")
	}
	if run(1*time.Minute, 500) {
		t.Error("500 passes within 1 minute must not escalate: the count is not the deadline")
	}
	if !run(30*time.Minute, 1) {
		t.Error("a single pass 30 minutes in must escalate: one observation is enough when the time has passed")
	}
}

// The default applies when the field is unset; a set value overrides it.
func TestDefaultAndOverride(t *testing.T) {
	if got := maxListingLagFor(getter.Resource{}); got != DefaultMaxListingLag {
		t.Errorf("unset: got %v want %v", got, DefaultMaxListingLag)
	}
	if got := maxListingLagFor(getter.Resource{MaxListingLag: "90s"}); got != 90*time.Second {
		t.Errorf("set: got %v want 90s", got)
	}
	if got := maxListingLagFor(getter.Resource{MaxListingLag: "not-a-duration"}); got != DefaultMaxListingLag {
		t.Errorf("unparsable must err long to the default: got %v", got)
	}
	if DefaultMaxListingLag < 10*time.Minute || DefaultMaxListingLag >= 58*time.Minute {
		t.Errorf("the default must be long against lag and well under the 58 minute observation, got %v", DefaultMaxListingLag)
	}

	// Behaviourally: unset leaves a resource 29 minutes in alone and escalates one 31 minutes in; an
	// override of 1m escalates the 29-minute one.
	mg := strandedObject(lagT0)
	if ucontroller.IsExistenceUnanswerable(escalateNoMatchAfterLag(mg, getter.Resource{}, errNoMatch, lagT0.Add(29*time.Minute))) {
		t.Error("default: 29 minutes must still wait")
	}
	if !ucontroller.IsExistenceUnanswerable(escalateNoMatchAfterLag(mg, getter.Resource{}, errNoMatch, lagT0.Add(31*time.Minute))) {
		t.Error("default: 31 minutes must escalate")
	}
	if !ucontroller.IsExistenceUnanswerable(escalateNoMatchAfterLag(mg, getter.Resource{MaxListingLag: "1m"}, errNoMatch, lagT0.Add(29*time.Minute))) {
		t.Error("override of 1m: 29 minutes must escalate")
	}
}

// No start stamp, or an outcome already recorded: nothing to measure a lag from, so the existing error stays.
func TestNoEscalationWithoutAnUnknownCreateOutcome(t *testing.T) {
	res := getter.Resource{MaxListingLag: "1m"}
	later := lagT0.Add(time.Hour)

	if ucontroller.IsExistenceUnanswerable(escalateNoMatchAfterLag(&unstructured.Unstructured{Object: map[string]interface{}{}}, res, errNoMatch, later)) {
		t.Error("no pending stamp: must not escalate")
	}

	succeeded := strandedObject(lagT0)
	meta.SetExternalCreateSucceeded(succeeded, lagT0.Add(time.Second))
	if ucontroller.IsExistenceUnanswerable(escalateNoMatchAfterLag(succeeded, res, errNoMatch, later)) {
		t.Error("create recorded as succeeded: the outcome is known, must not escalate")
	}
}

// The start is measured from the EXISTING pending stamp: moving it moves the verdict.
func TestElapsedIsMeasuredFromThePendingMarker(t *testing.T) {
	res := getter.Resource{MaxListingLag: "10m"}
	now := lagT0.Add(20 * time.Minute)
	if !ucontroller.IsExistenceUnanswerable(escalateNoMatchAfterLag(strandedObject(lagT0), res, errNoMatch, now)) {
		t.Error("pending 20 minutes ago against a 10m bound must escalate")
	}
	if ucontroller.IsExistenceUnanswerable(escalateNoMatchAfterLag(strandedObject(now.Add(-time.Minute)), res, errNoMatch, now)) {
		t.Error("pending 1 minute ago against a 10m bound must not escalate")
	}
}

// THE CALL-SITE TEST. The functions above pass whether or not Exists reaches them, which is how an
// uncalled function passes every other check. This asserts that the findby no-match return in exists.go goes
// through escalateNoMatchAfterLag and still returns false, never (false, nil).
func TestExistsNoMatchReturnGoesThroughTheLag(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "exists.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var found int
	ast.Inspect(f, func(n ast.Node) bool {
		cc, ok := n.(*ast.CaseClause)
		if !ok || len(cc.List) != 1 {
			return true
		}
		call, ok := cc.List[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "IsSynthesisedNotFound" {
			return true
		}
		for _, st := range cc.Body {
			ret, ok := st.(*ast.ReturnStmt)
			if !ok || len(ret.Results) != 2 {
				continue
			}
			if id, ok := ret.Results[0].(*ast.Ident); !ok || id.Name != "false" {
				continue
			}
			if rc, ok := ret.Results[1].(*ast.CallExpr); ok {
				if id, ok := rc.Fun.(*ast.Ident); ok && id.Name == "escalateNoMatchAfterLag" {
					found++
				}
			}
		}
		return true
	})
	if found != 1 {
		t.Fatalf("the synthesised-404 case must return false, escalateNoMatchAfterLag(...) exactly once, found %d", found)
	}
}

// The runtime prefixes its own text to ours and the API server drops an Event note over 1024 characters
// (issue 967). Declaring unanswerable must not lengthen our half: the runtime's unanswerable prefix is
// shorter than the incomplete one the existing length test budgets for, so an unchanged message still fits.
func TestUnanswerableMessageIsUnchangedSoTheLengthBudgetHolds(t *testing.T) {
	base := assembledNoMatchError()
	got := escalateNoMatchAfterLag(strandedObject(lagT0), getter.Resource{MaxListingLag: "1m"}, errors.New(base), lagT0.Add(time.Hour))
	if !strings.HasSuffix(got.Error(), base) || len(got.Error()) != len(base) {
		t.Fatalf("declaring unanswerable must not lengthen the message: %d vs %d", len(got.Error()), len(base))
	}
}
