package getter

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/yaml"
)

// THE SILENT-INERTNESS GUARD for omitUnchanged (issue 1314), the same one TestConflictNotCreatedSurvivesTheMirror
// exists for. The controller does not share the oasgen API type: it decodes its own mirror with one lenient
// json.Unmarshal, so a field added to the API type and forgotten here parses, validates, appears in the CRD
// and does nothing, with no other test failing.
//
// THIS REPO HAS SHIPPED THAT TWICE. OASPath was absent from the controller's struct until #220 -- the
// generator built a correct CRD from the second document, the controller executed every verb against the
// first, and the feature "worked at no released version". Issue 1013 is the other. Two instances make it a
// pattern, not an accident, which is why this test is written before the behaviour that consumes the field
// rather than after.
//
// The consuming behaviour lands in a later change; until then this is the whole of the field's contract on
// the controller side, and it is the assertion that would have caught both prior cases.
func TestOmitUnchangedSurvivesTheRoundTripToTheController(t *testing.T) {
	const manifest = `
apiVersion: ogen.krateo.io/v1alpha1
kind: RestDefinition
metadata:
  name: def-project
spec:
  resourceGroup: test.io
  oasPath: /x
  resource:
    kind: TeamProject
    verbsDescription:
      - action: update
        method: PATCH
        path: /{organization}/_apis/projects/{projectId}
        omitUnchanged:
          - name
      - action: get
        method: GET
        path: /{organization}/_apis/projects/{projectId}
`
	obj := map[string]interface{}{}
	require.NoError(t, yaml.Unmarshal([]byte(manifest), &obj))
	def := &unstructured.Unstructured{Object: obj}

	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme, map[schema.GroupVersionResource]string{
		{Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions"}: "RestDefinitionList",
	}, def)
	g := &dynamicGetter{dynamicClient: client, pluralizer: fixedPluralizer{}}

	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "test.io/v1", "kind": "TeamProject",
		"metadata": map[string]interface{}{"name": "x", "namespace": "default"},
		"spec":     map[string]interface{}{},
	}}
	info, err := g.Get(cr)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Len(t, info.Resource.VerbsDescription, 2, "control: both verbs decoded")

	update, get := info.Resource.VerbsDescription[0], info.Resource.VerbsDescription[1]
	require.Equal(t, "update", update.Action)
	require.Equal(t, []string{"name"}, update.OmitUnchanged,
		"omitUnchanged parsed on the API side and never arrived in the controller -- the #220 failure, "+
			"where a correct CRD is generated and the controller ignores the field")

	// THE CONTROL. Without it the assertion above would also pass if the decoder populated every verb's
	// list from somewhere, or if an empty declaration came back non-nil: a verb that declares nothing must
	// come back with nothing.
	require.Nil(t, get.OmitUnchanged, "a verb that declares no omitUnchanged keeps none")
}
