package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// issue 1136: the controller's StatusFieldsResolved denominator and the generator must enumerate the same
// set. statusFieldsFor is what the generator reads; StatusFieldsOf is what the controller reads.
func TestStatusFieldsOfIsWhatTheGeneratorEnumerates(t *testing.T) {
	rc := &ResourceConfig{Identifiers: []string{"id", "name"}, AdditionalStatusFields: []string{"name", "html_url"}}
	assert.Equal(t, statusFieldsFor(rc), StatusFieldsOf(rc.Identifiers, rc.AdditionalStatusFields))
	assert.Equal(t, []string{"id", "name", "name", "html_url"}, StatusFieldsOf(rc.Identifiers, rc.AdditionalStatusFields))
	assert.Empty(t, StatusFieldsOf(nil, nil))
}
