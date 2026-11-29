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

// absenceRender renders the github-repo example after applying mutate to it, so the refusal is
// exercised through render.CRDs -- the call the controller makes -- and not only through the validator.
// A validator nothing calls passes its own unit test (the "dead code is invisible" failure).
func absenceRender(t *testing.T, mutate func(cr *definitionv1alpha1.RestDefinition)) error {
	t.Helper()
	rdYAML, err := os.ReadFile("../../../../../examples/github-repo/restdefinition.yaml")
	require.NoError(t, err)
	oasText, err := os.ReadFile("../../../samples/usage_guide/assets/repo.yaml")
	require.NoError(t, err)
	rdJSON, err := yaml.YAMLToJSON(rdYAML)
	require.NoError(t, err)
	cr := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, json.Unmarshal(rdJSON, cr))
	mutate(cr)

	doc, err := oas2jsonschema.NewLibOASParser().Parse(oasText)
	require.NoError(t, err)
	_, err = render.CRDs(context.Background(), cr, render.TargetGVK(cr, doc), oas2jsonschema.NewDocumentSet(doc), render.HasSecuritySchemes(doc))
	return err
}

func withFindBy(policy string, paginated bool) func(cr *definitionv1alpha1.RestDefinition) {
	return func(cr *definitionv1alpha1.RestDefinition) {
		v := definitionv1alpha1.VerbsDescription{
			Action: "findby", Method: "GET", Path: "/repos/{org}/{name}",
			IdentifiersMatchPolicy: policy,
		}
		if paginated {
			v.Pagination = &definitionv1alpha1.Pagination{Type: "pageNumber"}
		}
		cr.Spec.Resource.VerbsDescription = append(cr.Spec.Resource.VerbsDescription, v)
		cr.Spec.Resource.Identifiers = []string{"name"}
	}
}

func optIn(cr *definitionv1alpha1.RestDefinition) {
	cr.Spec.Resource.AbsenceIsAuthoritative = &definitionv1alpha1.AbsenceIsAuthoritative{MatchFieldsAreImmutable: true}
}

func TestCRDsRefuseAbsenceIsAuthoritativeThroughTheControllerPath(t *testing.T) {
	t.Run("no block with a single-page OR findby renders: compatibility", func(t *testing.T) {
		require.NoError(t, absenceRender(t, withFindBy("OR", false)))
	})
	t.Run("no block, no findby renders: compatibility", func(t *testing.T) {
		require.NoError(t, absenceRender(t, func(*definitionv1alpha1.RestDefinition) {}))
	})
	t.Run("block with paginated AND findby renders", func(t *testing.T) {
		require.NoError(t, absenceRender(t, func(cr *definitionv1alpha1.RestDefinition) {
			withFindBy("AND", true)(cr)
			optIn(cr)
		}))
	})
	t.Run("block without pagination is refused, naming pagination", func(t *testing.T) {
		err := absenceRender(t, func(cr *definitionv1alpha1.RestDefinition) {
			withFindBy("AND", false)(cr)
			optIn(cr)
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "declares no pagination")
		var fe *render.FieldError
		require.ErrorAs(t, err, &fe)
		require.Equal(t, "spec.resource.absenceIsAuthoritative", fe.Field)
	})
	t.Run("block with no pagination but lookupIsComplete renders", func(t *testing.T) {
		require.NoError(t, absenceRender(t, func(cr *definitionv1alpha1.RestDefinition) {
			withFindBy("AND", false)(cr)
			optIn(cr)
			cr.Spec.Resource.AbsenceIsAuthoritative.LookupIsComplete = true
		}))
	})
	t.Run("block with policy OR and lookupIsComplete is still refused", func(t *testing.T) {
		err := absenceRender(t, func(cr *definitionv1alpha1.RestDefinition) {
			withFindBy("OR", false)(cr)
			optIn(cr)
			cr.Spec.Resource.AbsenceIsAuthoritative.LookupIsComplete = true
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "identifiersMatchPolicy is OR")
	})
	t.Run("block with policy OR is refused, naming the policy", func(t *testing.T) {
		err := absenceRender(t, func(cr *definitionv1alpha1.RestDefinition) {
			withFindBy("OR", true)(cr)
			optIn(cr)
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "identifiersMatchPolicy is OR")
	})
	observeRef := func(cr *definitionv1alpha1.RestDefinition) {
		cr.Spec.Resource.ObserveApiRef = &definitionv1alpha1.ApiRef{Name: "observe", Namespace: "krateo-system"}
	}
	t.Run("observeApiRef without the block still renders: compatibility", func(t *testing.T) {
		require.NoError(t, absenceRender(t, func(cr *definitionv1alpha1.RestDefinition) {
			withFindBy("OR", false)(cr)
			observeRef(cr)
		}))
	})
	t.Run("block on an observeApiRef kind is refused, naming observeApiRef", func(t *testing.T) {
		err := absenceRender(t, func(cr *definitionv1alpha1.RestDefinition) {
			withFindBy("AND", true)(cr)
			observeRef(cr)
			optIn(cr)
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "observeApiRef is set")
		require.NotContains(t, err.Error(), "no pagination")
	})
	t.Run("block with no findby verb is refused", func(t *testing.T) {
		err := absenceRender(t, optIn)
		require.Error(t, err)
		require.Contains(t, err.Error(), "declares no findby verb")
	})
}

// TestAbsenceIsAuthoritativeRoundTrips: the field survives JSON in both directions, with after as a
// duration string, and an absent block stays absent (nil, not an empty struct).
func TestAbsenceIsAuthoritativeRoundTrips(t *testing.T) {
	in := `{"absenceIsAuthoritative":{"after":"30m","matchFieldsAreImmutable":true}}`
	var res definitionv1alpha1.Resource
	require.NoError(t, json.Unmarshal([]byte(in), &res))
	require.NotNil(t, res.AbsenceIsAuthoritative)
	require.NotNil(t, res.AbsenceIsAuthoritative.After)
	require.Equal(t, "30m0s", res.AbsenceIsAuthoritative.After.Duration.String())
	require.True(t, res.AbsenceIsAuthoritative.MatchFieldsAreImmutable)

	out, err := json.Marshal(res)
	require.NoError(t, err)
	var back definitionv1alpha1.Resource
	require.NoError(t, json.Unmarshal(out, &back))
	require.Equal(t, res.AbsenceIsAuthoritative, back.AbsenceIsAuthoritative)
	require.Contains(t, string(out), `"after":"30m0s"`)

	var none definitionv1alpha1.Resource
	require.NoError(t, json.Unmarshal([]byte(`{"kind":"X"}`), &none))
	require.Nil(t, none.AbsenceIsAuthoritative)
	b, err := json.Marshal(none)
	require.NoError(t, err)
	require.NotContains(t, string(b), "absenceIsAuthoritative")
}
