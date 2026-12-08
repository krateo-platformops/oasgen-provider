package restResources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
)

// THE UPDATE PRUNE ANNOUNCES WHAT IT REMOVED (issue 972).
//
// Issue 960's recursive prune drops a nested key the update schema does not list, and until now it did so
// with no error, no condition, no event and no log line. The update succeeded, the CR reached Ready, and a
// field the author believed was being sent was not. That is why 1.0.1 was retracted: the prune was
// correct, and it was invisible.
//
// This is VISIBILITY ONLY. It reads the report the prune already produced (RequestConfiguration.Pruned),
// is called after the body is assembled, and holds no reference it could write the body through.
const (
	// annotationPruneAnnounced holds the fingerprint of the removed set last announced, so the announcement
	// is made once per CHANGE and not once per reconcile. A kind that legitimately prunes on every update
	// would otherwise say the same thing at every resync forever, and a channel that always speaks is one
	// nobody reads. The shape is drift.go's (a stored annotation, compared, replaced on difference).
	annotationPruneAnnounced = "krateo.io/prune-announced"

	// reasonUpdatePruned: the update request omits fields the update schema does not list.
	reasonUpdatePruned event.Reason = "UpdateBodyPruned"

	// reasonUpdateEmptiedObject: the prune left an object in the request as `{}`. A DIFFERENT reason, not a
	// different sentence, because a reason is the channel most often read alone, and this is the case that
	// can destroy vendor state a merely-absent key would not (see pruneEventMessage).
	reasonUpdateEmptiedObject event.Reason = "UpdateBodyObjectEmptied"
)

// pruneFingerprint identifies a removed set for the purpose of "is this the same one again".
//
// BUILT ONLY FROM THINGS THAT DO NOT PROGRESS. Issue 970 is the lesson: driftSignature keys on the first
// differing path the comparison reports, that path moves from a parent to `[0]` as the object converges,
// and the signature resets itself. So this takes the WHOLE set rather than a first member (map iteration
// order is random), with array indices already normalised to `[]` by the prune (a list that grows does not
// change it), and never a value. The report arrives sorted and de-duplicated; sorting is repeated by the
// producer, not here, so a producer that stopped sorting is caught by a test and not hidden.
//
// GENERATION IS DELIBERATELY NOT IN IT, unlike driftSignature and unmodelledKeysSignature, and the reason
// is what each of them is protecting. Those re-enable an ACTION after a human edits the CR. This is a
// description of the update SCHEMA against the CR's key names: editing a value changes nothing about it,
// and a CR edit that does add or drop a pruned key changes the set and so announces anyway. Including
// generation would re-announce after every spec edit of a kind that prunes steadily, which is exactly the
// noise the once-per-change rule exists to prevent. The cost is stated, not hidden: an operator who edits
// the CR hoping to be told again gets nothing new, and an Event ages out of `kubectl describe` after about
// an hour while the log line stays.
//
// Hashed rather than stored, because the set is unbounded and the annotation is readable by anyone with
// `get` on the resource. 16 hex digits is 64 bits, ample for "did it change".
func pruneFingerprint(r restclient.PruneReport) string {
	if r.IsEmpty() {
		return ""
	}
	sum := sha256.Sum256([]byte("removed=" + strings.Join(r.Removed, ",") + ";emptied=" + strings.Join(r.Emptied, ",")))
	return hex.EncodeToString(sum[:8])
}

// pruneEventMessage builds the Event note, and the reason that goes with it.
//
// AN EMPTIED PARENT IS NAMED FIRST AND SEPARATELY. The prune does not elide an object whose every key it
// removed: it sends `{}`. A key ABSENT from a request and a key PRESENT as `{}` are different requests, and
// a vendor that replaces an object wholesale reads the second as "clear it". A flat list of removed leaves
// cannot show that, so the parent is stated on its own. The two readings call for different action: a
// pruned leaf may be exactly what the author meant; an emptied object is a request shape they almost
// certainly never considered.
//
// The emptied sentence is never truncated away, and neither is the remedy at the end. BOTH lists are capped
// to fit eventMessageBudget, each saying how many it left out, so the message stays whole and ends with what
// to do about it. The budget is DERIVED from the rendered fixed text (renderPruneMessage with empty lists),
// not a constant someone must keep right: the old 700 capped only Removed, left Emptied unbounded, and had
// an escape that appended a path past the cap (issue 1001). The clamp in event_clamp.go would have cut this
// message's remedy, which is why the budget exists as well as the clamp.
func pruneEventMessage(r restclient.PruneReport) (event.Reason, string) {
	reason := reasonUpdatePruned
	hasEmptied := len(r.Emptied) > 0
	if hasEmptied {
		reason = reasonUpdateEmptiedObject
	}
	room := eventMessageBudget - len(renderPruneMessage(hasEmptied, "", len(r.Removed), ""))
	removedNeed := len(strings.Join(r.Removed, ", "))
	var emptiedText string
	if hasEmptied {
		emptiedText = capList(r.Emptied, ", ", splitRoom(room, len(strings.Join(r.Emptied, ", ")), removedNeed))
		room -= len(emptiedText)
	}
	removedText := capList(r.Removed, ", ", room)
	return reason, renderPruneMessage(hasEmptied, emptiedText, len(r.Removed), removedText)
}

// renderPruneMessage is the one place the sentence is assembled. pruneEventMessage renders it once with
// empty lists to MEASURE the fixed text, so editing the prose changes the room left for the lists with no
// constant to update.
func renderPruneMessage(hasEmptied bool, emptiedText string, nRemoved int, removedText string) string {
	var head string
	if hasEmptied {
		head = fmt.Sprintf("OBJECT SENT EMPTY: %s sent as {} because every key the CR carried under it was "+
			"removed. An empty object is not the same request as an absent key, and a vendor that replaces "+
			"an object wholesale will clear it. ", emptiedText)
	}
	const tail = "Not sent because the update schema does not list them. That is intended if the omission is deliberate; " +
		"if they must be sent, give each an explicit inBody fieldMapping or list it in the update schema."
	return fmt.Sprintf("%sThe update request omits %d field(s): %s. %s", head, nRemoved, removedText, tail)
}

// announcePrune says what the update prune removed: an Event, once per change in the removed set, plus the
// UpdateBodyComplete condition (below). It reports whether it spoke an Event. The Event convention is
// remote_only_keys.go's, which is the nearest comparable step: an Event plus a log.Info, edge-triggered by an
// annotation, and a failure to record the fingerprint never fails the update.
//
// THERE IS A CONDITION, BUT NEVER A Ready ONE, and the second half is the load-bearing part (issue 972). A
// Ready=False carrying a reason a consumer does not map holds a parent at Creating for as long as the state
// lasts -- composition-dynamic-controller's krateoEval treats an unrecognised not-True Ready reason as
// "converging" -- and this state is not unhealthy: a prune is a STEADY state, so "as long as it lasts" is
// indefinitely. That is why this was an Event only until issue 972. krateoEval reads ONLY a child's Ready
// condition and skips every other type, so a dedicated type (condition.TypeUpdateBodyComplete) reaches a
// reader of the CR's status without touching a parent. Do not move it onto Ready, and do not add a Ready
// reason for it. Unlike the Event it is written on EVERY update, not once per change, because a condition
// is state, not an announcement; setConditionIfChanged-style guarding keeps it from writing when the
// message is unchanged.
//
// It takes the request configuration so it reads the report from where the builder left it, and it returns
// nothing the caller could substitute for the body. Silence on the Event channel is the state of "nothing
// removed"; a removal that later stops clears the stored fingerprint, so if it returns it is announced again.
func (h *handler) announcePrune(ctx context.Context, mg *unstructured.Unstructured, conf *restclient.RequestConfiguration, log logging.Logger) bool {
	if mg == nil || conf == nil {
		return false
	}
	spoke := h.announcePruneEvent(ctx, mg, conf, log)
	// AFTER the annotation patch above: patchAnnotations rebinds *mg to the server's copy, which would drop
	// a condition set before it. Update's closing UpdateStatus persists this one.
	if cond, ok := pruneConditionFor(conf.Pruned, conf.Unsendable); ok {
		if _, err := setUpdateBodyCondition(mg, cond); err != nil {
			log.Debug("Could not set the update-body condition", "error", err)
		}
	}
	return spoke
}

// pruneConditionFor is the whole decision as a VALUE, so a test can assert what the CR receives. ok is false
// when no update prune applies to this call (no body, no shape), in which case no condition is written.
//
// THE ONE COUPLING TO THE SENDABILITY REPORT (issue 1213). The clean arm may not read True when a top-level
// spec field has no destination in the update: Inspected counts the ASSEMBLED body, so the unassembled
// section is invisible to it and "0 pruned" would be an affirmative false-clean. The result is passed in as
// a value rather than read back off the object's conditions. Only the clean arm is gated: a pruned body is
// already not-True and names its paths, and the disabled and nothing-inspected arms are already Unknown.
func pruneConditionFor(r restclient.PruneReport, u restclient.UnsendableReport) (metav1.Condition, bool) {
	switch {
	case r.Disabled:
		return customcondition.UpdateBodyPruneDisabled(), true
	case !r.Ran:
		return metav1.Condition{}, false
	case r.Inspected == 0:
		return customcondition.UpdateBodyNothingInspected(), true
	case len(r.Removed) == 0 && len(r.Emptied) == 0 && len(u.Fields) > 0:
		return customcondition.UpdateBodyFieldsUnsendable(u.Fields, r.Inspected), true
	case len(r.Removed) == 0 && len(r.Emptied) == 0:
		return customcondition.UpdateBodyComplete(r.Inspected), true
	default:
		return customcondition.UpdateBodyPruned(r.RemovedPaths(), r.Emptied, r.Inspected), true
	}
}

// setUpdateBodyCondition applies the condition only when status, reason or MESSAGE differ. The message is
// compared because it names the paths: setConditionIfChanged keys on status and reason alone, so a changed
// set of pruned paths would otherwise keep a stale message.
func setUpdateBodyCondition(mg *unstructured.Unstructured, want metav1.Condition) (bool, error) {
	for _, existing := range unstructuredtools.GetConditions(mg) {
		if existing.Type == want.Type && existing.Status == want.Status &&
			existing.Reason == want.Reason && existing.Message == want.Message {
			return false, nil
		}
	}
	if err := unstructuredtools.SetConditions(mg, want); err != nil {
		return false, err
	}
	return true, nil
}

// announcePruneEvent is the Event half of announcePrune.
func (h *handler) announcePruneEvent(ctx context.Context, mg *unstructured.Unstructured, conf *restclient.RequestConfiguration, log logging.Logger) bool {
	fp := pruneFingerprint(conf.Pruned)
	stored := mg.GetAnnotations()[annotationPruneAnnounced]
	if fp == "" {
		if stored != "" {
			if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationPruneAnnounced: nil}); err != nil {
				log.Debug("Could not clear the prune announcement record", "error", err)
			}
		}
		return false
	}
	if fp == stored {
		return false
	}

	reason, msg := pruneEventMessage(conf.Pruned)
	h.eventRecorder.Event(mg, event.Warning(reason, "Update", fmt.Errorf("%s", msg)))
	log.Info("The update request omits fields the update schema does not list",
		"kind", mg.GetKind(), "name", mg.GetName(),
		"removed", strings.Join(conf.Pruned.Removed, ","),
		"objectsSentEmpty", strings.Join(conf.Pruned.Emptied, ","))

	if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationPruneAnnounced: fp}); err != nil {
		// The announcement is already made. Losing the record costs a repeat next pass, which is better than
		// failing the update it describes.
		log.Debug("Could not record the prune announcement", "error", err)
	}
	return true
}
