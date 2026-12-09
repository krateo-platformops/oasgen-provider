//go:build unit || integration

package oas2jsonschema

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/krateo-platformops/plumbing/crdgen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAReservedStatusSchemaEntryIsDropped: observeApiRef.statusSchema was the third channel by which an
// author can name a status property the CRD generator owns, and the only one that neither dropped it
// (additionalStatusFields) nor refused generation (an identifier). It is now dropped.
func TestAReservedStatusSchemaEntryIsDropped(t *testing.T) {
	g := &OASSchemaGenerator{resourceConfig: &ResourceConfig{
		ObserveDelegated: true,
		ObserveStatusSchema: map[string]string{
			"found":              "boolean",
			"observedGeneration": "string",
			"conditions":         "string",
		},
	}}

	schema := g.declaredObserveStatusSchema()
	require.NotNil(t, schema, "the declared schema must survive: only the reserved entries go")

	// The control. "found" is declared the same way through the same map, so if it were missing too the
	// filter would be eating everything and the two assertions below would pass for the wrong reason.
	assert.Equal(t, "boolean", typeOf(t, schema, "found"),
		"a non-reserved entry must be untouched; without this the test cannot tell a filter from a wipe")

	assert.Equal(t, "", typeOf(t, schema, "observedGeneration"),
		"observedGeneration is injected by crdgen as {type: integer, format: int64}; an author's string "+
			"declaration must not reach it")
	assert.Equal(t, "", typeOf(t, schema, "conditions"),
		"conditions is overwritten by crdgen unconditionally")
}

// TestAStatusSchemaOfOnlyReservedNamesReturnsNil pins the empty case, which is the one that would be
// silently wrong: an empty object schema would type status as an object with NO properties and discard
// whatever the get/findby sources would have supplied. nil is the fall-through, which is the behaviour
// before observeApiRef.statusSchema existed.
func TestAStatusSchemaOfOnlyReservedNamesReturnsNil(t *testing.T) {
	g := &OASSchemaGenerator{resourceConfig: &ResourceConfig{
		ObserveDelegated:    true,
		ObserveStatusSchema: map[string]string{"observedGeneration": "string"},
	}}

	schema := g.declaredObserveStatusSchema()
	assert.Nil(t, schema,
		"every declared name was reserved, so there is nothing to type: returning an empty object schema "+
			"would discard the get/findby fields instead of falling through to them")
}

// TestTheDropIsReported: a drop nobody is told about is the silent-zero-value shape. The report reads
// the same map the drop reads, so the schema and the warning cannot disagree about what went.
func TestTheDropIsReported(t *testing.T) {
	g := &OASSchemaGenerator{resourceConfig: &ResourceConfig{
		ObserveDelegated: true,
		ObserveStatusSchema: map[string]string{
			"found":              "boolean",
			"observedGeneration": "string",
		},
	}}

	warnings := g.warnReservedStatusSchemaFieldDropped()
	require.Len(t, warnings, 1, "one reserved entry was declared, so one warning")

	var sge SchemaGenerationError
	require.ErrorAs(t, warnings[0], &sge, "the warning must be coded, not a bare fmt.Errorf")
	assert.Equal(t, CodeReservedStatusSchemaFieldDropped, sge.Code)
	assert.Equal(t, "observeApiRef.statusSchema.observedGeneration", sge.Path,
		"the path must name the stanza the author edits; crdgen's own refusal says only \"the input schema\"")

	// The negative control: a statusSchema with nothing reserved must produce NO warning, or the
	// assertion above is satisfied by a warning that fires for every kind.
	clean := &OASSchemaGenerator{resourceConfig: &ResourceConfig{
		ObserveDelegated:    true,
		ObserveStatusSchema: map[string]string{"found": "boolean"},
	}}
	assert.Empty(t, clean.warnReservedStatusSchemaFieldDropped(),
		"no reserved entry was declared, so there is nothing to report")
}

// TestCrdgenRefusesANonIntegerObservedGeneration pins the DEPENDENCY behaviour the drop exists for.
//
// Without this, the justification for the drop is a reading of plumbing's source, and a later bump that
// relaxed the refusal would leave a comment claiming a danger that no longer exists. With it, such a
// bump fails here and the reason gets re-read.
//
// plumbing v1.135.0 KEPT a non-integer status.observedGeneration and emitted KindConventionConflict
// (plumbing#82). v1.138.0 REFUSES it (*ConventionConflictError, plumbing#298), which is what would turn
// a RestDefinition that generated yesterday into one that generates nothing.
func TestCrdgenRefusesANonIntegerObservedGeneration(t *testing.T) {
	statusWith := func(t *testing.T, props map[string]any) []byte {
		t.Helper()
		b, err := json.Marshal(map[string]any{"type": "object", "properties": props})
		require.NoError(t, err)
		return b
	}
	spec := statusWith(t, map[string]any{"name": map[string]any{"type": "string"}})

	opts := func(status []byte) crdgen.Options {
		return crdgen.Options{
			Group: "test.krateo.io", Version: "v1alpha1", Kind: "Probe",
			SpecSchema: spec, StatusSchema: status, Managed: true,
		}
	}

	// The negative control: the same call with NOTHING reserved must succeed, or the failure below
	// would be telling us something about the fixture rather than about observedGeneration.
	_, err := crdgen.Generate(opts(statusWith(t, map[string]any{"found": map[string]any{"type": "boolean"}})))
	require.NoError(t, err, "a status schema with no reserved property must generate; if this fails the "+
		"fixture is wrong and the assertion below proves nothing")

	_, err = crdgen.Generate(opts(statusWith(t, map[string]any{
		"observedGeneration": map[string]any{"type": "string"},
	})))
	require.Error(t, err, "plumbing v1.138.0 must refuse a non-integer status.observedGeneration; if this "+
		"passes, the bump relaxed the refusal and the drop's justification needs re-reading")

	var cce *crdgen.ConventionConflictError
	assert.True(t, errors.As(err, &cce),
		"the refusal must be the typed one, so a caller can tell it from an unrelated generation failure")
	if cce != nil {
		assert.Equal(t, "status.observedGeneration", cce.Path)
	}
}
