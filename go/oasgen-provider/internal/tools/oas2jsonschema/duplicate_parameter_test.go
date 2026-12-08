package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sameDocSet builds ONE document in which `get` and `delete` both declare the `id` path parameter with
// the schemas the caller gives. A nil deleteSchema makes only `get` declare it.
func sameDocSet(getSchema, deleteSchema *Schema) *DocumentSet {
	deleteParams := []ParameterInfo{}
	if deleteSchema != nil {
		deleteParams = append(deleteParams, ParameterInfo{Name: "id", In: "path", Required: true, Schema: deleteSchema})
	}
	doc := &mockOASDocument{Paths: map[string]*mockPathItem{
		"/things/{id}": {Ops: map[string]Operation{
			"get":    &mockOperation{Parameters: []ParameterInfo{{Name: "id", In: "path", Required: true, Schema: getSchema}}},
			"delete": &mockOperation{Parameters: deleteParams},
		}},
	}}
	return NewDocumentSet(doc)
}

func sameDocGenerator(docs *DocumentSet) *OASSchemaGenerator {
	return &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		docs:            docs,
		resourceConfig: &ResourceConfig{Verbs: []Verb{
			{Action: "get", Method: "GET", Path: "/things/{id}"},
			{Action: "delete", Method: "DELETE", Path: "/things/{id}"},
		}},
	}
}

func duplicateParameterWarnings(warnings []error) []error {
	var out []error
	for _, w := range warnings {
		if c, ok := CodeOf(w); ok && c == string(CodeDuplicateParameter) {
			out = append(out, w)
		}
	}
	return out
}

func dupTestPropertyNames(s *Schema) []string {
	names := make([]string, 0, len(s.Properties))
	for _, p := range s.Properties {
		names = append(names, p.Name)
	}
	return names
}

func TestSameDocumentDisagreeingParameterWarns(t *testing.T) {
	g := sameDocGenerator(sameDocSet(&Schema{Type: []string{"string"}}, &Schema{Type: []string{"integer"}}))

	schema := &Schema{Type: []string{"object"}}
	_, warnings, err := g.addParametersToSpec(schema)
	require.NoError(t, err, "a same-document disagreement must never refuse generation")

	assert.Equal(t, []string{"id"}, dupTestPropertyNames(schema), "control: the fixture reached the parameter loop and the field exists")

	dups := duplicateParameterWarnings(warnings)
	require.Len(t, dups, 1)
	var gerr SchemaGenerationError
	require.ErrorAs(t, dups[0], &gerr)
	assert.Equal(t, "spec.id", gerr.Path)
	msg := dups[0].Error()
	assert.Contains(t, msg, `"id"`)
	assert.Contains(t, msg, `"get"`)
	assert.Contains(t, msg, `"delete"`)
	assert.Contains(t, msg, "disagree")
	assert.Contains(t, msg, "order of verbsDescription")
	assert.Contains(t, msg, `In effect: verb "get"'s own declaration. Ignored: verb "delete"'s own declaration.`, "first-wins: the first verb is the winner")
}

func TestSameDocumentIdenticalParameterIsSilent(t *testing.T) {
	g := sameDocGenerator(sameDocSet(&Schema{Type: []string{"string"}}, &Schema{Type: []string{"string"}}))

	schema := &Schema{Type: []string{"object"}}
	_, warnings, err := g.addParametersToSpec(schema)
	require.NoError(t, err)

	assert.Equal(t, []string{"id"}, dupTestPropertyNames(schema), "control: the parameter was merged, so the loop ran")
	assert.Empty(t, duplicateParameterWarnings(warnings), "an id repeated identically across verbs is normal")
}

func TestSingleDeclarationIsSilent(t *testing.T) {
	g := sameDocGenerator(sameDocSet(&Schema{Type: []string{"string"}}, nil))

	schema := &Schema{Type: []string{"object"}}
	_, warnings, err := g.addParametersToSpec(schema)
	require.NoError(t, err)

	assert.Equal(t, []string{"id"}, dupTestPropertyNames(schema))
	assert.Empty(t, duplicateParameterWarnings(warnings), "one declaration cannot disagree with itself")
}

// The cross-document case is unchanged: still fatal, and not additionally a DuplicateParameter.
func TestCrossDocumentConflictIsNotAlsoDuplicateParameter(t *testing.T) {
	g := conflictGenerator(conflictingSet(
		&Schema{Type: []string{"string"}},
		&Schema{Type: []string{"integer"}},
	))

	_, warnings, err := g.addParametersToSpec(&Schema{Type: []string{"object"}})
	require.Error(t, err)
	code, ok := CodeOf(err)
	require.True(t, ok)
	assert.Equal(t, string(CodeCrossDocumentParameterConflict), code)
	assert.Empty(t, duplicateParameterWarnings(warnings))
}
