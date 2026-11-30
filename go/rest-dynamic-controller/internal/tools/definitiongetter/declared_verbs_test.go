package getter

import (
	"context"
	"errors"
	"testing"

	"github.com/krateo-platformops/plumbing/managementpolicy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
)

var (
	vObserve = managementpolicy.Observe
	vCreate  = managementpolicy.Create
	vUpdate  = managementpolicy.Update
	vDelete  = managementpolicy.Delete
)

func verbsOf(actions ...string) Resource {
	var r Resource
	for _, a := range actions {
		r.VerbsDescription = append(r.VerbsDescription, VerbsDescription{Action: a})
	}
	return r
}

// The mapping, one row per shape. Expectations are written out as literal sets and never recomputed from
// the function under test. A row that names a verb in `absent` asserts it is NOT in the set, which is the
// half that matters: the runtime withholds exactly what is missing.
func TestDeclaredVerbsOfMapsEachAction(t *testing.T) {
	cases := []struct {
		name    string
		res     Resource
		want    []managementpolicy.Verb
		absent  []managementpolicy.Verb
		wantNil bool
	}{
		{"declares everything", verbsOf("get", "create", "update", "delete"),
			[]managementpolicy.Verb{vObserve, vCreate, vUpdate, vDelete}, nil, false},
		{"NO CREATE (the create half)", verbsOf("get", "update", "delete"),
			[]managementpolicy.Verb{vObserve, vUpdate, vDelete}, []managementpolicy.Verb{vCreate}, false},
		{"NO UPDATE (the update half)", verbsOf("get", "create", "delete"),
			[]managementpolicy.Verb{vObserve, vCreate, vDelete}, []managementpolicy.Verb{vUpdate}, false},
		{"no delete", verbsOf("get", "create", "update"),
			[]managementpolicy.Verb{vObserve, vCreate, vUpdate}, []managementpolicy.Verb{vDelete}, false},
		{"findby alone only observes", verbsOf("findby"),
			[]managementpolicy.Verb{vObserve}, []managementpolicy.Verb{vCreate, vUpdate, vDelete}, false},
		{"list alone only observes", verbsOf("list"),
			[]managementpolicy.Verb{vObserve}, []managementpolicy.Verb{vCreate, vUpdate, vDelete}, false},
		{"dispatch is the create", verbsOf("dispatch", "findby"),
			[]managementpolicy.Verb{vObserve, vCreate}, []managementpolicy.Verb{vUpdate, vDelete}, false},
		{"actions are matched case-insensitively", verbsOf("GET", "Create", " update "),
			[]managementpolicy.Verb{vObserve, vCreate, vUpdate}, []managementpolicy.Verb{vDelete}, false},
		{"updateApiRef declares update without an update verb",
			Resource{VerbsDescription: []VerbsDescription{{Action: "get"}, {Action: "create"}}, UpdateApiRef: &ApiRef{}},
			[]managementpolicy.Verb{vObserve, vCreate, vUpdate}, []managementpolicy.Verb{vDelete}, false},
		{"createApiRef declares create without a create verb",
			Resource{VerbsDescription: []VerbsDescription{{Action: "get"}}, CreateApiRef: &ApiRef{}},
			[]managementpolicy.Verb{vObserve, vCreate}, []managementpolicy.Verb{vUpdate, vDelete}, false},
		{"deleteApiRef declares delete without a delete verb",
			Resource{VerbsDescription: []VerbsDescription{{Action: "get"}}, DeleteApiRef: &ApiRef{}},
			[]managementpolicy.Verb{vObserve, vDelete}, []managementpolicy.Verb{vCreate, vUpdate}, false},
		{"NO INFORMATION: nothing declared at all is nil, not empty", Resource{}, nil, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DeclaredVerbsOf(tc.res)
			require.NoError(t, err, "SUBJECT: the mapping refused a definition it should read")
			if tc.wantNil {
				assert.Nil(t, got, "SUBJECT: no information must be nil (policy alone decides), never an empty slice (declares nothing)")
				return
			}
			assert.ElementsMatch(t, tc.want, got)
			for _, v := range tc.absent {
				assert.NotContains(t, got, v, "SUBJECT: %s must be withheld, so it must be absent from the set", v)
			}
		})
	}
}

// An action the mapping does not know is an ERROR, never a smaller set: a definition RDC cannot read
// completely must not be read as declaring less than it does.
func TestDeclaredVerbsOfRefusesAnActionItDoesNotKnow(t *testing.T) {
	got, err := DeclaredVerbsOf(verbsOf("get", "create", "frobnicate"))
	require.Error(t, err, "SUBJECT: an unknown action was silently ignored")
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "frobnicate")
}

func declDef(name, kind, group string, actions ...string) *unstructured.Unstructured {
	var vd []interface{}
	for _, a := range actions {
		vd = append(vd, map[string]interface{}{"action": a})
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "ogen.krateo.io/v1alpha1",
		"kind":       "RestDefinition",
		"metadata":   map[string]interface{}{"name": name},
		"spec": map[string]interface{}{
			"resourceGroup": group, "oasPath": "/x",
			"resource": map[string]interface{}{"kind": kind, "verbsDescription": vd},
		},
	}}
}

func declaredFor(t *testing.T, g Getter, objs ...runtime.Object) ([]managementpolicy.Verb, error) {
	t.Helper()
	return DeclaredVerbs(context.Background(), g, schema.GroupVersionResource{Group: "test.io", Version: "v1", Resource: "testresources"})
}

func fakeGetter(objs ...runtime.Object) (*dynamicGetter, *fake.FakeDynamicClient) {
	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme, map[schema.GroupVersionResource]string{
		{Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions"}: "RestDefinitionList",
	}, objs...)
	return &dynamicGetter{dynamicClient: client, pluralizer: fixedPluralizer{}}, client
}

func TestDeclaredVerbsReadsTheDefinitionOfTheKindThisProcessServes(t *testing.T) {
	g, _ := fakeGetter(
		declDef("other", "Other", "test.io", "get", "create", "update", "delete"),
		declDef("mine", "TestResource", "test.io", "get", "update", "delete"), // NO create
	)
	got, err := declaredFor(t, g)
	require.NoError(t, err)
	assert.ElementsMatch(t, []managementpolicy.Verb{vObserve, vUpdate, vDelete}, got,
		"SUBJECT: read the wrong definition, or the right one wrongly (a neighbour declares create)")
}

func TestDeclaredVerbsNoDefinitionIsNilNotAnError(t *testing.T) {
	g, _ := fakeGetter(declDef("other", "Other", "test.io", "get"))
	got, err := declaredFor(t, g)
	require.NoError(t, err, "no definition is reported by the handler at reconcile, not by exiting at startup")
	assert.Nil(t, got, "no definition for the kind is no verb information")
}

func TestDeclaredVerbsAGetterWithoutTheCapabilityGivesNil(t *testing.T) {
	got, err := DeclaredVerbs(context.Background(), struct{ Getter }{}, schema.GroupVersionResource{})
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestDeclaredVerbsAListFailureIsAnErrorNotNil(t *testing.T) {
	g, client := fakeGetter()
	client.PrependReactor("list", "restdefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom")
	})
	got, err := declaredFor(t, g)
	require.Error(t, err, "SUBJECT: nil here would let the policy alone authorise a verb the API may not declare")
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "boom")
}

func TestDeclaredVerbsAnUnreadableDefinitionIsAnErrorNotASmallerSet(t *testing.T) {
	g, _ := fakeGetter(declDef("mine", "TestResource", "test.io", "get", "create", "frobnicate"))
	got, err := declaredFor(t, g)
	require.Error(t, err)
	assert.Nil(t, got)
}
