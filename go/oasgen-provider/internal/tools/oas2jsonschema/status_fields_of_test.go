package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// issue 1136: the controller's StatusFieldsResolved denominator and the generator must enumerate the same
// set. statusFieldsFor is what the generator reads; StatusFieldsOf is what the controller reads.
func TestStatusFieldsOfIsWhatTheGeneratorEnumerates(t *testing.T) {
	rc := &ResourceConfig{Identifiers: []string{"id", "name"}, AdditionalStatusFields: []string{"name", "html_url"}}
	fromGenerator, err := statusFieldsFor(rc)
	assert.NoError(t, err)
	fromController, err := StatusFieldsOf(rc.Identifiers, rc.AdditionalStatusFields)
	assert.NoError(t, err)
	assert.Equal(t, fromGenerator, fromController)
	assert.Equal(t, []string{"id", "name", "name", "html_url"}, fromController)
	empty, err := StatusFieldsOf(nil, nil)
	assert.NoError(t, err)
	assert.Empty(t, empty)
}
