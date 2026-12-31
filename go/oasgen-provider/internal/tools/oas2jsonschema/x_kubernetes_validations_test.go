package oas2jsonschema

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// x-kubernetes-validations (issue 847) crosses the allowlist from BOTH document versions (issue 848).
//
// The v2 document below declares a rule in the two places a Swagger 2.0 document can: on a BODY schema
// property, which reaches the shared converter, and on a NON-BODY parameter, which is hand-built by
// synthesiseV2ParameterSchema and read NO extension before issue 848. The v3 document declares the same
// two. The assertion compares the two renders, because two assertions against one expectation can both be
// wrong in the same direction.
const v2ValidationsDoc = `
swagger: "2.0"
info: {title: things, version: "1.0.0"}
paths:
  /things:
    post:
      parameters:
        - name: region
          in: query
          type: string
          x-kubernetes-validations:
            - rule: "self.startsWith('eu-')"
              message: region must be in the EU
        - name: body
          in: body
          required: true
          schema:
            type: object
            properties:
              name:
                type: string
                x-kubernetes-validations:
                  - rule: "size(self) > 0"
      responses:
        "200": {description: ok}
`

const v3ValidationsDoc = `
openapi: 3.0.3
info: {title: things, version: "1.0.0"}
paths:
  /things:
    post:
      parameters:
        - name: region
          in: query
          schema:
            type: string
            x-kubernetes-validations:
              - rule: "self.startsWith('eu-')"
                message: region must be in the EU
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              properties:
                name:
                  type: string
                  x-kubernetes-validations:
                    - rule: "size(self) > 0"
      responses:
        "200": {description: ok}
`

func validationsSpec(t *testing.T, spec string) (props map[string]any, warnings []error) {
	t.Helper()
	doc, err := NewLibOASParser().Parse([]byte(spec))
	require.NoError(t, err)
	g := NewOASSchemaGenerator(doc, DefaultGeneratorConfig(), &ResourceConfig{
		Verbs: []Verb{{Action: "create", Method: "POST", Path: "/things"}},
	})
	raw, warnings, err := g.BuildSpecSchema()
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	props, ok := out["properties"].(map[string]any)
	require.True(t, ok, "no properties in %s", raw)
	return props, warnings
}

func TestValidationsReachTheSpecFromBothDocumentVersionsAtBothSites(t *testing.T) {
	t.Attr("okf-feature", "cel-rules")
	for _, tc := range []struct{ name, doc string }{
		{"swagger 2.0", v2ValidationsDoc},
		{"openapi 3", v3ValidationsDoc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props, _ := validationsSpec(t, tc.doc)

			name := props["name"].(map[string]any)
			assert.Equal(t, []any{map[string]any{"rule": "size(self) > 0"}}, name[ExtValidations],
				"the BODY property's rule did not reach the spec")

			region, ok := props["region"].(map[string]any)
			require.True(t, ok, "the query parameter is missing from the spec: %v", props)
			assert.Equal(t, []any{map[string]any{
				"rule": "self.startsWith('eu-')", "message": "region must be in the EU"}}, region[ExtValidations],
				"the NON-BODY parameter's rule did not reach the spec: synthesiseV2ParameterSchema must read the parameter's extensions (issue 848)")
		})
	}
}

// A document that declares no rule must carry no key and no rejection.
func TestNoValidationsMeansNoKey(t *testing.T) {
	props, warnings := validationsSpec(t, `
openapi: 3.0.3
info: {title: things, version: "1.0.0"}
paths:
  /things:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
      responses:
        "200": {description: ok}
`)
	assert.NotContains(t, props["name"], ExtValidations)
	assert.Equal(t, "string", props["name"].(map[string]any)["type"], "control: the property must still render")
	for _, w := range warnings {
		code, _ := CodeOf(w)
		assert.NotEqual(t, string(CodeCELRuleDropped), code)
	}
}

// Malformed entries are refused individually, each reported with its path and index; well-formed
// neighbours are kept.
func TestMalformedValidationEntriesAreRefusedPerEntryAndReported(t *testing.T) {
	t.Attr("okf-feature", "cel-rules")
	props, warnings := validationsSpec(t, `
openapi: 3.0.3
info: {title: things, version: "1.0.0"}
paths:
  /things:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name:
                  type: string
                  x-kubernetes-validations:
                    - rule: "size(self) > 0"
                    - {message: "no rule"}
                    - {rule: "true", message: 7}
                    - "just a string"
                    - {rule: "true", optionalOldSelf: "yes"}
                    - {rule: "size(self) < 9", reason: FieldValueInvalid, fieldPath: ".x", optionalOldSelf: true, unknownMember: dropped}
                    - {rule: "", message: "an empty rule enforces nothing"}
      responses:
        "200": {description: ok}
`)
	assert.Equal(t, []any{
		map[string]any{"rule": "size(self) > 0"},
		map[string]any{"rule": "size(self) < 9", "reason": "FieldValueInvalid", "fieldPath": ".x", "optionalOldSelf": true},
	}, props["name"].(map[string]any)[ExtValidations],
		"only the well-formed entries must survive, with unknown members stripped")

	var indexes []string
	for _, w := range warnings {
		if code, _ := CodeOf(w); code == string(CodeCELRuleDropped) {
			p, _ := PathOf(w)
			assert.Equal(t, "spec.name", p)
			indexes = append(indexes, w.Error())
		}
	}
	require.Len(t, indexes, 5, "each of the five refused entries must be reported: %v", indexes)
	for i, idx := range []string{"[1]", "[2]", "[3]", "[4]", "[6]"} {
		assert.Contains(t, indexes[i], idx)
	}
}

func TestAValidationsValueThatIsNotAListIsRefusedAndReported(t *testing.T) {
	_, warnings := validationsSpec(t, `
openapi: 3.0.3
info: {title: things, version: "1.0.0"}
paths:
  /things:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name:
                  type: string
                  x-kubernetes-validations: "size(self) > 0"
      responses:
        "200": {description: ok}
`)
	var n int
	for _, w := range warnings {
		if code, _ := CodeOf(w); code == string(CodeCELRuleDropped) {
			n++
			assert.Contains(t, w.Error(), "must be a list")
		}
	}
	assert.Equal(t, 1, n)
}
