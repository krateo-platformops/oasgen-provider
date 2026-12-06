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

// A FINDBY QUERY PARAMETER IS NO LONGER FILLED FROM A FIELD BY NAME (issue 1090), AND THAT IS ANNOUNCED.
//
// BREAKING: a kind that relied on the auto-fill stops sending that filter, and a findby that stops
// filtering may match more than it did. Silence would be the failure mode, so the builder reports the
// parameters it withheld (RequestConfiguration.FindByQueryNotFilled, already reconciled against every
// explicit writer) and this says so.
//
// The channel is prune_announce.go's and remote_only_keys.go's: a Warning Event plus a log line, once per
// CHANGE of the set (an annotation holds a fingerprint), never a Ready condition. A Ready=False with a
// reason a consumer does not map would hold a parent at Creating for as long as the state lasts, and this
// state is steady. No dedicated condition type is added: unlike the update prune, the remedy is a
// one-time edit to the RestDefinition, and an Event plus the log carries it.
const (
	annotationFindByQueryAnnounced = "krateo.io/findby-query-announced"

	// reasonFindByQueryNotFilled: a findby query parameter shares a name with a field and is no longer
	// filled from it.
	reasonFindByQueryNotFilled event.Reason = "FindByQueryNotAutoFilled"
)

func findByQueryFingerprint(names []string) string {
	if len(names) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte("findbyQuery=" + strings.Join(names, ",")))
	return hex.EncodeToString(sum[:8])
}

// findByQueryMessage states the fact before the remedy, names the verb and the parameters, and keeps the
// remedy last so a clamp cannot cut it. The list is capped to leave room for the fixed text.
//
// THE REMEDY NAMES ITS PRECONDITION: the mapping must be sourced from the parameter's OWN field. A mapping
// sourced from a different field removes the parameter's own property from the generated CRD (the spec
// builder drops a property a request-direction fieldMapping supplies), so a CR that still sets it is
// refused by a strict client. Measured by a consumer, on a CRD generated both ways. This is an Event on a
// live resource, read by someone who may not have the definition open, so the remedy is stated whole.
func findByQueryMessage(names []string) string {
	room := eventMessageBudget - len(renderFindByQuery(len(names), ""))
	return renderFindByQuery(len(names), capList(names, ", ", room))
}

// renderFindByQuery is the fixed prose around the (already capped) parameter list. Split out so a test can
// measure the headroom it leaves for the list, as TestFixedTextLeavesRoomForTheLists does for its siblings.
func renderFindByQuery(count int, list string) string {
	const tail = "The findby request no longer sends them, so it may match more than it did. If a parameter is a " +
		"safe filter, supply it explicitly with an inQuery fieldMapping on the findby verb, sourced from the " +
		"parameter's own field (inCustomResource: spec.<name>): a mapping sourced from a different field " +
		"removes that field from the generated CRD, so a CR that sets it loses the value silently and a " +
		"strict client is refused. Leave it out if the vendor can change that property on the resource, " +
		"because the filter would then exclude it and a duplicate would be created."
	return fmt.Sprintf("The findby verb declares %d query parameter(s) that share a name with a field "+
		"and are no longer filled from it automatically: %s. %s", count, list, tail)
}

// announceFindByQuery says which findby query parameters were not auto-filled: an Event once per change in
// the set, plus a log line. It reports whether it spoke. Visibility only: it reads the report and changes
// nothing about the request.
func (h *handler) announceFindByQuery(ctx context.Context, mg *unstructured.Unstructured, conf *restclient.RequestConfiguration, log logging.Logger) bool {
	if mg == nil || conf == nil {
		return false
	}
	fp := findByQueryFingerprint(conf.FindByQueryNotFilled)
	stored := mg.GetAnnotations()[annotationFindByQueryAnnounced]
	if fp == "" {
		if stored != "" {
			if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationFindByQueryAnnounced: nil}); err != nil {
				log.Debug("Could not clear the findby query announcement record", "error", err)
			}
		}
		return false
	}
	if fp == stored {
		return false
	}
	h.emitFindByQuery(mg, conf, log)
	if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationFindByQueryAnnounced: fp}); err != nil {
		log.Debug("Could not record the findby query announcement", "error", err)
	}
	return true
}

// emitFindByQuery is the Event and the log line, with no bookkeeping.
func (h *handler) emitFindByQuery(mg *unstructured.Unstructured, conf *restclient.RequestConfiguration, log logging.Logger) {
	h.eventRecorder.Event(mg, event.Warning(reasonFindByQueryNotFilled, "Observe", fmt.Errorf("%s", findByQueryMessage(conf.FindByQueryNotFilled))))
	log.Info("The findby verb declares query parameters that are no longer filled from a field of the same name",
		"kind", mg.GetKind(), "name", mg.GetName(), "verb", "findby",
		"parameters", strings.Join(conf.FindByQueryNotFilled, ","))
}

// announceFindByQueryEventOnly is for the findby call sites that must NOT write to the object.
//
// It speaks the same Event and log line as announceFindByQuery but records no annotation: announceFindByQuery
// patches metadata and rebinds *mg to the server's copy, which the existence check forbids (its contract is
// "writes nothing") and which would drop the in-memory status the delete-recovery path is about to write. The
// price is no once-per-change edge: it speaks on each pass through that path, and relies on the event
// recorder to aggregate identical Events. Both paths are rare (create recovery for about 2 minutes; a delete
// whose identifier is unresolved), so that is bounded.
func (h *handler) announceFindByQueryEventOnly(mg *unstructured.Unstructured, conf *restclient.RequestConfiguration, log logging.Logger) {
	if mg == nil || conf == nil || len(conf.FindByQueryNotFilled) == 0 {
		return
	}
	h.emitFindByQuery(mg, conf, log)
}
