package restResources

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
)

// announceUnsendable writes the RequestBodyAddressable condition (issue 1213): a top-level spec field the
// update has no destination for. A condition and never a Ready one, and no Event: this is steady state, so
// an Event per change would add nothing the condition does not already hold. See
// customcondition.TypeRequestBodyAddressable.
//
// Called after announcePrune for the reason that function gives: patchAnnotations rebinds *mg, which would
// drop a condition set before it. Update's closing UpdateStatus persists it.
func announceUnsendable(mg *unstructured.Unstructured, conf *restclient.RequestConfiguration, log logging.Logger) {
	if mg == nil || conf == nil {
		return
	}
	cond, set := unsendableConditionFor(conf.Unsendable)
	if set {
		if _, err := setUpdateBodyCondition(mg, cond); err != nil {
			log.Debug("Could not set the request-body-addressable condition", "error", err)
		}
		return
	}
	removeCondition(mg, customcondition.TypeRequestBodyAddressable)
}

// unsendableConditionFor is the whole decision as a VALUE. set is false when there is nothing to report,
// which includes the case where the check examined nothing: silence, never a clean result.
func unsendableConditionFor(r restclient.UnsendableReport) (metav1.Condition, bool) {
	if len(r.Fields) == 0 {
		return metav1.Condition{}, false
	}
	return customcondition.SpecFieldNotSendable(r.Fields, r.Inspected), true
}

// removeCondition drops a condition of the given type, so a False one does not outlive the state it
// described.
func removeCondition(mg *unstructured.Unstructured, condType string) {
	existing := unstructuredtools.GetConditions(mg)
	kept := make([]metav1.Condition, 0, len(existing))
	for _, c := range existing {
		if c.Type != condType {
			kept = append(kept, c)
		}
	}
	if len(kept) == len(existing) {
		return
	}
	unstructured.RemoveNestedField(mg.Object, "status", "conditions")
	if len(kept) > 0 {
		_ = unstructuredtools.SetConditions(mg, kept...)
	}
}
