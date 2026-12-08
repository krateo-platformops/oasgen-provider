package oas2jsonschema

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1223: an object with exactly ONE array property used to be unwrapped to that array's items whatever
// they were, so {name, full_name, topics: [string]} became {type: string} and no identifier could be found.
// The rule is now decided on the items' type: scalar -> the array is a field and the object is the item;
// object -> not decidable from the document, refused with the itemsPath remedy.

func topicsRepo() *Schema {
	return obj(
		prop("name", scalar("string")),
		prop("full_name", scalar("string")),
		prop("topics", arr(scalar("string"))),
	)
}

// SCALAR ARM. `full_name` is a field the envelope has and the array does not, so a wrongly unwrapped
// schema (the items, {type: string}) cannot satisfy this.
func TestUnwrapFindByItems_OneScalarArrayIsAFieldOfTheItem(t *testing.T) {
	got, err := unwrapFindByItems(topicsRepo(), "")
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "full_name"), "the object must stay the item")
	require.NotNil(t, findProp(got, "topics"), "and keep its array field")

	// Other scalar kinds count too.
	for _, ty := range []string{"integer", "number", "boolean"} {
		got, err := unwrapFindByItems(obj(prop("id", scalar("string")), prop("xs", arr(scalar(ty)))), "")
		require.NoError(t, err, ty)
		require.NotNil(t, findProp(got, "id"), ty)
	}
}

// OBJECT ARM. Refused, with the existing error type, and the message names the remedy.
func TestUnwrapFindByItems_OneObjectArrayIsRefusedNamingItemsPath(t *testing.T) {
	_, err := unwrapFindByItems(obj(prop("total", scalar("integer")), prop("values", arr(item()))), "")
	require.Error(t, err)
	var amb *ErrAmbiguousCollection
	require.True(t, errors.As(err, &amb), "must reuse the existing refusal, got %T", err)
	assert.Equal(t, []string{"values"}, amb.Candidates)
	assert.Contains(t, err.Error(), "itemsPath")

	// Untyped items cannot be proven scalar, so they take the refusing side.
	_, err = unwrapFindByItems(obj(prop("xs", arr(&Schema{}))), "")
	require.Error(t, err)

	// The declared remedy works.
	got, err := unwrapFindByItems(obj(prop("total", scalar("integer")), prop("values", arr(item()))), "values")
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "metadata"))
}

// POSITIVE CONTROL: the two-or-more-arrays refusal is still reachable the old way, with the same type.
func TestUnwrapFindByItems_TwoArraysStillRefuseWithTheSameType(t *testing.T) {
	_, err := unwrapFindByItems(obj(prop("data", arr(item())), prop("included", arr(item()))), "")
	var amb *ErrAmbiguousCollection
	require.True(t, errors.As(err, &amb))
	assert.Equal(t, []string{"data", "included"}, amb.Candidates)
	assert.Contains(t, err.Error(), "itemsPath")
}

// RENDER: through the real generator entry, the scalar-array kind is matchable on an identifier the object
// carries, and the object-array kind surfaces the refusal rather than a silent verdict.
func TestOneArrayEnvelopeRendersMatchabilityPerBranch(t *testing.T) {
	docWith := func(resp *Schema) *mockOASDocument {
		return &mockOASDocument{Paths: map[string]*mockPathItem{
			"/v1/things": {Ops: map[string]Operation{"get": &mockOperation{
				Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{"application/json": resp}}},
			}}},
		}}
	}
	verbs := []Verb{findByVerb("/v1/things", "", "")}

	g := matchGen([]string{"full_name"}, verbs, docWith(topicsRepo()))
	mr := g.matchability()
	assert.Equal(t, MatchabilityCanMatch, mr.Verdict, "scalar arm: the object is the item and carries full_name")
	assert.Empty(t, mr.Missing)

	g = matchGen([]string{"full_name"}, verbs, docWith(obj(prop("values", arr(obj(prop("full_name", scalar("string"))))))))
	assert.Equal(t, MatchabilityIndeterminate, g.matchability().Verdict,
		"object arm: undecidable without itemsPath, reported as the ambiguous envelope")
}
