package oas2jsonschema

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Real document text through the real adapters, never mocks: mockOperation.GetParameters() never runs the
// pathParams merge, so a mock-based version of these tests would pass while proving nothing. See the note
// in duplicate_parameter_pathlevel_test.go.

// verbLevelDoc renders ONE document, ONE path, where every listed verb declares its OWN `id` parameter
// (no path-level declaration at all), with the type the map gives. Real adapters, real parse.
func verbLevelDoc(version string, verbs []string, types map[string]string) string {
	var b strings.Builder
	if version == "2" {
		b.WriteString("swagger: \"2.0\"\ninfo: {title: servers, version: \"1.0.0\"}\n")
	} else {
		b.WriteString("openapi: 3.0.3\ninfo: {title: servers, version: \"1.0.0\"}\n")
	}
	b.WriteString("paths:\n  /servers/{id}:\n")
	for _, verb := range verbs {
		b.WriteString("    " + verb + ":\n      parameters:\n")
		if version == "2" {
			fmt.Fprintf(&b, "        - name: id\n          in: path\n          required: true\n          type: %s\n", types[verb])
			b.WriteString("      responses: {\"200\": {description: ok, schema: {type: object, properties: {name: {type: string}}}}}\n")
		} else {
			fmt.Fprintf(&b, "        - name: id\n          in: path\n          required: true\n          schema: {type: %s}\n", types[verb])
			b.WriteString("      responses: {\"200\": {description: ok}}\n")
		}
	}
	return b.String()
}

// One path-level `id`, one verb overriding it, TWO verbs inheriting it. Each inheriting verb really does
// disagree with the override, but it is ONE defect, so it is ONE warning naming both ignored verbs.
// Previously this produced two warnings (get/update and get/delete).
func TestOneOverrideAgainstTwoInheritingVerbsIsOneWarning(t *testing.T) {
	for _, version := range []string{"2", "3"} {
		t.Run("oas"+version, func(t *testing.T) {
			spec := pathLevelDoc(version, "string", []string{"get", "put", "delete"}, map[string]string{"get": "integer"})
			props, dups := buildPathLevelSpec(t, spec, []Verb{verbGet, verbUpdate, verbDelete})

			assert.Contains(t, props, "id", "control: the parameter reached the loop")
			require.Len(t, dups, 1, "one defect, one warning, however many verbs inherit the other definition")
			var gerr SchemaGenerationError
			require.ErrorAs(t, dups[0], &gerr)
			assert.Equal(t, "spec.id", gerr.Path)
			msg := dups[0].Error()
			t.Logf("rendered message (oas%s): %s", version, msg)
			assert.Contains(t, msg, `"update"`)
			assert.Contains(t, msg, `"delete"`)
			assert.Contains(t, msg, `In effect: verb "get"'s own declaration. Ignored: the path item's declaration, inherited by "update" and "delete".`)
			assert.Equal(t, 1, strings.Count(msg, "path item"), "the shared path-item declaration is described once, not once per verb")
			assert.Equal(t, 1, strings.Count(msg, `verb "get"'s own declaration`), "the winner is named once")
		})
	}
}

// The wording must not claim a verb declared what it inherited, and must not use the inherited phrasing
// for a verb that did declare.
func TestDuplicateParameterWordingSeparatesDeclaredFromInherited(t *testing.T) {
	for _, version := range []string{"2", "3"} {
		t.Run("oas"+version+"/verb-level", func(t *testing.T) {
			spec := verbLevelDoc(version, []string{"get", "delete"}, map[string]string{"get": "integer", "delete": "string"})
			_, dups := buildPathLevelSpec(t, spec, []Verb{verbGet, verbDelete})
			require.Len(t, dups, 1)
			msg := dups[0].Error()
			t.Logf("rendered message (oas%s, verb-level): %s", version, msg)
			assert.Contains(t, msg, `In effect: verb "get"'s own declaration. Ignored: verb "delete"'s own declaration.`)
			assert.NotContains(t, msg, "path item", "both verbs declared it themselves; nothing was inherited")
		})
		t.Run("oas"+version+"/inherited", func(t *testing.T) {
			spec := pathLevelDoc(version, "string", []string{"get", "delete"}, map[string]string{"get": "integer"})
			_, dups := buildPathLevelSpec(t, spec, []Verb{verbGet, verbDelete})
			require.Len(t, dups, 1)
			msg := dups[0].Error()
			t.Logf("rendered message (oas%s, inherited): %s", version, msg)
			assert.Contains(t, msg, `In effect: verb "get"'s own declaration. Ignored: the path item's declaration, inherited by "delete".`)
			assert.NotContains(t, msg, `verb "delete"'s`, "delete declared nothing")
		})
		t.Run("oas"+version+"/winner-inherited", func(t *testing.T) {
			// get inherits the path-level string; update overrides it as integer. get is first, so the
			// INHERITED definition is the one in effect.
			spec := pathLevelDoc(version, "string", []string{"get", "put"}, map[string]string{"put": "integer"})
			_, dups := buildPathLevelSpec(t, spec, []Verb{verbGet, verbUpdate})
			require.Len(t, dups, 1)
			msg := dups[0].Error()
			t.Logf("rendered message (oas%s, winner inherited): %s", version, msg)
			assert.Contains(t, msg, `In effect: the path item's declaration, which "get" inherits. Ignored: verb "update"'s own declaration.`)
		})
	}
}

// Three verbs that each declare their own `id`, the first disagreeing with the other two: one warning.
func TestVerbLevelDisagreementAcrossThreeVerbsIsOneWarning(t *testing.T) {
	for _, version := range []string{"2", "3"} {
		t.Run("oas"+version, func(t *testing.T) {
			spec := verbLevelDoc(version, []string{"get", "put", "delete"}, map[string]string{"get": "integer", "put": "string", "delete": "string"})
			_, dups := buildPathLevelSpec(t, spec, []Verb{verbGet, verbUpdate, verbDelete})
			require.Len(t, dups, 1)
			msg := dups[0].Error()
			assert.Contains(t, msg, `In effect: verb "get"'s own declaration. Ignored: verb "update"'s own declaration; verb "delete"'s own declaration.`)
		})
	}
}

// Several verb-level losers AND a path-item loser in one finding: separate ignored declarations, with the
// inheriting verbs grouped under the one path-item declaration. get overrides (wins), update declares its
// own, delete inherits.
func TestMixedVerbLevelAndInheritedLosersAreSeparateDeclarations(t *testing.T) {
	for _, version := range []string{"2", "3"} {
		t.Run("oas"+version, func(t *testing.T) {
			spec := pathLevelDoc(version, "string", []string{"get", "put", "delete"}, map[string]string{"get": "integer", "put": "boolean"})
			_, dups := buildPathLevelSpec(t, spec, []Verb{verbGet, verbUpdate, verbDelete})
			require.Len(t, dups, 1)
			msg := dups[0].Error()
			t.Logf("rendered message (oas%s, mixed): %s", version, msg)
			assert.Contains(t, msg, `In effect: verb "get"'s own declaration. Ignored: verb "update"'s own declaration; the path item's declaration, inherited by "delete".`)
		})
	}
}

// Three inheriting verbs, listed in an order that is neither document order nor alphabetical, must be
// grouped in verbsDescription order. A map-iteration regression would make this fail instead of flake.
func TestInheritingVerbsAreGroupedInVerbsDescriptionOrder(t *testing.T) {
	verbFindBy := Verb{Action: "findby", Method: "PATCH", Path: "/servers/{id}"}
	for _, version := range []string{"2", "3"} {
		t.Run("oas"+version, func(t *testing.T) {
			spec := pathLevelDoc(version, "string", []string{"get", "put", "delete", "patch"}, map[string]string{"get": "integer"})
			for i := 0; i < 20; i++ {
				_, dups := buildPathLevelSpec(t, spec, []Verb{verbGet, verbDelete, verbUpdate, verbFindBy})
				require.Len(t, dups, 1)
				assert.Contains(t, dups[0].Error(), `Ignored: the path item's declaration, inherited by "delete", "update" and "findby".`)
			}
		})
	}
}
