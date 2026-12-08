package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// allOfWrappedFindByDoc reproduces issue 1120's shape: a findby item whose `metadata` is declared as
// {"allOf":[<ref'd object>],"nullable":true} with no type of its own, next to a plain nested object and a
// plain scalar. `metadata` has no `uid`.
func allOfWrappedFindByDoc() *mockOASDocument {
	wrapper := &Schema{
		Nullable: true,
		AllOf:    []*Schema{obj(prop("name", scalar("string")), prop("namespace", scalar("string")))},
	}
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		"/v1/items": {Ops: map[string]Operation{"get": &mockOperation{
			Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
				"application/json": obj(prop("items", arr(obj(
					prop("metadata", wrapper),
					prop("plain", obj(prop("name", scalar("string")))),
					prop("id", scalar("string")),
				)))),
			}}},
		}}},
	}}
}

// TestAllOfWrappedIdentifiersResolveInMatchability is issue 1120's acceptance test. Every arm asserts
// WHICH identifiers are missing, by name: a count cannot tell "resolved the wrappers" from "suppressed
// everything".
func TestAllOfWrappedIdentifiersResolveInMatchability(t *testing.T) {
	verbs := []Verb{findByVerb("/v1/items", "", "items")}

	t.Run("positive: identifiers behind an allOf+nullable wrapper resolve", func(t *testing.T) {
		g := matchGen([]string{"metadata.name", "metadata.namespace"}, verbs, allOfWrappedFindByDoc())
		res := g.matchability()
		assert.Empty(t, res.Missing)
		assert.Empty(t, g.warnIdentifiersMissingFromFindByResponse(res))
	})

	t.Run("negative: genuinely absent identifiers are still reported, by name", func(t *testing.T) {
		// metadata.uid is absent from the wrapper's member; plain.missing and nope from plain declarations.
		// If the fix merely suppressed the warning, these would vanish with the wrapped ones.
		g := matchGen([]string{"metadata.name", "metadata.uid", "plain.missing", "nope"}, verbs, allOfWrappedFindByDoc())
		assert.ElementsMatch(t, []string{"metadata.uid", "plain.missing", "nope"}, g.matchability().Missing)

		g2 := matchGen([]string{"metadata.name", "metadata.uid"}, verbs, allOfWrappedFindByDoc())
		sge := requireOneWarning(t, g2.warnIdentifiersMissingFromFindByResponse(g2.matchability()))
		assert.Contains(t, sge.Message, `"metadata.uid"`)
		assert.NotContains(t, sge.Message, `"metadata.name"`)
	})

	t.Run("no-change: identifiers without a wrapper still resolve", func(t *testing.T) {
		g := matchGen([]string{"id", "plain.name"}, verbs, allOfWrappedFindByDoc())
		assert.Empty(t, g.matchability().Missing)
	})

	t.Run("the raw schema is not mutated by the check", func(t *testing.T) {
		g := matchGen([]string{"metadata.name"}, verbs, allOfWrappedFindByDoc())
		_ = g.matchability()
		raw, _, err := extractRawResponseSchemaForAction(g.docs, verbs, ActionFindBy, g.generatorConfig)
		require.NoError(t, err)
		meta := raw.Properties[0].Schema.Items.Properties[0].Schema
		assert.NotEmpty(t, meta.AllOf, "matchability must work on a copy; the raw schema keeps its allOf")
	})

	// Fleet-shaped arm: several kinds against the same document, one genuinely absent. Asserts WHICH kind
	// is reported, because a count of 1 cannot tell "resolved the rest" from "broke another".
	t.Run("fleet: exactly one kind is reported and it is AlertRule", func(t *testing.T) {
		kinds := map[string][]string{
			"Vpc":       {"metadata.name"},
			"Kaas":      {"metadata.name", "metadata.namespace"},
			"Registry":  {"id"},
			"Folder":    {"plain.name"},
			"AlertRule": {"spec.name"}, // not declared anywhere: the one genuine absence
		}
		var reported []string
		for kind, ids := range kinds {
			g := matchGen(ids, verbs, allOfWrappedFindByDoc())
			if len(g.warnIdentifiersMissingFromFindByResponse(g.matchability())) > 0 {
				reported = append(reported, kind)
			}
		}
		assert.Equal(t, []string{"AlertRule"}, reported)
	})
}
