package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func modelledObject() *Schema {
	return &Schema{
		Type:       []string{"object"},
		Properties: []Property{{Name: "name", Schema: &Schema{Type: []string{"string"}}}},
	}
}

func propertylessObject() *Schema {
	return &Schema{Type: []string{"object"}}
}

func codesOf(t *testing.T, errs []error) []ValidationCode {
	t.Helper()
	var codes []ValidationCode
	for _, e := range errs {
		sve, ok := e.(SchemaValidationError)
		require.True(t, ok, "unexpected error type %T", e)
		codes = append(codes, sve.Code)
	}
	return codes
}

// TestCompareSchemas_ResponseHasNoProperties pins the root/nested split in both directions: the root
// occurrence of "one side has no properties" carries CodeResponseHasNoProperties, a nested one keeps
// CodePropertyMismatch. Asserting only the first arm would pass if every path took the new code.
func TestCompareSchemas_ResponseHasNoProperties(t *testing.T) {
	cfg := DefaultGeneratorConfig()

	t.Run("root: property-less create vs modelled get gets the new code", func(t *testing.T) {
		errs := compareSchemas(rootPath, propertylessObject(), modelledObject(), "create", "get", cfg)
		assert.Equal(t, []ValidationCode{CodeResponseHasNoProperties}, codesOf(t, errs))
		assert.Contains(t, errs[0].Error(), "response for action 'create' does not have properties but response for action 'get' does")
	})

	t.Run("root: the reverse direction gets the new code too", func(t *testing.T) {
		errs := compareSchemas(rootPath, modelledObject(), propertylessObject(), "create", "get", cfg)
		assert.Equal(t, []ValidationCode{CodeResponseHasNoProperties}, codesOf(t, errs))
	})

	t.Run("nested property: free-form object vs modelled object keeps PropertyMismatch", func(t *testing.T) {
		s1 := &Schema{Properties: []Property{{Name: "labels", Schema: propertylessObject()}}}
		s2 := &Schema{Properties: []Property{{Name: "labels", Schema: modelledObject()}}}
		errs := compareSchemas(rootPath, s1, s2, "create", "get", cfg)
		assert.Equal(t, []ValidationCode{CodePropertyMismatch}, codesOf(t, errs))
		assert.Equal(t, "labels", errs[0].(SchemaValidationError).Path)
	})

	t.Run("nested two levels deep keeps PropertyMismatch", func(t *testing.T) {
		wrap := func(inner *Schema) *Schema {
			return &Schema{Properties: []Property{{Name: "a", Schema: &Schema{Type: []string{"object"},
				Properties: []Property{{Name: "b", Schema: inner}}}}}}
		}
		errs := compareSchemas(rootPath, wrap(propertylessObject()), wrap(modelledObject()), "create", "get", cfg)
		assert.Equal(t, []ValidationCode{CodePropertyMismatch}, codesOf(t, errs))
	})

	t.Run("nested array items keep PropertyMismatch", func(t *testing.T) {
		arr := func(items *Schema) *Schema {
			return &Schema{Properties: []Property{{Name: "list", Schema: &Schema{Type: []string{"array"}, Items: items}}}}
		}
		errs := compareSchemas(rootPath, arr(propertylessObject()), arr(modelledObject()), "create", "get", cfg)
		assert.Equal(t, []ValidationCode{CodePropertyMismatch}, codesOf(t, errs))
	})

	t.Run("a property named like the root path is still nested", func(t *testing.T) {
		s1 := &Schema{Properties: []Property{{Name: ".", Schema: propertylessObject()}}}
		s2 := &Schema{Properties: []Property{{Name: ".", Schema: modelledObject()}}}
		errs := compareSchemas(rootPath, s1, s2, "create", "get", cfg)
		assert.Equal(t, []ValidationCode{CodePropertyMismatch}, codesOf(t, errs))
	})
}
