// Drift-loop bookkeeping (#213).
//
// Observe answers "does the CR match the external resource"; the reconciler answers "no" by calling Update.
// That is correct as long as the update CAN fix the difference. When it cannot, the pair becomes a loop: the
// same difference is found, the same update is issued, nothing changes, once per poll interval, forever.
//
// The loop is not hypothetical and not cheap. A vendor that describes one concept differently in each
// direction -- request `instance: "K2A4"`, response `instance: {name, cpu, ram}` -- produces a difference no
// update can resolve, and `compareScope` cannot always exclude it, because the field a vendor reshapes is
// often exactly the one its update verb accepts. Against an API that refuses writes while a resource is
// mid-transition, each accepted write also drives the resource out of its ready state, which is then what
// refuses the next one: a healthy production resource oscillating on the poll interval for the life of the CR.
//
// So this records WHICH difference was last reported and how many times running, and stops issuing the
// update once that count says the update is not working. Stopping is not pretending: the resource stays NOT
// Ready, with the field named, because it genuinely does not match its spec.
package restResources

import (
	"context"
	"fmt"
	"strconv"

	"github.com/krateo-platformops/plumbing/managementpolicy"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// annotationDriftSignature identifies the difference last reported, so "the same difference again" can
	// be told from "a different difference". It holds the generation and the field path, never the VALUES:
	// a value belongs in the log, not in an annotation that is readable by anyone who can get the resource
	// and that would grow without bound.
	annotationDriftSignature = "krateo.io/drift-signature"
	// annotationDriftRepeats counts consecutive observes that reported that same signature.
	annotationDriftRepeats = "krateo.io/drift-repeats"
	// maxDriftRepeats is how many identical reports are allowed before the update stops being issued.
	//
	// Matches the dispatch observe-miss budget, and for the same reason: it is a deadline for concluding
	// "this is not going to work", not a retry budget. At the default 3m poll it is 15 minutes, which is
	// long enough for an eventually-consistent API to settle and short enough to bound the damage of a
	// write loop against an API that charges for the resource being written.
	maxDriftRepeats = 5
)

// driftSignature identifies a reported difference for the purpose of "is this the same one again".
//
// Generation is part of it so that editing the spec always re-enables the update: a human who changes the
// CR in response to the condition must get a fresh attempt, and generation is exactly the apiserver's
// record of "the spec changed". The field path is the rest of it. The values are deliberately excluded --
// including them would defeat the counter for any field whose remote value moves on its own (a timestamp,
// a counter), which is precisely a case where the update is not converging and must be stopped.
func driftSignature(mg *unstructured.Unstructured, res comparison.ComparisonResult) string {
	if mg == nil {
		return ""
	}
	field := res.Reason.FieldPath()
	if field == "" && res.Reason != nil {
		// No attributable field (a whole-document mismatch). The reason text still distinguishes one
		// cause from another, which is all the counter needs.
		field = res.Reason.Reason
	}
	return fmt.Sprintf("gen=%d;field=%s", mg.GetGeneration(), field)
}

// driftRepeats reads the consecutive-report count for sig, returning 0 when the recorded signature is a
// different one (a different difference starts its own count) or when the value is unusable. Anything
// unparsable reads as 0 rather than failing a reconcile: this is a brake, and a corrupt brake must fail
// open, not wedge the controller.
func driftRepeats(mg *unstructured.Unstructured, sig string) int {
	if mg == nil || sig == "" {
		return 0
	}
	ann := mg.GetAnnotations()
	if ann[annotationDriftSignature] != sig {
		return 0
	}
	n, err := strconv.Atoi(ann[annotationDriftRepeats])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// recordDriftRepeat persists sig and the incremented count, returning the new count.
func (h *handler) recordDriftRepeat(ctx context.Context, mg *unstructured.Unstructured, sig string) (int, error) {
	n := driftRepeats(mg, sig) + 1
	if err := h.patchAnnotations(ctx, mg, map[string]interface{}{
		annotationDriftSignature: sig,
		annotationDriftRepeats:   strconv.Itoa(n),
	}); err != nil {
		return 0, err
	}
	return n, nil
}

// clearDriftRepeats removes the bookkeeping once the comparison agrees, so a resource that converges after
// a transient difference starts from zero the next time one appears. A no-op when there is nothing
// recorded, which is the common case and must not cost a write per reconcile.
func (h *handler) clearDriftRepeats(ctx context.Context, mg *unstructured.Unstructured) error {
	if mg == nil {
		return nil
	}
	ann := mg.GetAnnotations()
	if ann[annotationDriftSignature] == "" && ann[annotationDriftRepeats] == "" {
		return nil
	}
	return h.patchAnnotations(ctx, mg, map[string]interface{}{
		annotationDriftSignature: nil,
		annotationDriftRepeats:   nil,
	})
}

// driftNotConvergingDetail is the condition message for a latched difference.
//
// EXTRACTED SO IT CAN BE TESTED. Built inline until now, which is why nothing asserted it and why it
// spent its whole life saying "the update has been issued N times" about a number that counts
// OBSERVES -- a defect a consumer found by counting actual requests, not by reading code.
//
// `checks` is the consecutive-report count. It is NOT the number of updates issued: the latching
// observe issues none, and the counter keeps climbing afterwards while that number stays fixed.
func driftNotConvergingDetail(reason string, checks int) string {
	return fmt.Sprintf("%s; the same difference has been reported on %d consecutive checks and the "+
		"update did not resolve it, so it will not be issued again for this difference. The usual "+
		"cause is a request/response shape divergence in the API description, fixable with "+
		"responseTransform on the observe verb", reason, checks)
}

// driftNotConvergingEvent is the event message for the same latch, and takes the SAME `checks` value
// as driftNotConvergingDetail. The two must never describe that number differently: the defect above
// was exactly a disagreement between these two strings about what the one number meant.
func driftNotConvergingEvent(name, field string, checks int) string {
	return fmt.Sprintf("not updating %s again: field %s has differed for %d consecutive checks and "+
		"the update does not resolve it", name, field, checks)
}

// driftProgress says where a not-yet-latched difference stands: the count, the ceiling, and whether this is
// the same difference as the previous check or a different one.
//
// EXPOSURE ONLY (issue 964). It reads values the observe path already holds and decides nothing: it is not
// consulted by the latch, by the decision to issue an update, or by what is reported as drift.
//
// WHY THE CEILING IS PRINTED. A count without its denominator is what a consumer fleet could not read:
// `3` looks the same whether it is "3 of 5, climbing" or "3, and this never ends", and the ceiling is a
// compile-time constant nobody outside the binary can see.
//
// WHY A RESTART IS NAMED. The count legitimately drops when the reported field path changes (issue 970:
// the signature includes the path, so a remote object that reshapes restarts it). Seen as 3 then 1 with no
// explanation, that reads as a counter bug. `prevSig` is the signature annotation as it stood BEFORE this
// observe recorded its own, which is why the caller must read it first; nothing new is persisted.
func driftProgress(prevSig, sig string, repeats int) string {
	switch {
	case repeats <= 1 && prevSig != "" && prevSig != sig:
		return fmt.Sprintf("drift check %d of %d; the reported difference changed since the previous "+
			"check, so the count restarted", repeats, maxDriftRepeats)
	case repeats <= 1:
		return fmt.Sprintf("drift check %d of %d; first report of this difference", repeats, maxDriftRepeats)
	default:
		return fmt.Sprintf("drift check %d of %d; the same difference as the previous check", repeats, maxDriftRepeats)
	}
}

// driftConfirmationProgress stands where driftProgress would for the post-write confirmation Observe (#1052).
// That pass does not advance the count, so it reports where the count stands instead of claiming a check.
func driftConfirmationProgress(repeats int) string {
	const lead = "checked after an update was issued and the difference has not converged yet; "
	if repeats <= 0 {
		// A first drift stores 0 because the confirmation reads the count without advancing it, and "drift check
		// 0 of 5 stands" reads as a check that ran and scored zero. This is the common case: the confirmation
		// fires after every successful write (#1067).
		return fmt.Sprintf(lead+"this check is not counted; no drift check has been counted yet (0 of %d)", maxDriftRepeats)
	}
	return fmt.Sprintf(lead+"this check is not counted (drift check %d of %d stands)", repeats, maxDriftRepeats)
}

// driftNoUpdateProgress stands where driftProgress would for a kind that declares no update verb (#1046):
// there is no count and no ceiling because nothing is counted, and no "will be updated" because it will not.
const driftNoUpdateProgress = "the API declares no update verb, so this difference is reported on every check and no update is issued"

// updateNotDeclared reports whether this kind's RestDefinition declares no update verb, from the set read at
// startup (see DeclaredVerbs). nil, "no verb information", is NOT "declares nothing": it keeps the latch,
// matching the runtime, which only reports UpdateNotDeclared when it was told the set.
func (h *handler) updateNotDeclared() bool {
	if h.declaredVerbs == nil {
		return false
	}
	for _, v := range h.declaredVerbs {
		if v == managementpolicy.Update {
			return false
		}
	}
	return true
}

// driftLatched is the latch decision, named so a test can pin it independently of the exposure strings.
func driftLatched(repeats int) bool { return repeats >= maxDriftRepeats }

// driftNotUpToDateMessage is the condition message for a difference that is reported but not yet latched.
func driftNotUpToDateMessage(field, reason, progress string) string {
	if field == "" {
		return fmt.Sprintf("%s (%s)", reason, progress)
	}
	return fmt.Sprintf("field %s: %s (%s)", field, reason, progress)
}

// reasonResourceNotUpToDate is the Ready reason Observe sets for a reported difference.
const reasonResourceNotUpToDate = "ResourceNotUpToDate"

// observedDriftMessage returns the message Observe left on the Ready condition when it reported a
// difference, or "" when the condition is anything else.
//
// WHY THIS EXISTS: Update replaces the Ready condition with Updating, so between polls a consumer reads
// Updating and the progress Observe wrote is gone. Carrying the message across keeps one source of truth
// and invents no persistence -- the condition is already written and re-fetched.
func observedDriftMessage(mg *unstructured.Unstructured) string {
	conds, found, err := unstructured.NestedSlice(mg.Object, "status", "conditions")
	if err != nil || !found {
		return ""
	}
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok || m["type"] != "Ready" {
			continue
		}
		if m["reason"] != reasonResourceNotUpToDate {
			return ""
		}
		msg, _ := m["message"].(string)
		return msg
	}
	return ""
}
