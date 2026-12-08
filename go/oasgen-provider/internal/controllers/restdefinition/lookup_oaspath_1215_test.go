package restdefinition

import (
	"testing"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/stretchr/testify/assert"
)

// A dependentLookup's oasPath override is fetched like a verb's, so the document reaches the generator.
func TestOASPathsForIncludesDependentLookupOverrides(t *testing.T) {
	cr := crWithVerbDocs("default.yaml", nil)
	cr.Spec.Resource.DependentLookups = []definitionv1alpha1.DependentLookup{
		{Name: "branch", Method: "GET", Path: "/branches", OASPath: "branches.yaml"},
		{Name: "plain", Method: "GET", Path: "/x"},
	}
	assert.Equal(t, []string{"branches.yaml", "default.yaml"}, oasPathsFor(cr))
}
