package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAllOfNullableWrapperKeepsNestedProperties measures the interaction that issue 1104 found
// untested: a nested object declared as `{"allOf": [...], "nullable": true}` with NO `type` of its
// own. A consumer reports that shape 485 times across two of their thirteen documents, and their own
// resolver silently returned 3 envelope names instead of 50 on it.
//
// THE ASSERTION IS A NESTED NAME, NOT NON-EMPTINESS, and that is the whole point. Their control
// asserted the result was non-empty; an envelope-only merge is non-empty and wrong, so it passed for
// the entire duration of their bug.
//
// `prepareSchemaForCRD`'s doc comment says it merges allOf "for object types". The code is not gated
// on type at all (helpers.go), so a reader checking this shape would conclude it is excluded. This
// test pins the behaviour so the comment can be corrected to match rather than the reverse.
func TestAllOfNullableWrapperKeepsNestedProperties(t *testing.T) {
	// The consumer's shape: no `type`, one allOf member carrying the real properties, nullable true.
	nested := &Schema{
		Nullable: true,
		AllOf: []*Schema{
			{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "subnetType", Schema: &Schema{Type: []string{"string"}}},
					{Name: "cidr", Schema: &Schema{Type: []string{"string"}}},
				},
				Required: []string{"cidr"},
			},
		},
	}
	root := &Schema{
		Type:       []string{"object"},
		Properties: []Property{{Name: "network", Schema: nested}},
	}

	require.NoError(t, prepareSchemaForCRD(root, DefaultGeneratorConfig()))

	// POSITIVE CONTROL: the envelope itself must still be there. If this fails the fixture is broken,
	// not the subject -- and the two must fail differently or the result is unreadable.
	require.Len(t, root.Properties, 1, "the fixture's own top-level property must survive")
	assert.Equal(t, "network", root.Properties[0].Name)

	got := root.Properties[0].Schema
	require.NotNil(t, got)

	// THE SUBJECT: nested names lifted out of the allOf member.
	names := make([]string, 0, len(got.Properties))
	for _, p := range got.Properties {
		names = append(names, p.Name)
	}
	assert.Contains(t, names, "subnetType",
		"a NESTED property inside an allOf+nullable wrapper must reach the prepared schema; "+
			"an envelope-only result is non-empty and wrong (issue 1104)")
	assert.Contains(t, names, "cidr")

	// The type must be inherited from the allOf member, since the wrapper declares none.
	assert.Contains(t, got.Type, "object", "the wrapper has no type of its own; it must inherit")

	// And nullable must survive the merge rather than being dropped by it.
	assert.True(t, got.Nullable, "nullable must not be lost when allOf is merged")
}
