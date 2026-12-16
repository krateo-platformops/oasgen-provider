//go:build unit

package restResources

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/text"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ISSUE 1296. A findby's declared narrowing filter, supplied by a dependent lookup, must reach the query.
//
// WHY THIS IS A CORRECTNESS TEST AND NOT A FEATURE TEST. A dropped PATH parameter still yields a URL that
// parses, so the vendor answers 404 and the reconciler acts on not-found -- bad, and already fixed once
// for jq failures (issue 117). A dropped QUERY parameter on a findby fails the other way: the listing is
// WIDER than declared, isItemMatch is handed candidates the CR never meant to be compared against, and
// under the default OR policy a match on the natural key alone adopts an object in another scope. The
// resource then reports Ready against a record it does not own, with no error at any layer. Measured
// against a live vendor API before this fix.

const lookupDomainByName = "domainByName"

// checksFixture builds a findby whose `domain_id` filter is supplied ONLY by a dependent lookup -- the
// shape that is inert without a resolve pass, because the CR carries no such field to fall back to.
func resolverBackedFindby() (*getter.Info, *builder.CallInfo, *unstructured.Unstructured) {
	info := &getter.Info{URL: "http://vendor.invalid"}
	info.Resource.DependentLookups = []getter.DependentLookup{
		{Name: lookupDomainByName, Method: "GET", Path: "/v3/domains", Select: ".id"},
	}

	callInfo := &builder.CallInfo{
		Path:   "/v3/projects",
		Method: "GET",
		Action: apiaction.FindBy,
		// The OAS declares both as query parameters of this operation. Required, because for a findby the
		// builder deliberately WITHHOLDS query auto-fill (issue 1090) -- a findby's filters may only arrive
		// through an explicit inQuery mapping. That is exactly what makes issue 1296 bite: the one channel
		// a findby filter has is the one the missing resolve pass silenced.
		ReqParams: &builder.RequestedParams{
			Query: text.NewStringSet("name", "domain_id"),
		},
		FieldMapping: []getter.FieldMappingItem{
			// The natural key, straight off the CR. This one was never broken, and it is here so the
			// assertions can tell "the whole mapping pass is dead" from "only the resolver half is".
			{InQuery: "name", InCustomResource: "spec.project.name"},
			// The filter under test. No InCustomResource at all: nothing can supply it but the resolver.
			{InQuery: "domain_id", Resolver: &getter.FieldResolver{
				Type:            "dependentLookup",
				DependentLookup: &getter.DependentLookupRef{Name: lookupDomainByName},
			}},
		},
	}

	mg := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"project": map[string]any{"name": "example-project"}},
	}}
	mg.SetNamespace("ns1")
	mg.SetName("r1")
	return info, callInfo, mg
}

func TestAFindbyResolverBackedQueryParameterIsSent(t *testing.T) {
	info, callInfo, mg := resolverBackedFindby()

	rec := newRecordingClient()
	rec.body = map[string]any{"id": "dom-abc123"}
	h := &handler{logger: logging.NewNopLogger()}

	conf, err := h.buildResolvedCallConfig(context.Background(), setFor(info, rec), info, callInfo, mg)
	require.NoError(t, err)
	require.NotNil(t, conf)

	// THE ASSERTION THE FIX IS ABOUT.
	require.Equal(t, "dom-abc123", conf.Query["domain_id"],
		"the findby declares a domain_id filter supplied by a dependent lookup. Absent here, the request "+
			"goes out listing on the natural key alone, which WIDENS the candidate set rather than failing, "+
			"and the match then adopts an object from another scope")

	// INSTRUMENT CHECK. If the plain mapping were also missing, the assertion above would be telling us
	// the whole pass is dead rather than that the resolver half works.
	require.Equal(t, "example-project", conf.Query["name"],
		"the plain spec-sourced filter must be unaffected")
}

// THE POSITIVE CONTROL, AND IT IS THE PRE-FIX CODE PATH VERBATIM.
//
// Without this, the test above proves only that SOMETHING produced a query parameter -- it cannot show
// that the old construction failed to. This drives the identical fixture through the call the two observe
// paths used to make, a literal nil for `resolved`, and asserts the filter is absent. If this ever starts
// passing, `resolved` has stopped being the channel that carries the value and the test above is no longer
// measuring what it claims.
func TestTheOldDirectCallDropsTheResolverBackedFilter(t *testing.T) {
	info, callInfo, mg := resolverBackedFindby()

	conf := builder.BuildCallConfig(context.Background(), callInfo, mg, info.ConfigurationSpec, nil)
	require.NotNil(t, conf)

	_, present := conf.Query["domain_id"]
	require.False(t, present,
		"with resolved nil, applyFieldMapping takes `if !ok { continue }` for the resolver-backed entry. "+
			"This is the defect issue 1296 reports, reproduced here so the fix above has something to beat")

	require.Equal(t, "example-project", conf.Query["name"],
		"and the plain filter went out regardless, which is why the request looked well-formed: the vendor "+
			"received a VALID, NARROWER-THAN-DECLARED query and answered it successfully")
}

// A RESOLUTION FAILURE MUST FAIL THE CALLER, not fall through to an unresolved request.
//
// The alternative -- returning the config with the parameter missing -- is the widened request again, this
// time with an error available and discarded. The observe paths propagate this, which is the same stance
// the request-direction guard above the get/findby decision already takes: a broken request-direction
// declaration must not read as "identity not known".
func TestAFailedLookupFailsTheCallRatherThanWideningTheQuery(t *testing.T) {
	info, callInfo, mg := resolverBackedFindby()

	rec := newRecordingClient()
	rec.callErr = context.DeadlineExceeded
	h := &handler{logger: logging.NewNopLogger()}

	conf, err := h.buildResolvedCallConfig(context.Background(), setFor(info, rec), info, callInfo, mg)
	require.Error(t, err, "a lookup that could not be resolved must fail the call, not widen it")
	require.Nil(t, conf, "and must not hand back a configuration the caller might send anyway")
}

// THE STRUCTURAL HALF, named by transformedcallconfig_test.go's bodyless map.
//
// The two observe paths are only fixed for as long as they keep going through the resolving helper. A
// future edit that reinstates a direct builder.BuildCallConfig call in restResources.go reinstates the
// bug, silently, and every test above still passes because they exercise the helper rather than the
// call site. This asserts the LINK rather than the ends.
func TestTheIdentityReadsGoThroughTheResolvingHelper(t *testing.T) {
	// The four reads that decide WHICH object is acted on. Each is listed with what a dropped filter costs
	// there, because that is the reason this set is drawn where it is and not around "every read".
	identityReads := map[string]struct {
		calls int
		cost  string
	}{
		"restResources.go": {2, "observe's get and findby: a widened listing is matched and the CR adopts " +
			"an object in another scope, reporting Ready against a record it does not own"},
		"exists.go": {1, "the existence probe decides whether a create happens: a wrong match reports " +
			"'it exists', the create is skipped, and the CR binds to someone else's record"},
		"delete_identifier_recovery.go": {1, "this findby re-derives the identifier a DELETE is issued " +
			"against: a wrong match deletes another scope's object"},
		// Not an identity read in its own right -- it is here because it must MATCH observe's get. The
		// object a partial merge overlays onto has to be the object observe compares against, so if one
		// of the two resolves its addressing and the other does not, they address different objects and
		// the merge writes a field read from somewhere else.
		"partial_read.go": {1, "this get must resolve to the same URL as observe's get; diverging means " +
			"the merge base is a different object from the one observe compared"},
	}

	for file, want := range identityReads {
		raw, err := os.ReadFile(file)
		require.NoErrorf(t, err, "reading %s", file)
		body := string(raw)

		require.NotContainsf(t, body, "builder.BuildCallConfig(",
			"%s must build through h.buildResolvedCallConfig, which resolves the verb's dependent lookups "+
				"and resolvers first. A direct call passes nil for `resolved`, so every Resolver-backed "+
				"mapping is dropped by applyFieldMapping's `if !ok { continue }` -- issue 1296. Cost here: %s",
			file, want.cost)

		require.Equalf(t, want.calls, strings.Count(body, "h.buildResolvedCallConfig("),
			"%s must route all %d of its identity reads through the helper. Cost of missing one: %s",
			file, want.calls, want.cost)
	}
}
