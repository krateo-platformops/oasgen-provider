package restResources

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// buildResolvedCallConfig assembles a request configuration for a READ-direction call with the verb's
// dependent lookups and resolvers resolved first. Resolution and assembly are ONE step and must never
// again be two.
//
// WHY THIS EXISTS (issue 1296). BuildCallConfig takes the resolved values as its last argument, and the
// write paths supply them: Create, Update, Delete and dispatch all reach it through
// buildTransformedCallConfig, which is handed the output of resolveRequestFields. Every READ path
// called BuildCallConfig directly with a literal nil -- the observe's get and findby, the exists check,
// the partial read, the async polls, the delete-identifier recovery and the dispatch observe.
//
// With resolved nil, applyFieldMapping takes `if !ok { continue }` for every Resolver-backed entry, so a
// declared parameter is silently left off the request. Not intermittently: the pass never ran, so the
// value can never be there.
//
// THE FINDBY CASE IS WHY THIS IS A CORRECTNESS BUG AND NOT A MISSING FEATURE. A dropped PATH parameter
// yields a URL that still parses and the vendor answers 404, which issue 117 already argued is bad
// enough. A dropped QUERY parameter on a findby fails in the opposite direction: it WIDENS the candidate
// set. The lookup then matches an object the CR does not own, the controller adopts it, and the resource
// reports Ready against someone else's record with no error at any layer. Measured against a live vendor
// API: a findby declaring name and a scope filter issued only the name, and adopted a same-named object
// from another scope.
//
// IT COSTS NOTHING FOR A RESOURCE THAT DECLARES NO LOOKUPS. runDependentLookups returns immediately when
// Resource.DependentLookups is empty, and otherwise runs only the lookups these mappings actually need,
// honouring each resolver's own `when` guard. So wiring this into the observe path does not add an API
// call per reconcile to any kind that was not already asking for one.
//
// A RESOLUTION FAILURE FAILS THE CALLER rather than falling through to an unresolved request. That
// mirrors the request-direction guard already above the observe's get/findby decision: a broken
// request-direction declaration must not read as "identity not known", because that routes to findby and,
// for a kind with no findby, to assume-needs-creating -- a create issued because a declaration was
// broken. The same reasoning applies to a lookup that cannot be resolved.
//
// ONE HELPER RATHER THAN AN EDIT PER CALL SITE, for the reason buildTransformedCallConfig gives next
// door: "a feature reaching one path for free through a shared helper and skipping every hand-built one
// is how #249 shipped OAS-3-only." That comment describes the body-transform layer. This is the same
// shape one argument out, and the read paths are the hand-built ones.
func (h *handler) buildResolvedCallConfig(
	ctx context.Context,
	cs *clientSet,
	clientInfo *getter.Info,
	callInfo *builder.CallInfo,
	mg *unstructured.Unstructured,
) (*restclient.RequestConfiguration, error) {
	if callInfo == nil || mg == nil {
		// BuildCallConfig returns nil for these, and the callers each decide what a nil config means.
		// Resolving first would be work for a call that is not going to be made.
		return builder.BuildCallConfig(ctx, callInfo, mg, configurationSpecOf(clientInfo), nil), nil
	}

	resolved, err := h.resolveRequestFields(ctx, cs, clientInfo, callInfo.FieldMapping, mg)
	if err != nil {
		return nil, fmt.Errorf("resolving request fields for %s: %w", callInfo.Method, err)
	}

	return builder.BuildCallConfig(ctx, callInfo, mg, configurationSpecOf(clientInfo), resolved), nil
}

// configurationSpecOf reads clientInfo.ConfigurationSpec without assuming clientInfo is non-nil. Every
// current caller holds a non-nil clientInfo, but the nil-callInfo branch above exists precisely to
// preserve a caller's own nil handling, so this must not panic on the way there.
func configurationSpecOf(clientInfo *getter.Info) map[string]interface{} {
	if clientInfo == nil {
		return nil
	}
	return clientInfo.ConfigurationSpec
}
