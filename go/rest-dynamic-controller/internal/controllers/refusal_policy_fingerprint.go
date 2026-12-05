package restResources

import (
	"context"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// annotationRefusedPolicyDigest holds the fingerprint of the effective endpoint host policy IN FORCE when a
// create was refused by it (#1115). It is the lifting signal for a CreateFailed refusal: that refusal clears
// when the allowlist or the document's hosts change, neither of which touches the CR, so the CR itself must
// remember what policy refused it. Modelled on annotationAppliedSpecDigest (digest in an annotation).
const annotationRefusedPolicyDigest = "krateo.io/refused-policy-digest"

// recordRefusedPolicy stamps mg with the digest of the policy that just refused its create. Best effort: a
// failure is logged, and the absence of a stamp means "never re-driven", which is today's behaviour, so the
// failure direction is the safe one. patchAnnotations rebinds mg; call it after the status write.
func (h *handler) recordRefusedPolicy(ctx context.Context, mg *unstructured.Unstructured, digest string, log logging.Logger) {
	if digest == "" {
		return
	}
	if mg.GetAnnotations()[annotationRefusedPolicyDigest] == digest {
		return
	}
	if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationRefusedPolicyDigest: digest}); err != nil {
		log.Error(err, "Recording the refusing policy digest", "kind", mg.GetKind())
	}
}

// policyChangedSinceRefusal reports whether a recorded CreateFailed refusal should be retried: the effective
// host policy now differs from the one stamped when the refusal was recorded.
//
// ONLY CreateFailed. AuthorizationDenied (a 403) is deliberately not retried: a server-side role grant lifts
// it with no input this controller can observe, so there is nothing to key on and no timer is invented.
//
// FALSE (keep the refusal) whenever it cannot tell: no stamp (a refusal recorded before this existed), no
// client, or equal digests. Equal digests are what bounds this: a retried create that is refused again
// re-stamps the new digest, so the next observe sees equal digests and does not flip again.
func (h *handler) policyChangedSinceRefusal(ctx context.Context, mg *unstructured.Unstructured, cs *clientSet, refusal *metav1.Condition, log logging.Logger) bool {
	if refusal == nil || refusal.Reason != customcondition.ReasonCreateFailed {
		return false
	}
	stamped := mg.GetAnnotations()[annotationRefusedPolicyDigest]
	if stamped == "" || cs == nil {
		return false
	}
	cli, err := cs.For(ctx, string(apiaction.Create))
	if err != nil {
		log.Debug("Could not build the create client to compare the endpoint policy", "error", err.Error())
		return false
	}
	current := cli.PolicyDigest()
	if current == "" || current == stamped {
		return false
	}
	log.Info("The endpoint host policy changed since the create was refused; re-driving create once",
		"kind", mg.GetKind(), "stamped", stamped, "current", current)
	return true
}
