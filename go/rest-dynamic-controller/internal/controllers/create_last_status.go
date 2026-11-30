package restResources

import (
	"context"
	"fmt"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

// annotationCreateLastStatus records the HTTP status the vendor answered the LAST FAILED create attempt
// with (#1006), as a decimal string, or createLastStatusNone when the attempt got no HTTP status at all.
//
// WHO WRITES THE MESSAGE THE OPERATOR READS, AND WHY THIS IS AN ANNOTATION. A create the vendor refused
// with a status that is not classified as not-committed (a 409, a 5xx) leaves krateo.io/external-create-pending
// set, so the NEXT pass is the runtime's existence-confirm gate, not this handler. When that check cannot
// answer, unstructured-runtime's processItem writes Ready=False/CreateOutcomeUnknown itself, with a message
// it builds as `errCreateUnanswerable + ": " + <the error RDC's Exists returned>` (worker.go:930-934 in
// v1.39.0; the incomplete variant at 956-964 is the same shape). The status code was never in that error,
// and the conditions the failing create returned are replaced by it about a second later.
//
// SO THE CODE HAS TO BE ABLE TO REACH Exists' ERROR ON A LATER PASS, and the only channel that connects the
// failing pass to that one is the object. The annotation is that channel, and it is what makes the fix
// survive the overwrite: the runtime may rewrite the condition on every resync, but it rebuilds the message
// from Exists' error each time, and Exists reads this annotation each time. A condition set on the create
// path would be replaced; a status field needs an API change (three byte-identical shipped CRDs and the
// size ledger); an event is the lossy channel #967 documents.
//
// WHY A STATUS CODE MAY BE ON THE RESOURCE WHEN THE BODY MAY NOT. #433 and #334 keep the vendor's response
// BODY off the resource (logVendorBody): it is attacker-influenced text of unknown content, and anyone with
// `get` can read a condition. A status code is three digits from a fixed public registry; it carries no
// vendor text, no identifier and nothing that reader cannot already see. It is the most useful single fact
// for the operator (name conflict vs 5xx vs auth) and costs no disclosure.
//
// ABSENT, "none" AND A CODE ARE THREE READINGS:
//   - annotation absent   no failed create is recorded (or a later create succeeded and cleared it); the
//     message says nothing about a status.
//   - "none"              a create failed and no HTTP status was available (transport failure, timeout);
//     the message SAYS so rather than naming a code.
//   - "409", "503", ...   the vendor's status.
//
// A zero is never written: externalStatusCode returns 0 for "no status", and 0 is not a status.
const annotationCreateLastStatus = "krateo.io/create-last-status"

// createLastStatusNone is the annotation's value when the failed attempt carried no HTTP status.
const createLastStatusNone = "none"

// recordCreateAttemptStatus stamps the failed attempt's status (code 0 means none) on the CR. It rewrites
// on every failed attempt, because the question it answers is "what did the LAST attempt return". Skipped
// when already current, so a retry loop does not issue a write per attempt. A failed write is logged, not
// returned: this is diagnostic bookkeeping, and failing the create path over it would be the wrong trade
// (the same call recordAndReportCreateRefusal makes).
func (h *handler) recordCreateAttemptStatus(ctx context.Context, mg *unstructured.Unstructured, code int, log logging.Logger) {
	want := createLastStatusNone
	if code > 0 {
		want = strconv.Itoa(code)
	}
	if mg.GetAnnotations()[annotationCreateLastStatus] == want {
		return
	}
	if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationCreateLastStatus: want}); err != nil {
		log.Debug("Could not record the failed create's status on the resource; the log still has it", "error", err)
	}
}

// clearCreateAttemptStatus removes the record once a create has gone out successfully, so a later
// CreateOutcomeUnknown is never annotated with an attempt that no longer describes it. A no-op unless set.
func (h *handler) clearCreateAttemptStatus(ctx context.Context, mg *unstructured.Unstructured, log logging.Logger) {
	if _, ok := mg.GetAnnotations()[annotationCreateLastStatus]; !ok {
		return
	}
	if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationCreateLastStatus: nil}); err != nil {
		log.Debug("Could not clear the recorded create status", "error", err)
	}
}

// withLastCreateStatus appends the recorded status to an existence-check error, preserving it with %w so
// the runtime's marker checks (IsExistenceUnanswerable, IsExistenceUndetermined) still see through it.
// It returns err unchanged when err is nil or no attempt is recorded, so an object this feature never
// touched reads exactly as before.
func withLastCreateStatus(mg *unstructured.Unstructured, err error) error {
	if err == nil || mg == nil {
		return err
	}
	v, ok := mg.GetAnnotations()[annotationCreateLastStatus]
	switch {
	case !ok || v == "":
		return err
	case v == createLastStatusNone:
		return fmt.Errorf("%w (the last create attempt received no HTTP status, so there is no vendor status code to show)", err)
	}
	if n, perr := strconv.Atoi(v); perr != nil || n <= 0 {
		return err // hand-edited garbage: say nothing rather than print it into a condition
	}
	return fmt.Errorf("%w (the last create attempt returned HTTP %s)", err, v)
}

// Exists wraps existsUnwrapped so EVERY refusal it returns -- whichever of its returns -- carries the last
// create attempt's status. Wrapping at the boundary rather than at each return is deliberate: exists.go's
// returns are censused by TestExactlyTheFiveTransientRefusalsAreMarked, and a note added per site is a note
// some future site forgets.
func (h *handler) Exists(ctx context.Context, mg *unstructured.Unstructured) (bool, error) {
	ok, err := h.existsUnwrapped(ctx, mg)
	return ok, withLastCreateStatus(mg, err)
}
