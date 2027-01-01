package restclient

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// identifierComparison is a findby setting: "caseFold" makes string identifiers that differ only in case
// match. These tests choose inputs on which exact and caseFold DISAGREE (MyRepo vs myrepo -- the measured
// Azure DevOps case), because a value both agree on proves nothing about the setting.

func crWith(spec, status map[string]interface{}) *unstructured.Unstructured {
	obj := map[string]interface{}{}
	if spec != nil {
		obj["spec"] = spec
	}
	if status != nil {
		obj["status"] = status
	}
	return &unstructured.Unstructured{Object: obj}
}

func TestIsInResourceIdentifierComparison(t *testing.T) {
	tests := []struct {
		name     string
		spec     map[string]interface{}
		status   map[string]interface{}
		mode     string
		response interface{}
		want     bool
	}{
		{"spec: caseFold, differ only by case, MATCHES", map[string]interface{}{"name": "MyRepo"}, nil, "caseFold", "myrepo", true},
		{"spec: exact, same values, does NOT match", map[string]interface{}{"name": "MyRepo"}, nil, "exact", "myrepo", false},
		{"spec: unset, same values, does NOT match (default unchanged)", map[string]interface{}{"name": "MyRepo"}, nil, "", "myrepo", false},
		{"spec: caseFold, differ by more than case, does NOT match", map[string]interface{}{"name": "MyRepo"}, nil, "caseFold", "myrepo2", false},
		{"spec: caseFold, identical, still matches", map[string]interface{}{"name": "MyRepo"}, nil, "caseFold", "MyRepo", true},
		{"status: caseFold, differ only by case, MATCHES", nil, map[string]interface{}{"name": "MyRepo"}, "caseFold", "myrepo", true},
		{"status: exact, same values, does NOT match", nil, map[string]interface{}{"name": "MyRepo"}, "exact", "myrepo", false},
		{"status: unset, same values, does NOT match", nil, map[string]interface{}{"name": "MyRepo"}, "", "myrepo", false},
		{"status: caseFold, differ by more than case, does NOT match", nil, map[string]interface{}{"name": "MyRepo"}, "caseFold", "MyRepo2", false},
		{"spec mismatch falls through to a status fold match", map[string]interface{}{"name": "other"}, map[string]interface{}{"name": "MyRepo"}, "caseFold", "myrepo", true},
		{"number: caseFold behaves as before (equal)", map[string]interface{}{"n": int64(7)}, nil, "caseFold", int64(7), true},
		{"number: caseFold behaves as before (different)", map[string]interface{}{"n": int64(7)}, nil, "caseFold", int64(8), false},
		{"map: caseFold does NOT fold map string values", map[string]interface{}{"n": map[string]interface{}{"k": "V"}}, nil, "caseFold", map[string]interface{}{"k": "v"}, false},
		{"map: caseFold equal maps still match", map[string]interface{}{"n": map[string]interface{}{"k": "V"}}, nil, "caseFold", map[string]interface{}{"k": "V"}, true},
		{"slice: caseFold does NOT fold elements", map[string]interface{}{"n": []interface{}{"A"}}, nil, "caseFold", []interface{}{"a"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := &UnstructuredClient{Resource: crWith(tt.spec, tt.status)}
			field := "name"
			if _, ok := tt.spec["n"]; ok {
				field = "n"
			}
			got, err := u.isInResource(tt.mode, tt.response, field)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Both policies reach isInResource, so the setting must reach it through isItemMatch for AND and OR alike.
func TestIsItemMatchHonoursIdentifierComparisonForBothPolicies(t *testing.T) {
	t.Attr("okf-feature", "findby-search")
	for _, policy := range []string{"AND", "OR", ""} {
		cr := crWith(map[string]interface{}{"name": "MyRepo", "org": "Acme"}, nil)
		item := map[string]interface{}{"name": "myrepo", "org": "ACME"}

		exact := &UnstructuredClient{IdentifierFields: []string{"name", "org"}, IdentifiersMatchPolicy: policy, Resource: cr}
		ok, _, err := exact.isItemMatch(item)
		require.NoError(t, err)
		assert.False(t, ok, "policy %q, default comparison: case-different identifiers must NOT match", policy)

		fold := &UnstructuredClient{IdentifierFields: []string{"name", "org"}, IdentifiersMatchPolicy: policy, IdentifierComparison: "caseFold", Resource: cr}
		ok, _, err = fold.isItemMatch(item)
		require.NoError(t, err)
		assert.True(t, ok, "policy %q, caseFold: case-different identifiers must match", policy)

		other := map[string]interface{}{"name": "myrepo2", "org": "Other"}
		ok, _, err = fold.isItemMatch(other)
		require.NoError(t, err)
		assert.False(t, ok, "policy %q, caseFold must not match names differing by more than case", policy)
	}
}
