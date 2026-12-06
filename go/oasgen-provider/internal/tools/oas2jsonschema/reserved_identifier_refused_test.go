package oas2jsonschema

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// issue 1154. A reserved name in `identifiers` and the same name in `additionalStatusFields` get
// DIFFERENT treatment on purpose, and each arm below fails under the other's behaviour:
//
//	identifiers             -> REFUSE (an error, no kind generated)
//	additionalStatusFields  -> DROP   (kind generated, name absent from status; issue 1146)

func reservedIdentifierGenerator(identifiers, additional []string) *OASSchemaGenerator {
	rc := &ResourceConfig{
		Identifiers:            identifiers,
		AdditionalStatusFields: additional,
		Verbs:                  []Verb{{Action: "get", Path: "/widgets/{id}", Method: "get"}},
	}
	doc := &mockOASDocument{Paths: map[string]*mockPathItem{"/widgets/{id}": {Ops: map[string]Operation{
		"get": &mockOperation{Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
			"application/json": {Type: []string{"object"}, Properties: []Property{
				{Name: "id", Schema: &Schema{Type: []string{"string"}}},
				{Name: "size", Schema: &Schema{Type: []string{"integer"}}},
			}},
		}}}},
	}}}}
	return NewOASSchemaGenerator(doc, DefaultGeneratorConfig(), rc)
}

func TestStatusFieldsOfRefusesReservedIdentifier(t *testing.T) {
	for _, name := range ReservedStatusFieldNames {
		got, err := StatusFieldsOf([]string{"id", name}, nil)
		require.Error(t, err, "%q as an identifier must refuse, not return a field list", name)
		assert.Nil(t, got, "a refusal must not also return a usable (or empty-looking) set")

		code, ok := CodeOf(err)
		require.True(t, ok)
		assert.Equal(t, string(CodeReservedIdentifierRefused), code)
		assert.Contains(t, err.Error(), `"`+name+`"`, "the message names the identifier")
		assert.Contains(t, err.Error(), "no CRD was generated")
		assert.Contains(t, err.Error(), "Rename the identifier")
		assert.Less(t, indexOf(err.Error(), "no CRD was generated"), indexOf(err.Error(), "Rename the identifier"),
			"the fact comes before the remedy")
		p, _ := PathOf(err)
		assert.Equal(t, "identifiers."+name, p)
	}
}

// The additionalStatusFields arm: the SAME name is not refused. StatusFieldsOf concatenates what it is
// given (the generator passes the kept set, the controller the declared one) and the partition drops it.
func TestStatusFieldsOfDoesNotRefuseReservedAdditionalField(t *testing.T) {
	got, err := StatusFieldsOf([]string{"id"}, []string{"conditions"})
	require.NoError(t, err)
	assert.Equal(t, []string{"id", "conditions"}, got, "the controller's denominator still counts the declared entry")

	kept, dropped := PartitionReservedStatusFields([]string{"conditions", "size"})
	assert.Equal(t, []string{"size"}, kept)
	assert.Equal(t, []string{"conditions"}, dropped)
}

// Negative control: matching is exact-case, consistent with issue 1146. `Conditions` and
// `observedgeneration` are legal user fields, so refusing them would be a regression.
func TestStatusFieldsOfKeepsDifferentlyCasedIdentifier(t *testing.T) {
	got, err := StatusFieldsOf([]string{"Conditions", "observedgeneration", "OBSERVEDGENERATION"}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"Conditions", "observedgeneration", "OBSERVEDGENERATION"}, got)
}

func TestGenerateRefusesReservedIdentifier(t *testing.T) {
	for _, name := range ReservedStatusFieldNames {
		res, err := reservedIdentifierGenerator([]string{name}, nil).Generate()
		require.Error(t, err, "%q as an identifier must stop generation", name)
		assert.Nil(t, res, "no result may accompany a refusal")
		code, ok := CodeOf(err)
		require.True(t, ok, "the refusal must carry its code through Generate: %v", err)
		assert.Equal(t, string(CodeReservedIdentifierRefused), code)
		var sge SchemaGenerationError
		assert.True(t, errors.As(err, &sge))
	}
}

func TestGenerateDropsReservedAdditionalFieldAndStillGenerates(t *testing.T) {
	res, err := reservedIdentifierGenerator([]string{"id"}, []string{"conditions", "size"}).Generate()
	require.NoError(t, err, "a reserved additionalStatusFields entry is dropped, never refused")
	require.NotNil(t, res)
	require.NotEmpty(t, res.StatusSchema, "the kind is still generated")
	assert.Contains(t, string(res.StatusSchema), `"size"`)
	assert.NotContains(t, string(res.StatusSchema), `"conditions"`, "the reserved entry is dropped")
}

func TestGenerateKeepsDifferentlyCasedIdentifier(t *testing.T) {
	res, err := reservedIdentifierGenerator([]string{"Conditions"}, nil).Generate()
	require.NoError(t, err, "Conditions is a legal user field")
	require.NotNil(t, res)
	assert.Contains(t, string(res.StatusSchema), `"Conditions"`)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
