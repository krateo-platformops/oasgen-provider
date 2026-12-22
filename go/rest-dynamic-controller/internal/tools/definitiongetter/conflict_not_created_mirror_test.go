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

// THE SILENT-INERTNESS GUARD (issue 1013). The controller does not share the oasgen API type: it decodes
// its own mirror with one lenient json.Unmarshal. A field added to the API type and forgotten here parses,
// validates, appears in the CRD and does nothing, and no other test fails. This decodes a real
// RestDefinition, as written by an author, through the real Get and asserts the field arrives populated.
func TestConflictNotCreatedSurvivesTheMirror(t *testing.T) {
	const manifest = `
apiVersion: ogen.krateo.io/v1alpha1
kind: RestDefinition
metadata:
  name: def-feed
spec:
  resourceGroup: test.io
  oasPath: /x
  resource:
    kind: Feed
    verbsDescription:
      - action: create
        method: POST
        path: /{organization}/_apis/packaging/feeds
        conflictNotCreated:
          - path: .typeKey
            equals: [FeedNotReleasedException]
        conflictNotCreatedBody:
          inline: '.typeKey == "FeedNotReleasedException"'
      - action: get
        method: GET
        path: /feeds/{id}
`
	obj := map[string]interface{}{}
	require.NoError(t, yaml.Unmarshal([]byte(manifest), &obj))
	def := &unstructured.Unstructured{Object: obj}

	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme, map[schema.GroupVersionResource]string{
		{Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions"}: "RestDefinitionList",
	}, def)
	g := &dynamicGetter{dynamicClient: client, pluralizer: fixedPluralizer{}}

	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "test.io/v1", "kind": "Feed",
		"metadata": map[string]interface{}{"name": "x", "namespace": "default"},
		"spec":     map[string]interface{}{},
	}}
	info, err := g.Get(cr)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Len(t, info.Resource.VerbsDescription, 2, "control: both verbs decoded")

	create, get := info.Resource.VerbsDescription[0], info.Resource.VerbsDescription[1]
	require.Equal(t, "create", create.Action)
	require.Equal(t, []ConflictNotCreatedMatcher{{Path: ".typeKey", Equals: []string{"FeedNotReleasedException"}}},
		create.ConflictNotCreated, "the knob parsed on the API side and never arrived in the controller")
	require.NotNil(t, create.ConflictNotCreatedBody, "the predicate parsed on the API side and never arrived in the controller")
	require.Equal(t, `.typeKey == "FeedNotReleasedException"`, create.ConflictNotCreatedBody.Inline)
	require.Nil(t, get.ConflictNotCreated, "absent stays nil, which is today's behaviour")
	require.Nil(t, get.ConflictNotCreatedBody, "absent stays nil, which is today's behaviour")
}
