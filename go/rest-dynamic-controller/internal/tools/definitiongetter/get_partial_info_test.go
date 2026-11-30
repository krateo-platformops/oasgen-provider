package getter

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
)

// A credential-stage failure must still hand back the RestDefinition's static Resource (issue 1019), and
// a definition that cannot be found must not.
func TestGetReturnsStaticResourceBesideACredentialError(t *testing.T) {
	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme, map[schema.GroupVersionResource]string{
		{Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions"}: "RestDefinitionList",
	}, restDef("TestResource", nil))
	g := &dynamicGetter{dynamicClient: client, pluralizer: fixedPluralizer{}}

	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "test.io/v1", "kind": "TestResource",
		"metadata": map[string]interface{}{"name": "x", "namespace": "default"},
		"spec":     map[string]interface{}{"configurationRef": map[string]interface{}{"name": "missing"}},
	}}
	info, err := g.Get(cr)
	require.Error(t, err, "the Configuration does not exist")
	require.NotNil(t, info, "the static Resource must travel with a credential-stage error")
	require.Equal(t, "TestResource", info.Resource.Kind)

	other := cr.DeepCopy()
	other.SetKind("Unknown")
	info, err = g.Get(other)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrDefinitionNotFound)
	require.Nil(t, info, "no definition, no Info")
}
