package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// issue 1146: the generator never builds a status property for a name crdgen injects itself.
func TestStatusFieldsForDropsReservedAdditionalNames(t *testing.T) {
	rc := &ResourceConfig{Identifiers: []string{"id"}, AdditionalStatusFields: []string{"html_url", "conditions", "observedGeneration"}}
	got, err := statusFieldsFor(rc)
	assert.NoError(t, err)
	assert.Equal(t, []string{"id", "html_url"}, got)
}

func TestPartitionReservedStatusFieldsIsExactCase(t *testing.T) {
	kept, dropped := PartitionReservedStatusFields([]string{"a", "conditions", "Conditions", "observedgeneration", "observedGeneration"})
	assert.Equal(t, []string{"a", "Conditions", "observedgeneration"}, kept)
	assert.Equal(t, []string{"conditions", "observedGeneration"}, dropped)
}
