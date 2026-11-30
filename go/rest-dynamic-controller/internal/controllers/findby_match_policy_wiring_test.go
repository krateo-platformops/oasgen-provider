package restResources

import (
	"os"
	"testing"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// identifiersMatchPolicy is PER-VERB -- spec.resource.verbsDescription[i].identifiersMatchPolicy -- and
// configure copies it onto the client only from the findby verb. The identifiers themselves are
// resource-level (spec.resource.identifiers).
//
// This boundary had no test, and it is the one that decides whether #444's opt-out works at all. The
// client-package arms prove that a client carrying "AND" produces no subset report
// (TestANDPolicyWithAllIdentifiersMatchingProducesNoReport); these prove the string actually ARRIVES
// there from the CR. Either half alone is satisfied by a wiring that silently never applies: an operator
// who declared AND would keep OR's behaviour AND keep getting the report, with nothing to show why.
//
// cli.IdentifiersMatchPolicy is the contract boundary the two halves meet on, so both sides assert on it
// by that name and on the same literal value.

// policyCR is the reconcile's object. configure reads meta.IsVerbose(c.mg) and assigns cli.Resource from
// it, so it must be a real object: every production caller passes the one the informer handed the
// reconcile (exists.go:102, restResources.go:288/891/1117/1336), so nil never occurs there.
func policyCR() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "ogen.krateo.io/v1alpha1",
		"kind":       "Node",
		"metadata":   map[string]interface{}{"name": "child-b", "namespace": "default"},
		"spec":       map[string]interface{}{"chassis": "rack-1", "name": "child-b"},
	}}
}

func policyInfo(verbs ...getter.VerbsDescription) *getter.Info {
	return &getter.Info{
		URL: "configmap://ks/a/a.json",
		Resource: getter.Resource{
			Identifiers:      []string{"chassis", "name"},
			VerbsDescription: verbs,
		},
	}
}

// The AND opt-out declared on the findby verb must reach the matcher.
func TestConfigureCopiesTheFindByVerbsIdentifiersMatchPolicyOntoTheClient(t *testing.T) {
	cs := newClientSet(nil, policyInfo(
		getter.VerbsDescription{Action: "get", Method: "GET", Path: "/x/{id}"},
		getter.VerbsDescription{Action: "findby", Method: "GET", Path: "/x", IdentifiersMatchPolicy: "AND"},
	), policyCR(), false, hostpolicy.Config{}, logging.NewNopLogger())

	cli := &restclient.UnstructuredClient{}
	cs.configure(cli)

	require.Equal(t, "AND", cli.IdentifiersMatchPolicy,
		"the per-verb opt-out must arrive on the field the matcher reads, or declaring AND does nothing")
	assert.Equal(t, []string{"chassis", "name"}, cli.IdentifierFields,
		"identifiers are resource-level, unlike the policy")
}

// Case-insensitively the same verb. "FindBy" is how the action is spelled in apiaction, and a definition
// may use any casing.
func TestConfigureMatchesTheFindByVerbCaseInsensitively(t *testing.T) {
	cs := newClientSet(nil, policyInfo(
		getter.VerbsDescription{Action: "FindBy", Method: "GET", Path: "/x", IdentifiersMatchPolicy: "and"},
	), policyCR(), false, hostpolicy.Config{}, logging.NewNopLogger())

	cli := &restclient.UnstructuredClient{}
	cs.configure(cli)

	assert.Equal(t, "and", cli.IdentifiersMatchPolicy,
		"the policy is lowercased by the matcher, not here, so it must be carried through verbatim")
}

// THE INVERSE CONTROL. The field's contract is "to be set only for findby actions", so a policy declared
// on some other verb must NOT reach the client -- it would otherwise silently change findby's matching
// from a verb that has nothing to do with it. An empty policy leaves the field empty, which the matcher
// defaults to OR.
func TestConfigureIgnoresAnIdentifiersMatchPolicyOnANonFindByVerb(t *testing.T) {
	cs := newClientSet(nil, policyInfo(
		getter.VerbsDescription{Action: "get", Method: "GET", Path: "/x/{id}", IdentifiersMatchPolicy: "AND"},
		getter.VerbsDescription{Action: "findby", Method: "GET", Path: "/x"},
	), policyCR(), false, hostpolicy.Config{}, logging.NewNopLogger())

	cli := &restclient.UnstructuredClient{}
	cs.configure(cli)

	assert.Empty(t, cli.IdentifiersMatchPolicy,
		"AND on the get verb must not opt findby in -- and, read the other way, must not be mistaken for "+
			"an opt-out that was never declared")
}

// A findby verb declaring no policy leaves the field empty, which is the DEFAULTED-TO-OR path: the one
// #444 is about, and the one that still reports. Pinned so that "no declaration" cannot drift into
// something the matcher reads as AND, which would silence the report for every kind that never opted in.
func TestConfigureLeavesThePolicyEmptyWhenFindByDeclaresNone(t *testing.T) {
	cs := newClientSet(nil, policyInfo(
		getter.VerbsDescription{Action: "findby", Method: "GET", Path: "/x"},
	), policyCR(), false, hostpolicy.Config{}, logging.NewNopLogger())

	cli := &restclient.UnstructuredClient{}
	cs.configure(cli)

	assert.Empty(t, cli.IdentifiersMatchPolicy,
		"omitted means OR by default, which is exactly the configuration that lost data in #444")
}

// identifierComparison is per-verb like the policy, copied only from the findby verb.
func TestConfigureCopiesTheFindByVerbsIdentifierComparisonOntoTheClient(t *testing.T) {
	cs := newClientSet(nil, policyInfo(
		getter.VerbsDescription{Action: "get", Method: "GET", Path: "/x/{id}", IdentifierComparison: "exact"},
		getter.VerbsDescription{Action: "findby", Method: "GET", Path: "/x", IdentifierComparison: "caseFold"},
	), policyCR(), false, hostpolicy.Config{}, logging.NewNopLogger())

	cli := &restclient.UnstructuredClient{}
	cs.configure(cli)
	require.Equal(t, "caseFold", cli.IdentifierComparison)
}

func TestConfigureIgnoresAnIdentifierComparisonOnANonFindByVerb(t *testing.T) {
	cs := newClientSet(nil, policyInfo(
		getter.VerbsDescription{Action: "get", Method: "GET", Path: "/x/{id}", IdentifierComparison: "caseFold"},
		getter.VerbsDescription{Action: "findby", Method: "GET", Path: "/x"},
	), policyCR(), false, hostpolicy.Config{}, logging.NewNopLogger())

	cli := &restclient.UnstructuredClient{}
	cs.configure(cli)
	assert.Empty(t, cli.IdentifierComparison)
}

// identifierComparison: caseFold means "case is not significant for this identifier" in drift too (#1007),
// for the declared identifier paths only and under EVERY compareScope. updatable does not take the
// identifier out of drift in practice (a consumer measured it in every update body), so without the fold an
// adoption would be followed by a PATCH name=UPPER that re-cases the pre-existing object.
//
// The comparer here is built exactly as restResources.go builds it: WithCaseFoldPaths(identifierCaseFoldPaths).
func TestIsCRUpdatedFoldsACaseOnlyIdentifierDifferenceUnderEveryScope(t *testing.T) {
	foldedResource := &getter.Resource{
		Identifiers:      []string{"name"},
		VerbsDescription: []getter.VerbsDescription{{Action: "findby", IdentifierComparison: "caseFold"}},
	}
	exactResource := &getter.Resource{
		Identifiers:      []string{"name"},
		VerbsDescription: []getter.VerbsDescription{{Action: "findby", IdentifierComparison: "exact"}},
	}
	unsetResource := &getter.Resource{
		Identifiers:      []string{"name"},
		VerbsDescription: []getter.VerbsDescription{{Action: "findby"}},
	}

	// scopeFields as restResources.go computes them: identifiers + additionalStatusFields, or for updatable
	// the update body's paths (which, per the measured chart, include the identifier).
	scopeFields := map[string][]string{
		"":                               nil,
		compareScopeFullSpec:             nil,
		compareScopeIdentifiersAndStatus: {"name", "etag"},
		compareScopeUpdatable:            {"name", "description"},
	}

	run := func(res *getter.Resource, scope string, spec, vendor map[string]interface{}) bool {
		t.Helper()
		mg := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
		cmp := comparison.NewComparer(nil).WithCaseFoldPaths(identifierCaseFoldPaths(res))
		got, err := isCRUpdated(mg, vendor, scope, scopeFields[scope], cmp)
		require.NoError(t, err)
		return got.IsEqual
	}

	for scope := range scopeFields {
		t.Run("scope="+scope, func(t *testing.T) {
			// identifier, case-only difference, caseFold: NOT drift
			assert.True(t, run(foldedResource, scope,
				map[string]interface{}{"name": "MYREPO"}, map[string]interface{}{"name": "myrepo"}),
				"a case-only identifier difference must not be drift under caseFold")

			// identifier differing by more than case: drift
			assert.False(t, run(foldedResource, scope,
				map[string]interface{}{"name": "MyRepo"}, map[string]interface{}{"name": "MyRepo2"}),
				"MyRepo vs MyRepo2 is a real difference")

			// exact and unset: the default is unchanged, a case-only difference is still drift
			assert.False(t, run(exactResource, scope,
				map[string]interface{}{"name": "MYREPO"}, map[string]interface{}{"name": "myrepo"}),
				"exact: case-only identifier difference stays drift")
			assert.False(t, run(unsetResource, scope,
				map[string]interface{}{"name": "MYREPO"}, map[string]interface{}{"name": "myrepo"}),
				"unset: case-only identifier difference stays drift")

			// non-string identifier value: unchanged behaviour
			numeric := &getter.Resource{
				Identifiers:      []string{"name"},
				VerbsDescription: []getter.VerbsDescription{{Action: "findby", IdentifierComparison: "caseFold"}},
			}
			assert.False(t, run(numeric, scope,
				map[string]interface{}{"name": 7}, map[string]interface{}{"name": 8}))
			assert.True(t, run(numeric, scope,
				map[string]interface{}{"name": 7}, map[string]interface{}{"name": 7}))
		})
	}

	// THE NEGATIVE CONTROLS: the fold is scoped to the declared identifiers and is not a general drift fold.
	t.Run("a non-identifier spec field with a case-only difference is STILL drift", func(t *testing.T) {
		for _, scope := range []string{"", compareScopeFullSpec, compareScopeUpdatable} {
			assert.False(t, run(foldedResource, scope,
				map[string]interface{}{"name": "myrepo", "description": "ABC"},
				map[string]interface{}{"name": "myrepo", "description": "abc"}),
				"scope %q: description is not an identifier, so its case difference stays drift under caseFold", scope)
		}
	})
	t.Run("additionalStatusFields with a case-only difference are STILL drift", func(t *testing.T) {
		// etag is in the identifiersAndStatus scope but is not an identifier, so it is not folded.
		assert.False(t, run(foldedResource, compareScopeIdentifiersAndStatus,
			map[string]interface{}{"name": "myrepo", "etag": "ABC"},
			map[string]interface{}{"name": "myrepo", "etag": "abc"}))
	})
}

// The fold paths are the declared identifiers, taken from the findby verb only, and CLONED: Identifiers is a
// shared slice (see populateStatusFields) and nothing derived from it may write into its backing array.
func TestIdentifierCaseFoldPaths(t *testing.T) {
	ids := make([]string, 2, 4) // spare capacity: an append would write into the backing array
	ids[0], ids[1] = "name", "owner.login"

	got := identifierCaseFoldPaths(&getter.Resource{
		Identifiers:      ids,
		VerbsDescription: []getter.VerbsDescription{{Action: "findby", IdentifierComparison: "caseFold"}},
	})
	assert.Equal(t, []string{"name", "owner.login"}, got)

	got = append(got, "extra")
	got[0] = "MUTATED"
	assert.Equal(t, "name", ids[0], "the result must not alias Resource.Identifiers")
	assert.Equal(t, "", ids[:cap(ids)][2], "an append to the result must not reach Resource.Identifiers' spare capacity")

	assert.Nil(t, identifierCaseFoldPaths(&getter.Resource{Identifiers: ids,
		VerbsDescription: []getter.VerbsDescription{{Action: "findby", IdentifierComparison: "exact"}}}))
	assert.Nil(t, identifierCaseFoldPaths(&getter.Resource{Identifiers: ids,
		VerbsDescription: []getter.VerbsDescription{{Action: "findby"}}}))
	assert.Nil(t, identifierCaseFoldPaths(&getter.Resource{Identifiers: ids,
		VerbsDescription: []getter.VerbsDescription{{Action: "get", IdentifierComparison: "caseFold"}}}),
		"only the findby verb's setting counts")
	assert.Nil(t, identifierCaseFoldPaths(nil))
}

// The drift comparer is built at ONE place (observe, restResources.go). The unit tests above exercise the
// pieces; the observe path itself needs a cluster, so this pins the call site: a fold that nothing calls is
// dead configuration that every other check passes.
func TestObserveBuildsTheDriftComparerWithTheCaseFoldPaths(t *testing.T) {
	src, err := os.ReadFile("restResources.go")
	require.NoError(t, err)
	assert.Contains(t, string(src), "WithCaseFoldPaths(identifierCaseFoldPaths(&clientInfo.Resource))")
}
