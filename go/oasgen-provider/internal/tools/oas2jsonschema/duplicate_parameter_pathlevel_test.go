package oas2jsonschema

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These two tests are built from real document text parsed by the real adapters, never from mocks:
// mockOperation.GetParameters returns a hand-built list, so the path-item merge in
// libopenapi_adapter.go and libopenapi_v2_adapter.go would not run at all and a mock-based test of a
// path-level declaration would pass while proving nothing.
//
// DO NOT "simplify" these fixtures into mocks. mockOperation.GetParameters() returns a hand-built list and
// never runs either adapter, so the path-level merge (libopenapi_adapter.go and libopenapi_v2_adapter.go,
// the loop over pathParams) does not happen at all: such a test passes while measuring only its own setup.
// The verbosity of the real YAML is the point.

// pathLevelDoc renders ONE document, ONE path, with a path-level `id` parameter of pathType. verbParams
// maps a verb to the type of a verb-level `id` it declares itself (absent: it declares nothing).
// Swagger 2.0 writes the type directly on the parameter, OAS 3 nests it under `schema`.
func pathLevelDoc(version, pathType string, verbs []string, verbParams map[string]string) string {
	param := func(indent, typ string) string {
		if version == "2" {
			return fmt.Sprintf("%s- name: id\n%s  in: path\n%s  required: true\n%s  type: %s\n", indent, indent, indent, indent, typ)
		}
		return fmt.Sprintf("%s- name: id\n%s  in: path\n%s  required: true\n%s  schema: {type: %s}\n", indent, indent, indent, indent, typ)
	}
	ok := `responses: {"200": {description: ok}}`
	if version == "2" {
		ok = `responses: {"200": {description: ok, schema: {type: object, properties: {name: {type: string}}}}}`
	}
	var b strings.Builder
	if version == "2" {
		b.WriteString("swagger: \"2.0\"\ninfo: {title: servers, version: \"1.0.0\"}\n")
	} else {
		b.WriteString("openapi: 3.0.3\ninfo: {title: servers, version: \"1.0.0\"}\n")
	}
	b.WriteString("paths:\n  /servers/{id}:\n    parameters:\n")
	b.WriteString(param("      ", pathType))
	for _, verb := range verbs {
		b.WriteString("    " + verb + ":\n")
		if typ, declared := verbParams[verb]; declared {
			b.WriteString("      parameters:\n")
			b.WriteString(param("        ", typ))
		}
		b.WriteString("      " + ok + "\n")
	}
	return b.String()
}

// buildPathLevelSpec runs the real parse and the real generator, and returns the spec properties and the
// CodeDuplicateParameter warnings.
func buildPathLevelSpec(t *testing.T, spec string, verbs []Verb) (map[string]any, []error) {
	t.Helper()
	doc, err := NewLibOASParser().Parse([]byte(spec))
	require.NoError(t, err)
	g := NewOASSchemaGenerator(doc, DefaultGeneratorConfig(), &ResourceConfig{Verbs: verbs})
	raw, warnings, err := g.BuildSpecSchema()
	require.NoError(t, err, "a same-document disagreement must never refuse generation")
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	props, _ := out["properties"].(map[string]any)
	return props, duplicateParameterWarnings(warnings)
}

var (
	verbGet    = Verb{Action: "get", Method: "GET", Path: "/servers/{id}"}
	verbUpdate = Verb{Action: "update", Method: "PUT", Path: "/servers/{id}"}
	verbDelete = Verb{Action: "delete", Method: "DELETE", Path: "/servers/{id}"}
)

// A path-level parameter shared by every verb under the path is ONE declaration. Three verbs see `id`,
// but there is nothing for the declaration to disagree with, so the warning must stay silent. A detector
// that grouped by "verbs that mention the name" would fire on every document written this way.
func TestPathLevelParameterSharedByVerbsIsSilent(t *testing.T) {
	for _, version := range []string{"2", "3"} {
		t.Run("oas"+version, func(t *testing.T) {
			props, dups := buildPathLevelSpec(t, pathLevelDoc(version, "string", []string{"get", "put", "delete"}, nil), []Verb{verbGet, verbUpdate, verbDelete})

			assert.Contains(t, props, "id", "control: the path-level parameter reached the parameter loop, so a zero cannot come from a fixture that never got there")
			assert.Empty(t, dups, "one declaration shared by three verbs is not a disagreement")
		})
	}
}

// The hybrid: the path declares id as string, `get` overrides it as integer, `delete` inherits the
// path-level one. OAS says the verb-level declaration wins for `get`, so two definitions of
// `id` are in play and the warning fires exactly once.
func TestPathLevelParameterOverriddenByOneVerbWarnsOnce(t *testing.T) {
	for _, version := range []string{"2", "3"} {
		t.Run("oas"+version, func(t *testing.T) {
			props, dups := buildPathLevelSpec(t, pathLevelDoc(version, "string", []string{"get", "delete"}, map[string]string{"get": "integer"}), []Verb{verbGet, verbDelete})

			assert.Contains(t, props, "id")
			require.Len(t, dups, 1, "exactly one warning: one overriding verb, one inheriting verb")
			msg := dups[0].Error()
			t.Logf("rendered message (oas%s): %s", version, msg)
			assert.Contains(t, msg, "disagree")
			assert.Contains(t, msg, `verb "get"'s definition is the one in effect`, "get is first in verb order and its override wins")
		})
	}
}
