//go:build unit

package restResources

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
)

// ISSUE 1300. A dependent lookup whose referent does not exist YET must not fail the observe.
//
// Issue 1296 made the read paths resolve dependent lookups for the first time, so errLookupReferentMissing
// became reachable from Observe -- where, unlike every write path, nothing tested for it. A sibling CR
// that had simply not reconciled yet therefore surfaced as `observe failed: resolving request fields for
// GET: ... found no item matching ...`, measured on a live cluster by a consumer.
//
// WHY THE OBSERVATION MUST REPORT ResourceExists: true. Reporting absence enqueues a Create, and a create
// issued because a referent had not appeared yet is the duplicate-create class this whole area exists to
// prevent. The assertion below pins that, not merely the absence of an error -- an implementation that
// returned {false, false} with no error would "fix" the symptom and cause a worse defect.
func TestObserveWaitsForAMissingReferentInsteadOfFailing(t *testing.T) {
	const lookupName = "domainId"

	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oas.yaml":
			_, _ = io.WriteString(w, `
openapi: 3.0.3
info: {title: w, version: "1.0"}
servers: [{url: "http://`+r.Host+`"}]
paths:
  /w:
    get:
      responses: {"200": {description: ok, content: {application/json: {schema: {type: array, items: {type: object, properties: {name: {type: string}}}}}}}}
  /domains:
    get:
      responses: {"200": {description: ok, content: {application/json: {schema: {type: array, items: {type: object, properties: {id: {type: string}, name: {type: string}}}}}}}}
`)
		case "/domains":
			// The OAS document above MUST declare /domains too. Without it the lookup fails with
			// "path not found: /domains" -- a SETUP failure that is not the error under test, and that
			// would make this test fail for a reason unrelated to issue 1300.
			// The referent does not exist yet: an empty collection, so the match finds no item. This is
			// the ordering race, not a misconfiguration -- onMissing defaults to requeue.
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[]`)
		case "/w":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer vendor.Close()

	k := scKind{actions: []string{"findby", "create", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n", "domainName": "keycloak"}, nil)

	res := e.info.Resource
	res.DependentLookups = []getter.DependentLookup{{
		Name: lookupName, Method: "GET", Path: "/domains",
		Match: &getter.LookupMatch{
			ItemsAt:                  ".",
			WhereField:               "name",
			EqualsFromCustomResource: "spec.domainName",
			SelectField:              "id",
		},
	}}
	for i := range res.VerbsDescription {
		if res.VerbsDescription[i].Action == "findby" {
			// newSCEnv maps every verb to PUT; a findby is a GET on the collection.
			res.VerbsDescription[i].Method = "GET"
			res.VerbsDescription[i].FieldMapping = []getter.FieldMappingItem{{
				InQuery: lookupName,
				Resolver: &getter.FieldResolver{
					Type:            "dependentLookup",
					DependentLookup: &getter.DependentLookupRef{Name: lookupName},
				},
			}}
		}
	}

	info := &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: res}
	e.h.swaggerInfoGetter = stubGetter{info: info}
	e.h.logger = logging.NewNopLogger()

	cr := e.cr()
	obs, err := e.h.Observe(context.Background(), cr)

	require.NoError(t, err,
		"a referent that does not exist yet is an ordering race, not an observe failure (issue 1300)")
	require.True(t, obs.ResourceExists,
		"the observation must NOT report absence: absence enqueues a Create, and creating because a "+
			"referent had not appeared yet is the duplicate-create class this area exists to prevent")
	require.True(t, obs.ResourceUpToDate,
		"nothing was read, so nothing may be reported as drifted")
	require.NotZero(t, obs.RecheckAfter,
		"the hint is what brings the next observe back to re-resolve the referent")

	// THE WEDGE THIS MUST NOT REINTRODUCE. PendingReferent is Pending -- identical Type, Status and
	// Reason -- so writing it here would latch the `notfound && IsConditionSet(mg, Pending())` guard in
	// Observe. Every later observe would then take the "a create is in flight" branch and report
	// ResourceExists: true for a resource that does not exist, the branch that reports absence becomes
	// unreachable, and Create is never enqueued. A consumer measured that exact wedge on the create path:
	// 29 observes in five minutes, all "External resource is up to date", for a resource never created.
	// The observation above is correct ONLY while no condition is written with it.
	//
	// READ THE STORED OBJECT, NOT THE POINTER WE PASSED IN. `tools.Update` REBINDS mg inside Observe, so
	// the caller's object never sees a later write: asserting on `cr` here passes even when the condition
	// IS written, which was measured -- the branch ran, the condition was visible inside Observe, and the
	// assertion still passed. e.cr() re-reads from the API, which is the only channel that carries the
	// distinction.
	require.False(t, unstructuredtools.IsConditionSet(e.cr(), customcondition.Pending()),
		"the read path must not latch Pending: it would make absence unreportable and wedge the resource")
	require.NotZero(t, obs.RecheckAfter,
		"without a bounded recheck the resource waits for the full resync, which is the stall "+
			"a consumer measured at over five minutes")
}

// The policy row must exist and must hint, on the same ground as its two siblings. recheckPolicy's own
// test fails for a path with no row at all; this pins that this path is HINTED, which is the property
// that turns the Pending report into a bounded retry rather than a wait for the resync.
func TestReferentMissingObserveIsHinted(t *testing.T) {
	rule, ok := recheckPolicy[pathReferentMissingObserve]
	require.True(t, ok, "pathReferentMissingObserve needs a recheckPolicy row")
	require.True(t, rule.hint, "the observe referent-missing path must hint, like its create and dispatch siblings")
	require.False(t, rule.gated,
		"it must not be gated on definitionCanSettle: the referent appearing is what settles this, "+
			"not the kind's own ability to create")
}
