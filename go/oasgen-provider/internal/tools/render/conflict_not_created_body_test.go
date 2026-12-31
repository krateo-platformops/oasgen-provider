package render

import (
	"errors"
	"testing"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func conflictBodyCR(p *definitionv1alpha1.ConflictNotCreatedProgram) *definitionv1alpha1.RestDefinition {
	return &definitionv1alpha1.RestDefinition{
		Spec: definitionv1alpha1.RestDefinitionSpec{
			Resource: definitionv1alpha1.Resource{
				VerbsDescription: []definitionv1alpha1.VerbsDescription{
					{Action: "get", Method: "GET", Path: "/things/{id}"},
					{Action: "create", Method: "POST", Path: "/things", ConflictNotCreatedBody: p},
				},
			},
		},
	}
}

// The two rules JQProgram carries as CEL, held at generation for conflictNotCreatedBody. Each refusal is
// asserted by its field AND its message, so a case refused for the other rule's reason does not pass.
func TestValidateConflictNotCreatedBody(t *testing.T) {
	t.Attr("okf-feature", "refused-create-retry")
	const ref = "configmap://ns/jq/conflict.jq"
	cases := []struct {
		name      string
		program   *definitionv1alpha1.ConflictNotCreatedProgram
		wantField string
		wantMsg   string
	}{
		{name: "absent", program: nil},
		{name: "inline", program: &definitionv1alpha1.ConflictNotCreatedProgram{Inline: ".x == 1"}},
		{name: "ref", program: &definitionv1alpha1.ConflictNotCreatedProgram{Ref: ref}},
		{name: "ref with entrypoint", program: &definitionv1alpha1.ConflictNotCreatedProgram{Ref: ref, Entrypoint: "locked"}},
		{
			name: "neither", program: &definitionv1alpha1.ConflictNotCreatedProgram{},
			wantField: "spec.resource.verbsDescription[1].conflictNotCreatedBody", wantMsg: "exactly one of inline or ref must be set",
		},
		{
			name: "both", program: &definitionv1alpha1.ConflictNotCreatedProgram{Inline: ".x", Ref: ref},
			wantField: "spec.resource.verbsDescription[1].conflictNotCreatedBody", wantMsg: "exactly one of inline or ref must be set",
		},
		{
			name: "entrypoint with inline", program: &definitionv1alpha1.ConflictNotCreatedProgram{Inline: ".x", Entrypoint: "locked"},
			wantField: "spec.resource.verbsDescription[1].conflictNotCreatedBody.entrypoint", wantMsg: "entrypoint is only valid together with ref",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConflictNotCreatedBody(conflictBodyCR(tc.program))
			if tc.wantField == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			var fe *FieldError
			require.True(t, errors.As(err, &fe), "a FieldError, so the status names the field: %v", err)
			assert.Equal(t, tc.wantField, fe.Field)
			assert.Contains(t, err.Error(), tc.wantMsg)
		})
	}
	require.NoError(t, validateConflictNotCreatedBody(nil))
}

// CRDs runs the check before anything is generated: a RestDefinition with an empty program is refused by
// the one entry point every reconcile goes through, not only by the helper called directly.
func TestCRDsRefusesAnEmptyConflictNotCreatedBody(t *testing.T) {
	_, err := CRDs(t.Context(), conflictBodyCR(&definitionv1alpha1.ConflictNotCreatedProgram{}), schema.GroupVersionKind{Group: "things.example.org", Version: "v1", Kind: "Thing"}, nil, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exactly one of inline or ref must be set")
}
