// Leaving an unchanged field out of the update body (#1314).
//
// Some vendors treat a field's PRESENCE in an update body as a request to act on it, even when the value
// sent equals the value they already hold. Re-sending such a field on every update turns a no-op edit into
// a real side effect: a re-issued credential, a restarted node pool, a new billing event. `omitUnchanged`
// lets a RestDefinition author name the top-level spec fields whose unchanged value must be LEFT OUT.
//
// THE RULE, AND WHY EACH PART OF IT IS NEEDED. A field is omitted only when all three hold:
//
//  1. the update verb lists it in omitUnchanged -- opt-in, per verb, because only the author knows which
//     of a vendor's fields behave this way;
//  2. its spec value is unchanged since the spec was last APPLIED (#1224's per-field digests) -- an edited
//     field is the whole reason an update is being sent, so it must always be carried;
//  3. the last completed Observe found it PRESENT in the vendor's body and EQUAL to the spec.
//
// (2) AND (3) ARE NOT THE SAME QUESTION, which is why both are required. (2) says "we have not been asked
// to change this"; (3) says "the vendor already holds what we would send". A field can satisfy (2) and fail
// (3) when the vendor drifted on its own -- and that is exactly the case where the field MUST be sent,
// because sending it is the repair.
//
// WHY THE AGREEMENT IS CARRIED FROM OBSERVE RATHER THAN RECOMPUTED HERE. Update does not hold the vendor's
// current body; obtaining one would mean an extra request per update on every kind. Observe already has it
// -- the same body the drift comparison just read -- and already builds the comparer that knows which
// arrays are sets, which are keyed lists, which maps are exactly owned, which paths are stripped resolver
// pointers and which identifiers fold case. Asking the same question in Update would mean rebuilding all of
// that from a second place, which is the divergence the comment at that build site exists to prevent.
//
// ABSENT IS NOT AGREEING, AND THIS IS THE WHOLE RISK OF THE FEATURE. comparison.CompareExisting ignores a
// key the remote does not carry, so a field the vendor never echoes compares EQUAL. Measured, with controls:
//
//	spec name=alpha vs remote {other:x}     -> IsEqual=true    <- the trap
//	spec name=alpha vs remote {name:beta}   -> IsEqual=false    "values differ"
//	spec name=alpha vs remote {name:null}   -> IsEqual=false    "values differ (one is nil)"
//
// Trusting IsEqual alone would therefore omit precisely the fields there is the LEAST evidence about: the
// ones the vendor never reports. So agreement requires the key to be PRESENT in the remote, tested
// separately from the comparison. An explicit null is correctly a difference, not an absence.
//
// HOW STALE THE RECORD CAN GET, measured by reading the paths rather than assumed. Observe refreshes the
// set only when it reaches the drift comparison, and it does NOT reach it while a Model B (requeue) async
// operation is in flight: driveAsyncRequeue returns handled and Observe returns with it, by design, to stay
// pending until the operation terminates. So the recorded set can describe the resource as it was BEFORE an
// operation that is still running.
//
// THE BOUND IS THE PENDING WINDOW PLUS ONE OBSERVE, and it is self-correcting in the direction that matters.
// Both terminal outcomes clear the handle -- success at async.OutcomeSucceeded, failure at
// async.OutcomeFailed -- so the next observe falls through to the comparison and recomputes the set against
// a fresh body. A field the vendor stopped agreeing with during a failed operation is therefore dropped from
// the set at that observe and carried by the next update.
//
// WHAT THAT COSTS IN THE WORST CASE: an update issued inside the pending window (a spec edit reaches Update
// without an Observe) may omit a field whose agreement predates an operation that then failed, delaying
// that field's repair by one poll. It does not hide the divergence -- the comparison that refreshes the set
// is the same one that reports the drift, so the resource is not Ready with the field named. Nothing here
// can make the window shorter: the alternative is re-reading the vendor from Update, which is the per-update
// request this design exists to avoid.
//
// NO VALUES ARE RECORDED, only field names -- names a reader can already see in the CRD and in the spec.
// The same rule the drift signature and the applied-spec digests follow, for the same reason (#598).
package restResources

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pathparsing"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// annotationUpdateAgreedFields holds a JSON array of the top-level spec fields that the last completed
// Observe found present in the vendor's body and equal to the spec. Field names only: see the file comment.
//
// IT CARRIES NO GENERATION AND NO DIGEST. Staleness is already answered per field by #1224's applied-spec
// digests, which are finer than a generation stamp: an edit to one field does not invalidate what was
// learned about another. Repeating that here would be a second mechanism for one fact, and the two could
// disagree.
const annotationUpdateAgreedFields = "krateo.io/update-agreed-fields"

// agreeingFields returns the subset of `listed` that the remote body positively agrees with.
//
// Each field is asked as its own comparison, over a spec PROJECTED down to that field, reusing
// projectSpecFields -- the same projection compareScope uses. The alternative, teaching the recursion to
// report every difference instead of the first, would put the invariants it carries (#617's set-typed
// arrays, #927's typed value rendering, the childPath aliasing fix) back in play for a feature that does
// not need them changed. `listed` is author-written and small, so N comparisons is not a cost worth
// restructuring the comparison to avoid.
//
// cmp must be the comparer Observe built, so that an array the document declares a set is not reported as a
// difference here after being correctly ignored there.
func agreeingFields(cmp *comparison.Comparer, spec, remote map[string]interface{}, listed []string) []string {
	if cmp == nil || len(listed) == 0 || spec == nil || remote == nil {
		return nil
	}
	agreed := make([]string, 0, len(listed))
	for _, raw := range listed {
		field := topLevelSpecField(raw)
		if field == "" || slices.Contains(agreed, field) {
			continue
		}
		// PRESENT IN THE REMOTE, tested before the comparison and not inferred from it: an absent key
		// compares equal (see the file comment), so IsEqual alone cannot distinguish "the vendor holds
		// this value" from "the vendor never mentioned it".
		segs, err := pathparsing.ParsePath(field)
		if err != nil || len(segs) == 0 {
			continue
		}
		if _, found, ferr := unstructured.NestedFieldNoCopy(remote, segs...); ferr != nil || !found {
			continue
		}
		// Present in the spec too: a field the CR does not set has nothing to omit, and projecting it
		// would yield an empty spec that compares equal to anything.
		if _, found, ferr := unstructured.NestedFieldNoCopy(spec, segs...); ferr != nil || !found {
			continue
		}
		projected, perr := projectSpecFields(spec, []string{field})
		if perr != nil || len(projected) == 0 {
			continue
		}
		res, cerr := cmp.CompareExisting(projected, remote)
		if cerr != nil || !res.IsEqual {
			continue
		}
		agreed = append(agreed, field)
	}
	slices.Sort(agreed)
	return agreed
}

// agreedFields reads the recorded set. An absent, empty or unparseable annotation yields none, which means
// nothing may be omitted -- the fail-safe direction, and the same reading #1224 gives a missing baseline.
func agreedFields(mg *unstructured.Unstructured) []string {
	if mg == nil {
		return nil
	}
	raw := mg.GetAnnotations()[annotationUpdateAgreedFields]
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// recordAgreedFields persists the set, and is a no-op when it already holds exactly this set. A write per
// reconcile is not acceptable on the observe path, and for a resource whose verb declares no omitUnchanged
// the set is always empty and nothing is ever written.
func (h *handler) recordAgreedFields(ctx context.Context, mg *unstructured.Unstructured, fields []string) error {
	if mg == nil {
		return nil
	}
	current := mg.GetAnnotations()[annotationUpdateAgreedFields]
	if len(fields) == 0 {
		if current == "" {
			return nil
		}
		return h.patchAnnotations(ctx, mg, map[string]interface{}{annotationUpdateAgreedFields: nil})
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if current == string(encoded) {
		return nil
	}
	return h.patchAnnotations(ctx, mg, map[string]interface{}{annotationUpdateAgreedFields: string(encoded)})
}

// fieldsToOmit is the decision: the listed fields that may be left out of this update's body.
//
// Returns them sorted, and never returns a field whose spec value has changed since the spec was last
// applied, nor any field at all when there is no applied baseline to compare against (ok == false) -- a
// resource whose spec was never recorded as applied has no "unchanged" to establish.
func fieldsToOmit(mg *unstructured.Unstructured, listed []string) []string {
	if mg == nil || len(listed) == 0 {
		return nil
	}
	agreed := agreedFields(mg)
	if len(agreed) == 0 {
		return nil
	}
	recorded, ok := recordedSpecDigests(mg)
	if !ok {
		return nil
	}
	changed := changedSpecFields(recorded, specFieldDigests(mg))
	out := make([]string, 0, len(listed))
	for _, raw := range listed {
		field := topLevelSpecField(raw)
		if field == "" || slices.Contains(out, field) {
			continue
		}
		if !slices.Contains(agreed, field) {
			continue
		}
		if slices.Contains(changed, field) {
			continue
		}
		out = append(out, field)
	}
	slices.Sort(out)
	return out
}

// omitUnchangedFields returns the update verb's declared list, or nil when it declares none.
//
// THE UPDATE VERB'S OWN DECLARATION, for the reason #220 established: a per-verb field asked of the wrong
// verb's document answers about the wrong operation. The list says which fields THIS operation treats as
// acted-upon-by-presence, so no other verb's list may stand in for it.
func omitUnchangedFields(verbs []getter.VerbsDescription) []string {
	for i := range verbs {
		if strings.EqualFold(verbs[i].Action, string(apiaction.Update)) {
			return verbs[i].OmitUnchanged
		}
	}
	return nil
}
