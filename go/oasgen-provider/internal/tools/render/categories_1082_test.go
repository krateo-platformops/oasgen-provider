package render_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// renderCategories renders the github-repo example, with spec.resource.kind overridden when kind is
// non-empty, and returns the resource CRD's and the configuration CRD's categories.
func renderCategories(t *testing.T, kind string) (resource, configuration []string) {
	t.Helper()
	rdYAML, err := os.ReadFile("../../../../../examples/github-repo/restdefinition.yaml")
	require.NoError(t, err)
	oasText, err := os.ReadFile("../../../samples/usage_guide/assets/repo.yaml")
	require.NoError(t, err)
	rdJSON, err := yaml.YAMLToJSON(rdYAML)
	require.NoError(t, err)
	cr := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, json.Unmarshal(rdJSON, cr))
	if kind != "" {
		cr.Spec.Resource.Kind = kind
	}
	doc, err := oas2jsonschema.NewLibOASParser().Parse(oasText)
	require.NoError(t, err)
	res, err := render.CRDs(context.Background(), cr, render.TargetGVK(cr, doc), oas2jsonschema.NewDocumentSet(doc), render.HasSecuritySchemes(doc))
	require.NoError(t, err)
	require.NotNil(t, res.CRD)
	require.NotNil(t, res.ConfigurationCRD, "the example's document declares a bearer scheme")
	return res.CRD.Spec.Names.Categories, res.ConfigurationCRD.Spec.Names.Categories
}

// SUBJECT: the exact category sets.
func TestGeneratedCRDCategoriesAreExactlyTheFixedConstants(t *testing.T) {
	res, cfg := renderCategories(t, "")
	require.Equal(t, []string{"restresources", "rdr"}, res)
	require.Equal(t, []string{"restconfigs", "rdc"}, cfg)
}

// The negative assertion that matters (issue 1082): neither "rc" (core short name of
// replicationcontrollers) nor the lowercased kind may be a category. Kept apart from the exact match so
// that a category appended later cannot silently reintroduce either collision.
func TestGeneratedCRDCategoriesNeverContainRcOrTheKind(t *testing.T) {
	res, cfg := renderCategories(t, "")
	for name, cats := range map[string][]string{"resource": res, "configuration": cfg} {
		require.NotContains(t, cats, "rc", "%s CRD: rc shadows replicationcontrollers", name)
		require.NotContains(t, cats, "rr", "%s CRD: rr is the same shape as rc", name)
		require.NotContains(t, cats, "repo", "%s CRD: the lowercased kind shadows resources named after it", name)
	}
}

// REGRESSION (issue 1082): a RestDefinition whose kind is a core resource name made
// `kubectl get deployment` resolve to deploymentconfigurations.github.krateo.io instead of apps/v1.
func TestRegressionKindNamedDeploymentDoesNotShadowCoreDeployment(t *testing.T) {
	res, cfg := renderCategories(t, "Deployment")
	for name, cats := range map[string][]string{"resource": res, "configuration": cfg} {
		require.NotContains(t, cats, "deployment", "%s CRD: category deployment shadows apps/v1 Deployment", name)
	}
}
