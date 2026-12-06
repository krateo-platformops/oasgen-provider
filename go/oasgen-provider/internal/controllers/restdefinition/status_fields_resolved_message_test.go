package restdefinition

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// issue 1136: the True condition must state a denominator, and "nothing declared" must not read as
// "everything checked out".

func assertIdentity(t *testing.T, c rtv1.Condition, status metav1.ConditionStatus, reason rtv1.ConditionReason) {
	t.Helper()
	assert.Equal(t, TypeStatusFieldsResolved, c.Type)
	assert.Equal(t, status, c.Status)
	assert.Equal(t, reason, c.Reason)
}

// mustDeclaredStatusFields adapts declaredStatusFields' (set, error) return for callers whose inputs
// are known not to name a reserved identifier (issue 1154).
func mustDeclaredStatusFields(t *testing.T, identifiers, additional []string) []string {
	t.Helper()
	out, err := declaredStatusFields(identifiers, additional)
	require.NoError(t, err)
	return out
}

func TestResolvedMessageNamesNOfNMatchingTheDeclaredCount(t *testing.T) {
	declared := mustDeclaredStatusFields(t, []string{"id", "name"}, []string{"html_url", "owner.login"})
	require.Len(t, declared, 4)

	c := statusFieldsConditionFor("Repo", declared, nil, nil)

	assertIdentity(t, c, metav1.ConditionTrue, "StatusFieldsResolved")
	assert.Contains(t, c.Message, "all 4 of 4 declared status field(s) resolved")
	assert.Contains(t, c.Message, "Repo")
}

func TestZeroDeclaredMessageDiffersFromNOfNAndIsNotZeroOfZero(t *testing.T) {
	zero := statusFieldsConditionFor("Repo", mustDeclaredStatusFields(t, nil, nil), nil, nil)
	some := statusFieldsConditionFor("Repo", mustDeclaredStatusFields(t, []string{"id"}, nil), nil, nil)

	assertIdentity(t, zero, metav1.ConditionTrue, "StatusFieldsResolved")
	assert.NotEmpty(t, zero.Message)
	assert.NotEqual(t, some.Message, zero.Message, "the vacuous True must not read as the checked True")
	assert.Contains(t, zero.Message, "declares no status fields")
	assert.NotContains(t, zero.Message, "0 of 0")
	assert.NotContains(t, zero.Message, " of ")
}

func TestDeclaredStatusFieldsDedupes(t *testing.T) {
	// A name in both stanzas is one property and one warning; it must be one in the denominator.
	assert.Equal(t, []string{"id", "name"}, mustDeclaredStatusFields(t, []string{"id"}, []string{"id", "name"}))
	c := statusFieldsConditionFor("Repo", mustDeclaredStatusFields(t, []string{"id"}, []string{"id", "name"}), nil, nil)
	assert.Contains(t, c.Message, "all 2 of 2")
}

func TestResolvedMessageDoesNotClaimWhatWasNotChecked(t *testing.T) {
	// An unparseable path is skipped by the generator without a StatusFieldNotFound, so declared minus
	// defaulted would count it as resolved.
	c := statusFieldsConditionFor("Repo", []string{"id", "a[0].b"}, nil, nil)
	assertIdentity(t, c, metav1.ConditionTrue, "StatusFieldsResolved")
	assert.Contains(t, c.Message, "1 of 2 declared status field(s) resolved")
	assert.Contains(t, c.Message, "1 with an invalid path")
	assert.NotContains(t, c.Message, "all ")

	// A failed status-schema build examines no field at all.
	failed := oas2jsonschema.WithCode(oas2jsonschema.CodeStatusSchemaGenerationFailed, errors.New("boom"))
	c = statusFieldsConditionFor("Repo", []string{"id", "name"}, nil, []error{failed})
	assertIdentity(t, c, metav1.ConditionTrue, "StatusFieldsResolved")
	assert.Contains(t, c.Message, "none of its 2 declared status field(s) were checked")
	assert.NotContains(t, c.Message, "all ")
}

func TestDefaultedPathIsUnchanged(t *testing.T) {
	w := oas2jsonschema.SchemaGenerationError{Path: "additionalStatusFields.nope", Code: oas2jsonschema.CodeStatusFieldNotFound, Message: "m"}
	c := statusFieldsConditionFor("Repo", []string{"id", "nope"}, nil, []error{w})

	assertIdentity(t, c, metav1.ConditionFalse, "StatusFieldsDefaultedToString")
	assert.Equal(t,
		"Repo is generated, but 1 declared status field(s) did not resolve against the response schema and "+
			"were defaulted to type string, so the CRD carries the name with an invented type: "+
			"additionalStatusFields.nope. Check the field names (a typo looks identical to a real field in "+
			"the CRD) or the OAS response schema", c.Message)
}
