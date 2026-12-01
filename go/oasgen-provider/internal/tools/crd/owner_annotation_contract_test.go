//go:build unit

package crd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestOwnerAnnotationLiteralIsPinned exists because a downstream consumer (core-provider's
// composition-dynamic-controller, their issue #751) routes composition children by the PRESENCE of this
// annotation on a generated CRD, and pins this exact literal in their own code. `internal/` is not
// importable from their module, so they cannot reference the constant; they can only copy the string.
// Renaming it here must break THIS build, not their routing.
//
// It looks tautological. It is not: the constant and this literal live in different files, and the
// point is that changing one without the other fails. Do not delete it as redundant. Its companion,
// TestEveryGeneratedCRDCarriesTheOwnerAnnotation (controllers/restdefinition), covers the other half:
// that generated output actually carries the annotation.
func TestOwnerAnnotationLiteralIsPinned(t *testing.T) {
	assert.Equal(t, "krateo.io/owned-by-restdefinition", OwnerAnnotation)
}
