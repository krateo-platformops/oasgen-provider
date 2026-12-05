package fieldmapping

import (
	"context"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// issue 1141: pins the rule that oasgen-provider's ResponseSourcesRetained condition mirrors
// (go/oasgen-provider/internal/controllers/restdefinition/consumed_response_keys.go). A response
// fieldMapping removes its source key unless the mapping is in place or another entry in the same call
// writes that key. If this file's expectations change, that condition must change with them.

func present(body map[string]interface{}, k string) bool { _, ok := body[k]; return ok }

func TestSourceRemovalRule(t *testing.T) {
	run := func(items ...getter.FieldMappingItem) map[string]interface{} {
		body := map[string]interface{}{"role_name": "admin", "id": "1"}
		require.NoError(t, NormalizeResponseBody(context.Background(), getVerb(items...), []string{"get"}, body))
		return body
	}

	// CONSUMED: relocation with no writer back.
	b := run(getter.FieldMappingItem{InResponse: "role_name", InCustomResource: "spec.permission"})
	assert.Equal(t, "admin", b["permission"])
	assert.False(t, present(b, "role_name"), "the source is removed")

	// NOT CONSUMED: another entry writes the key back (the consumer's identity entry), in either order.
	for _, items := range [][]getter.FieldMappingItem{
		{{InResponse: "role_name", InCustomResource: "spec.permission"}, {InResponse: "role_name", InCustomResource: "status.role_name"}},
		{{InResponse: "role_name", InCustomResource: "status.role_name"}, {InResponse: "role_name", InCustomResource: "spec.permission"}},
	} {
		b = run(items...)
		assert.Equal(t, "admin", b["permission"])
		assert.Equal(t, "admin", b["role_name"], "an entry writing the key back keeps it")
	}

	// NOT CONSUMED: in place.
	b = run(getter.FieldMappingItem{InResponse: "id", InCustomResource: "status.id"})
	assert.Equal(t, "1", b["id"])
}

// A writer on a different action set protects nothing, because the call is per action set.
func TestSourceRemovalRuleIsPerActionSet(t *testing.T) {
	verbs := []getter.VerbsDescription{
		{Action: "get", FieldMapping: []getter.FieldMappingItem{{InResponse: "role_name", InCustomResource: "spec.permission"}}},
		{Action: "create", FieldMapping: []getter.FieldMappingItem{{InResponse: "role_name", InCustomResource: "status.role_name"}}},
	}
	body := map[string]interface{}{"role_name": "admin"}
	require.NoError(t, NormalizeResponseBody(context.Background(), verbs, []string{"get"}, body))
	assert.False(t, present(body, "role_name"))
}

// Exact path equality, not prefix: a writer at `a` does not protect `a.b`.
func TestSourceRemovalRuleIsExactPathNotPrefix(t *testing.T) {
	body := map[string]interface{}{"a": map[string]interface{}{"b": "x"}}
	items := []getter.FieldMappingItem{
		{InResponse: "a.b", InCustomResource: "spec.moved"},
		{InResponse: "a", InCustomResource: "status.a"},
	}
	require.NoError(t, NormalizeResponseBody(context.Background(), getVerb(items...), []string{"get"}, body))
	assert.Equal(t, "x", body["moved"])
	inner, _ := body["a"].(map[string]interface{})
	_, still := inner["b"]
	assert.False(t, still, "a.b is removed although `a` is written")
}
