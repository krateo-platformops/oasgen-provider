package restResources

import (
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
)

// createInFlight reports whether a create may still be outstanding, so an observe that cannot find the
// external resource is expected rather than evidence of absence.
//
// ISSUE 1302. Observe used to ask this as `IsConditionSet(mg, Pending())`, and that condition cannot answer
// it. PendingReferent -- a create DECLINED because a dependent lookup's referent is missing -- sets a
// condition with the same Type, Status and Reason, deliberately and as documented in condition.go, and
// NOTHING clears it for a resource that was never created. So the guard matched for ever, the `else if
// notfound` branch that reports absence became unreachable, and the resource sat at exists+up-to-date with
// no POST ever issued: measured by a consumer as 29 observes over five minutes, all "up to date", for a
// resource that did not exist. The runtime's recovery is correct and was simply never given the exists=false
// it waits for (worker.go's `!observation.ResourceExists` arm re-dispatches a declined create).
//
// WHY THIS IS NOT meta.ExternalCreateIncomplete, which is what the design note on #1302 proposed. That
// predicate means "the create DISPATCH did not finish" (external-create-pending strictly the newest marker),
// and it is FALSE for the common way a create is outstanding: an async create the vendor ACCEPTED. Create
// sets Pending and returns CreateResult{Requested: true} as soon as the trigger is accepted, and the runtime
// stamps external-create-succeeded on that return -- before the vendor has provisioned anything. So
// throughout the async provisioning window, while the GET still 404s, ExternalCreateIncomplete is false, and
// keying the guard on it has the runtime issue a SECOND create. MEASURED, not reasoned:
// TestAnAcceptedAsyncCreateStillReportsExists fails on that substitution and passes here.
//
// SO THIS SUBTRACTS ONE STATE RATHER THAN RECONSTRUCTING "IN FLIGHT" FROM THE ANNOTATIONS, and that is also
// a correction of a second over-reach of mine. The create markers describe the create DISPATCH; the Pending
// condition describes an operation the handler recorded as running AT THE VENDOR -- and Update sets it too,
// so a resource RDC never created (one it adopted) carries the condition with no create marker at all. A
// predicate that required external-create-succeeded for the provisioning shape reported those resources
// absent, which TestObserveReportsALatchedInferredAbsence caught. The condition stays the signal; the one
// state #1302 is about is removed from it.
//
// Ties: a not-requested stamped in the same second as pending is a DECLINED pass -- the runtime's own
// convention is that "a pass that ends in the same second it started is complete"
// (meta.ExternalCreateIncomplete), and reading that tie the other way leaves the #1302 stall in place. Every
// other tie resolves toward "a create may be outstanding", because acceptance is the answer that cannot
// cause a duplicate.
func createInFlight(mg *unstructured.Unstructured) bool {
	// The dispatch itself never completed: its outcome is unknown, so absence cannot be asserted. This is
	// the runtime's own incomplete-create recovery state.
	if meta.ExternalCreateIncomplete(mg) {
		return true
	}
	// Nothing reported an operation running at the vendor, so there is nothing to wait out.
	if !unstructuredtools.IsConditionSet(mg, customcondition.Pending()) {
		return false
	}
	// The condition is set, but the last create pass DECLINED to issue a request: there is nothing at the
	// vendor to wait for, and this is the state that stalled for ever.
	return !lastCreatePassDeclined(mg)
}

// lastCreatePassDeclined reports that the most recent create pass ended WITHOUT issuing a request:
// external-create-not-requested is the newest create marker. The runtime stamps it at the one site that
// means "a create pass ended having requested nothing" (worker.go's createNotRequested), which is what
// PendingReferent produces.
func lastCreatePassDeclined(o *unstructured.Unstructured) bool {
	notRequested := meta.GetExternalCreateNotRequested(o)
	if notRequested.IsZero() {
		return false
	}
	// Non-strict against pending (a pass that ends in the second it started has ended), strict against the
	// other two outcomes (a tie with an acceptance is read as acceptance, never as a decline).
	if notRequested.Before(meta.GetExternalCreatePending(o)) {
		return false
	}
	for _, t := range []time.Time{meta.GetExternalCreateSucceeded(o), meta.GetExternalCreateFailed(o)} {
		if !notRequested.After(t) {
			return false
		}
	}
	return true
}
