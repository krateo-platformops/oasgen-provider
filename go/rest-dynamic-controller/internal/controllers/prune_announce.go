package restResources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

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

	// pruneEventBudget is the longest note this announcement will put on an Event. The API server refuses
	// a note over 1024 characters WITHOUT retry, so the event is lost silently (issue 967). 700 leaves
	// room for anything the recorder adds. The full, untruncated list is always in the log line.
	pruneEventBudget = 700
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
// The emptied sentence is never truncated away; the leaf list is cut to fit pruneEventBudget and says how
// many it left out.
func pruneEventMessage(r restclient.PruneReport) (event.Reason, string) {
	reason := reasonUpdatePruned
	var head string
	if len(r.Emptied) > 0 {
		reason = reasonUpdateEmptiedObject
		head = fmt.Sprintf("OBJECT SENT EMPTY: %s sent as {} because every key the CR carried under it was "+
			"removed. An empty object is not the same request as an absent key, and a vendor that replaces "+
			"an object wholesale will clear it. ", strings.Join(r.Emptied, ", "))
	}
	const tail = "Not sent because the update schema does not list them; add them to it if they must be sent."
	lead := fmt.Sprintf("%sThe update request omits %d field(s): ", head, len(r.Removed))

	// Fit as many leaves as the budget allows, always leaving room for the count of the rest.
	const more = " (+%d more, see the controller log). "
	var shown []string
	used := len(lead) + len(tail) + len(fmt.Sprintf(more, 9999))
	for _, p := range r.Removed {
		if used+len(p)+2 > pruneEventBudget && len(shown) > 0 {
			break
		}
		shown = append(shown, p)
		used += len(p) + 2
	}
	msg := lead + strings.Join(shown, ", ")
	if rest := len(r.Removed) - len(shown); rest > 0 {
		msg += fmt.Sprintf(more, rest)
	} else {
		msg += ". "
	}
	return reason, msg + tail
}

// announcePrune says what the update prune removed, once per change in the removed set, and reports whether
// it spoke. The convention is remote_only_keys.go's, which is the nearest comparable step: an Event plus a
// log.Info, edge-triggered by an annotation, never a Ready condition (a reason a consumer does not map
// holds a parent at Creating for as long as the state lasts, and this state is not unhealthy), and a failure
// to record the fingerprint never fails the update.
//
// It takes the request configuration so it reads the report from where the builder left it, and it returns
// nothing the caller could substitute for the body. Silence is the state of "nothing removed"; a removal
// that later stops clears the stored fingerprint, so if it returns it is announced again.
func (h *handler) announcePrune(ctx context.Context, mg *unstructured.Unstructured, conf *restclient.RequestConfiguration, log logging.Logger) bool {
	if mg == nil || conf == nil {
		return false
	}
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
