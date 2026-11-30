package restResources

import (
	"context"

	"github.com/krateo-platformops/plumbing/managementpolicy"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The runtime type-asserts the handler for this once per pass. Asserting it here is the compile-time half
// of "the interface is implemented": a signature drift in a runtime bump breaks the build instead of
// silently turning the handler back into one that declares nothing (#1012).
var _ controller.VerbDeclarer = (*handler)(nil)

// SetDeclaredVerbs hands the handler the verbs its RestDefinition declares, read ONCE at startup by
// main.go (getter.DeclaredVerbs). nil, the default, is "no verb information".
func (h *handler) SetDeclaredVerbs(v []managementpolicy.Verb) {
	h.declaredVerbs = append([]managementpolicy.Verb(nil), v...)
	if v == nil {
		h.declaredVerbs = nil
	}
}

// DeclaredVerbs implements controller.VerbDeclarer.
//
// WITHOUT IT a kind that declares no update verb gets Update called anyway: Update logs "API action
// update not found" and returns nil, and the runtime reads nil as success -- Synced=True, a Normal
// UpdatedExternalResource event, "Successfully requested update of external resource" -- for a write that
// was never made. nil-as-success is the runtime's contract, not a bug: it cannot know a write did not
// happen when the handler says it did. The create half is the same defect with a client-build failure
// where the update half has a false success. A set that omits the verb stops the runtime calling it.
//
// CHEAP AND LOCAL, because the runtime asks on every pass before its rate-limit gate: the set was read
// from the RestDefinition once at startup and is held here, so there is no read per pass. One process
// serves one kind, so it is the same for every object, and obj is not consulted. A definition edited
// while the controller runs is not seen until restart, the same limit as the create-recovery window.
//
// nil means "no verb information" (the runtime lets the policy alone decide), and is returned only when
// startup had none to give; see getter.DeclaredVerbsOf for when that is.
func (h *handler) DeclaredVerbs(_ context.Context, _ *unstructured.Unstructured) ([]managementpolicy.Verb, error) {
	if h.declaredVerbs == nil {
		return nil, nil
	}
	return append([]managementpolicy.Verb(nil), h.declaredVerbs...), nil
}
