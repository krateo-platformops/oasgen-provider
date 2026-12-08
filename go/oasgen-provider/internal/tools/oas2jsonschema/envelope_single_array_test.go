package oas2jsonschema

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1223: an object with exactly ONE array property used to be unwrapped to that array's items whatever
// they were, so {name, full_name, topics: [string]} became {type: string} and no identifier could be found,
// and a resource carrying a child collection ({id, name, subnets:[...]}) was read as its first child.
//
// The rule: scalar items -> the object is the item; object items -> the object is the item only when it
// declares EVERY declared identifier (and there is at least one), else the array is unwrapped as before.

func topicsRepo() *Schema {
	return obj(
		prop("name", scalar("string")),
		prop("full_name", scalar("string")),
		prop("topics", arr(scalar("string"))),
	)
}

func vpcWithSubnets() *Schema {
	return obj(
		prop("id", scalar("string")),
		prop("name", scalar("string")),
		prop("subnets", arr(obj(prop("id", scalar("string")), prop("cidr", scalar("string"))))),
	)
}

func wrapperOfItems() *Schema {
	return obj(prop("total", scalar("integer")), prop("values", arr(obj(prop("id", scalar("string")), prop("name", scalar("string"))))))
}

// SCALAR ARM. `full_name` is a field the envelope has and the array does not.
func TestUnwrapFindByItems_OneScalarArrayIsAFieldOfTheItem(t *testing.T) {
	got, err := unwrapFindByItemsFor(topicsRepo(), "", []string{"full_name"})
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "full_name"), "the object must stay the item")
	require.NotNil(t, findProp(got, "topics"))

	// Whatever the identifiers say, including none and ones the envelope lacks.
	for _, ids := range [][]string{nil, {"nope"}} {
		got, err := unwrapFindByItemsFor(topicsRepo(), "", ids)
		require.NoError(t, err)
		require.NotNil(t, findProp(got, "full_name"))
	}
	for _, ty := range []string{"integer", "number", "boolean"} {
		got, err := unwrapFindByItemsFor(obj(prop("id", scalar("string")), prop("xs", arr(scalar(ty)))), "", nil)
		require.NoError(t, err, ty)
		require.NotNil(t, findProp(got, "id"), ty)
	}
}

// ENVELOPE-IS-THE-ITEM ARM: the object declares the identifier itself, so its array is a child collection.
// Before the fix this yielded the subnet schema, which has no `name`.
func TestUnwrapFindByItems_EnvelopeThatDeclaresTheIdentifiersIsTheItem(t *testing.T) {
	got, err := unwrapFindByItemsFor(vpcWithSubnets(), "", []string{"name"})
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "name"), "the VPC is the item")
	require.NotNil(t, findProp(got, "subnets"))
	assert.Nil(t, findProp(got, "cidr"))

	// Partial overlap is not evidence of identity: unwrapped.
	got, err = unwrapFindByItemsFor(vpcWithSubnets(), "", []string{"name", "arn"})
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "cidr"))
	assert.Nil(t, findProp(got, "name"))

	// A dotted identifier resolves through nested properties.
	nested := obj(prop("metadata", obj(prop("name", scalar("string")))), prop("xs", arr(obj(prop("a", scalar("string"))))))
	got, err = unwrapFindByItemsFor(nested, "", []string{"metadata.name"})
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "metadata"))
}

// WRAPPER ARM: the envelope does not carry the identifier, so the array is the collection (as before).
func TestUnwrapFindByItems_WrapperIsUnwrapped(t *testing.T) {
	got, err := unwrapFindByItemsFor(wrapperOfItems(), "", []string{"name"})
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "name"))
	assert.Nil(t, findProp(got, "total"))
}

// NO-IDENTIFIERS ARM: "every identifier present" is vacuously true over an empty list, which must NOT claim
// the envelope.
func TestUnwrapFindByItems_NoIdentifiersNeverClaimsTheEnvelope(t *testing.T) {
	for _, ids := range [][]string{nil, {}} {
		got, err := unwrapFindByItemsFor(wrapperOfItems(), "", ids)
		require.NoError(t, err)
		require.NotNil(t, findProp(got, "name"))
		assert.Nil(t, findProp(got, "total"), "ids=%v", ids)
	}
	// Same for a resource-shaped envelope: with no identity evidence it is unwrapped, as before.
	got, err := unwrapFindByItemsFor(vpcWithSubnets(), "", nil)
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "cidr"))
}

// POSITIVE CONTROL: two or more arrays still refuse, with the same type, whatever the identifiers.
func TestUnwrapFindByItems_TwoArraysStillRefuseWithTheSameType(t *testing.T) {
	_, err := unwrapFindByItemsFor(obj(prop("name", scalar("string")), prop("data", arr(item())), prop("included", arr(item()))), "", []string{"name"})
	var amb *ErrAmbiguousCollection
	require.True(t, errors.As(err, &amb))
	assert.Equal(t, []string{"data", "included"}, amb.Candidates)
	assert.Contains(t, err.Error(), "itemsPath")
}

// A declared itemsPath is authoritative over identifiers.
func TestUnwrapFindByItems_ItemsPathBeatsIdentifiers(t *testing.T) {
	got, err := unwrapFindByItemsFor(vpcWithSubnets(), "subnets", []string{"name"})
	require.NoError(t, err)
	require.NotNil(t, findProp(got, "cidr"))
}

// RENDER: through the real matchability entry, the envelope-is-the-item kind is matchable on an identifier
// the object carries and the wrapper kind on the identifier its items carry.
func TestOneArrayEnvelopeRendersMatchabilityPerBranch(t *testing.T) {
	docWith := func(resp *Schema) *mockOASDocument {
		return &mockOASDocument{Paths: map[string]*mockPathItem{
			"/v1/things": {Ops: map[string]Operation{"get": &mockOperation{
				Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{"application/json": resp}}},
			}}},
		}}
	}
	verbs := []Verb{findByVerb("/v1/things", "", "")}

	mr := matchGen([]string{"name"}, verbs, docWith(vpcWithSubnets())).matchability()
	assert.Equal(t, MatchabilityCanMatch, mr.Verdict, "envelope is the item and carries name")
	assert.Empty(t, mr.Missing)

	mr = matchGen([]string{"name"}, verbs, docWith(wrapperOfItems())).matchability()
	assert.Equal(t, MatchabilityCanMatch, mr.Verdict, "wrapper: the items carry name")

	mr = matchGen([]string{"full_name"}, verbs, docWith(topicsRepo())).matchability()
	assert.Equal(t, MatchabilityCanMatch, mr.Verdict, "scalar array: the object is the item")
}

// The collection-count half must agree with the unwrap rule for the new branches.
func TestCollectionCountFollowsTheIdentifierRule(t *testing.T) {
	assert.False(t, findByCanReturnMoreThanOneItem(vpcWithSubnets(), "", []string{"name"}), "the VPC is one candidate")
	assert.True(t, findByCanReturnMoreThanOneItem(wrapperOfItems(), "", []string{"name"}))
	assert.True(t, findByCanReturnMoreThanOneItem(vpcWithSubnets(), "", nil), "no identity evidence: a collection")
	assert.False(t, findByCanReturnMoreThanOneItem(topicsRepo(), "", nil))
}
