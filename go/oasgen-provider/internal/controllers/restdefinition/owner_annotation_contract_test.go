package restdefinition

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

// TestEveryGeneratedCRDCarriesTheOwnerAnnotation exists because a downstream consumer (core-provider's
// composition-dynamic-controller, their issue #751) routes composition children by the PRESENCE of the
// annotation `krateo.io/owned-by-restdefinition` on a generated CRD, and pins that literal in their own
// code (`internal/` is not importable from their module). The constant's spelling is pinned separately
// (crd.TestOwnerAnnotationLiteralIsPinned); THIS test pins what actually protects them: that the
// generator really stamps it. If it stopped, or stamped only one of the two CRDs, the spelling test
// would stay green while their routing silently fell back to the group-suffix rule.
//
// It runs the controller's real Create for examples/github-repo against a fake API server and inspects
// what was WRITTEN, not a hand-built CRD. oasgen generates TWO CRDs per RestDefinition (the resource and
// its *Configuration); a regression that lost the annotation on only one is a real shape, so each is
// named in the failure.
//
// DENOMINATOR: exactly 2 CRDs must have been applied, and they must be Repo and RepoConfiguration. A
// run that applied none (or one) fails instead of passing over an empty loop.
func TestEveryGeneratedCRDCarriesTheOwnerAnnotation(t *testing.T) {
	ctx := context.Background()

	rdYAML, err := os.ReadFile("../../../../../examples/github-repo/restdefinition.yaml")
	require.NoError(t, err)
	oasText, err := os.ReadFile("../../../samples/usage_guide/assets/repo.yaml")
	require.NoError(t, err)
	rdJSON, err := yaml.YAMLToJSON(rdYAML)
	require.NoError(t, err)
	cr := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, json.Unmarshal(rdJSON, cr))

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	require.NoError(t, admissionregistrationv1.AddToScheme(scheme)) // required by the fake client; see render_parity_test.go
	require.NoError(t, definitionv1alpha1.SchemeBuilder.AddToScheme(scheme))
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "gh-system", Name: "repo"},
		Data:       map[string]string{"repo.yaml": string(oasText)},
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cm, cr.DeepCopy()).
		WithStatusSubresource(&definitionv1alpha1.RestDefinition{}).
		Build()
	live := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(cr), live))

	e := &external{kube: kube, log: logging.NewNopLogger(), rec: record.NewFakeRecorder(100), parser: oas2jsonschema.NewLibOASParser()}
	require.NoError(t, e.Create(ctx, live))

	var applied apiextensionsv1.CustomResourceDefinitionList
	require.NoError(t, kube.List(ctx, &applied))
	require.Len(t, applied.Items, 2, "denominator: one RestDefinition generates exactly two CRDs (resource + Configuration)")

	wantOwner := live.Namespace + "/" + live.Name
	kinds := map[string]bool{}
	for _, c := range applied.Items {
		kinds[c.Spec.Names.Kind] = true
		got, ok := c.Annotations["krateo.io/owned-by-restdefinition"]
		require.True(t, ok, "generated CRD %s (kind %s) lost the owner annotation; a downstream consumer routes on its presence", c.Name, c.Spec.Names.Kind)
		require.Equal(t, wantOwner, got, "generated CRD %s (kind %s)", c.Name, c.Spec.Names.Kind)
	}
	require.Equal(t, map[string]bool{"Repo": true, "RepoConfiguration": true}, kinds, "expected both the resource and the Configuration CRD")
}
