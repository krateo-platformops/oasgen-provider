package oas2jsonschema

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ISSUE 1309. x-kubernetes-map-type declared in an OAS document was dropped by the allowlist, so a map an
// author marked `atomic` reached rest-dynamic-controller's drift comparison (issue 1305, which reads the
// document at runtime) while the generated CRD showed no sign of it -- server-side apply kept merging a
// map the comparison treats as owned outright, and nothing told the author the declaration was understood.
//
// PAIRED ACROSS BOTH DOCUMENT VERSIONS, for the reason this package's own history demands: #249 shipped a
// feature that reached OAS 3 only, and #255 had to hand-copy validation keywords into the 2.0 path. The
// v2/v3 split is where this package loses features silently, so a single-version test here would be the
// known failure mode rather than thoroughness.

const v2MapTypeDoc = `
swagger: "2.0"
info: {title: volumes, version: "1.0.0"}
paths:
  /volumes:
    post:
      parameters:
        - name: body
          in: body
          required: true
          schema:
            type: object
            properties:
              name: {type: string}
              metadata:
                type: object
                x-kubernetes-map-type: atomic
                x-not-allowlisted: should-not-appear
                additionalProperties: {type: string}
              serverHeld:
                type: object
                additionalProperties: {type: string}
              explicitlyGranular:
                type: object
                x-kubernetes-map-type: granular
                additionalProperties: {type: string}
              bogus:
                type: object
                x-kubernetes-map-type: notAValue
                additionalProperties: {type: string}
      responses:
        "200": {description: ok}
`

const v3MapTypeDoc = `
openapi: 3.0.3
info: {title: volumes, version: "1.0.0"}
paths:
  /volumes:
    post:
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
                metadata:
                  type: object
                  x-kubernetes-map-type: atomic
                  x-not-allowlisted: should-not-appear
                  additionalProperties: {type: string}
                serverHeld:
                  type: object
                  additionalProperties: {type: string}
                explicitlyGranular:
                  type: object
                  x-kubernetes-map-type: granular
                  additionalProperties: {type: string}
                bogus:
                  type: object
                  x-kubernetes-map-type: notAValue
                  additionalProperties: {type: string}
      responses:
        "200": {description: ok}
`

// mapTypeSpecProps is listKeysSpecProps for this file's own path. The sibling helper hardcodes
// `/clients`, so reusing it here failed at SETUP with "path '/clients' not found" -- which is the right
// way for it to fail, and the reason the subject assertions below could not have been mistaken for
// passing.
func mapTypeSpecProps(t *testing.T, spec string) map[string]any {
	t.Helper()
	doc, err := NewLibOASParser().Parse([]byte(spec))
	require.NoError(t, err)
	require.NotNil(t, doc)

	g := NewOASSchemaGenerator(doc, DefaultGeneratorConfig(), &ResourceConfig{
		Verbs: []Verb{{Action: "create", Method: "POST", Path: "/volumes"}},
	})
	raw, _, err := g.BuildSpecSchema()
	require.NoError(t, err)

	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	props, ok := out["properties"].(map[string]any)
	require.True(t, ok, "the spec schema must have properties; got %s", raw)
	return props
}

func mapTypeOf(t *testing.T, props map[string]any, field string) (any, bool) {
	t.Helper()
	schema, ok := props[field].(map[string]any)
	require.True(t, ok, "SETUP: the generated spec has no %q property; got %v", field, props)
	v, present := schema["x-kubernetes-map-type"]
	return v, present
}

// SUBJECT: the declaration reaches the generated spec, from both document versions.
func TestTheMapTypeExtensionReachesTheGeneratedSpecFromBothVersions(t *testing.T) {
	t.Attr("okf-feature", "array-and-map-comparison")
	for _, tc := range []struct{ name, doc string }{
		{"swagger 2.0", v2MapTypeDoc},
		{"oas 3", v3MapTypeDoc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := mapTypeSpecProps(t, tc.doc)

			got, present := mapTypeOf(t, props, "metadata")
			require.True(t, present,
				"SUBJECT: x-kubernetes-map-type was declared on metadata and did not reach the generated "+
					"spec, so the CRD shows no sign of a declaration the drift comparison acts on (issue 1309)")
			assert.Equal(t, "atomic", got)

			granular, present := mapTypeOf(t, props, "explicitlyGranular")
			require.True(t, present,
				"granular is a legal value that states the default explicitly; dropping it would make the "+
					"generated CRD disagree with a document the author can read")
			assert.Equal(t, "granular", granular)
		})
	}
}

// Each exclusion is its own statement: one equality assertion over the whole spec is satisfied by a gate
// that is wrong for several reasons at once, and the failure would not say which.
func TestTheMapTypeExtensionExclusions(t *testing.T) {
	for _, tc := range []struct{ name, doc string }{
		{"swagger 2.0", v2MapTypeDoc},
		{"oas 3", v3MapTypeDoc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := mapTypeSpecProps(t, tc.doc)

			_, present := mapTypeOf(t, props, "serverHeld")
			assert.False(t, present, "a map that declares nothing must carry nothing")

			_, present = mapTypeOf(t, props, "bogus")
			assert.False(t, present,
				"a value apiextensions does not accept must be DROPPED, not emitted: an unrecognised value "+
					"makes the apiserver refuse the whole CRD, taking down every kind in it")

			marked, ok := props["metadata"].(map[string]any)
			require.True(t, ok)
			_, leaked := marked["x-not-allowlisted"]
			assert.False(t, leaked,
				"SETUP CONTROL: an unknown extension beside the allowlisted one must still be dropped, so "+
					"the assertions above are about the gate and not about a gate that stopped running")
		})
	}
}

// CONTROL: a document declaring none of it generates byte-identical output. schemaToMap guards on
// len(Extensions) > 0 and the schema-reflection guard compares field by field, so an empty non-nil
// extension map would be a shape change on every schema in every document -- a diff every consumer who
// fingerprints their CRDs would have to account for, for a feature they do not use.
func TestADocumentWithoutTheMapTypeExtensionIsUnchanged(t *testing.T) {
	const plain = `
openapi: 3.0.3
info: {title: volumes, version: "1.0.0"}
paths:
  /volumes:
    post:
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
                metadata:
                  type: object
                  additionalProperties: {type: string}
      responses:
        "200": {description: ok}
`
	props := mapTypeSpecProps(t, plain)
	metadata, ok := props["metadata"].(map[string]any)
	require.True(t, ok)
	for key := range metadata {
		assert.NotContains(t, key, "x-kubernetes-map-type",
			"a document declaring nothing must not gain an extension key")
	}
}
