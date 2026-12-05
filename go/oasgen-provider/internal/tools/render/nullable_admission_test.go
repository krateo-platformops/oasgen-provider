package render_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
)

// ISSUE 1129 (consumer report: a vendor-nullable field cannot be set to null on a CR).
//
// MEASURED BEFORE WRITING THIS: on origin/main the generated CRD ALREADY carries `nullable: true` for every
// construction path below, on all three dialects (#420 did the work). What was missing is a test that asks
// the AUTHORITY -- the apiserver's own schema validator, the one that decides admission -- whether a CR that
// says `null` is let in, and whether a sibling that is NOT nullable is still refused. The existing tests
// read the generated map; a map that says `nullable: true` and an apiserver that admits null are two
// different claims, and this file pins the second.
//
// WHICH FORM THE APISERVER WANTS: `nullable: true` beside a single `type`. A `type: [string, "null"]`
// array is NOT a legal structural CRD schema (apiextensions v1 takes one type string); OAS 3.1 documents
// spell nullability that way and reach the CRD as `nullable: true` -- the 3.1 arm below is what proves it.
//
// Every arm carries its non-nullable twin: without it "nullable works" is indistinguishable from "null is
// now accepted everywhere".

const nullableAdmV3 = `
openapi: 3.0.3
info: {title: things, version: "1.0"}
paths:
  /things:
    post:
      operationId: createThing
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [reqnull, required_status_checks, enforce_admins, required_pull_request_reviews, restrictions]
              properties:
                name: {type: string}
                plain: {type: string}
                desc: {type: string, nullable: true}
                required_status_checks: {type: object, nullable: true, properties: {strict: {type: boolean}, contexts: {type: array, items: {type: string}}}}
                enforce_admins: {type: boolean, nullable: true}
                required_pull_request_reviews: {type: object, nullable: true, properties: {dismiss_stale_reviews: {type: boolean}}}
                restrictions: {type: object, nullable: true, properties: {users: {type: array, items: {type: string}}}}
                reqnull: {type: object, nullable: true, properties: {a: {type: string}}}
                dflt: {type: string, nullable: true, default: x}
                nested:
                  type: object
                  properties:
                    inner: {type: string, nullable: true}
                    innerPlain: {type: string}
                list: {type: array, items: {type: string, nullable: true}}
                listPlain: {type: array, items: {type: string}}
                viaref: {$ref: '#/components/schemas/Nul'}
                viarefPlain: {$ref: '#/components/schemas/NotNul'}
                viaallof: {nullable: true, allOf: [{$ref: '#/components/schemas/Obj'}]}
                memberNull: {allOf: [{$ref: "#/components/schemas/NullObj"}]}
                memberPartial: {allOf: [{$ref: "#/components/schemas/NullObj"}, {$ref: "#/components/schemas/Obj"}]}
                memberTyped: {type: object, allOf: [{$ref: "#/components/schemas/NullObj"}]}
      responses:
        '201': {description: created}
  /things/{id}:
    get:
      operationId: getThing
      parameters:
        - {name: id, in: path, required: true, schema: {type: string}}
      responses:
        '200': {description: ok}
components:
  schemas:
    Nul: {type: string, nullable: true}
    NotNul: {type: string}
    Obj: {type: object, properties: {q: {type: string}}}
    NullObj: {type: object, nullable: true, properties: {q: {type: string}}}
`

// OAS 3.1 spells nullability as type: [T, "null"]. No allOf+nullable arm: 3.1 has no sibling `nullable`.
const nullableAdmV31 = `
openapi: 3.1.0
info: {title: things, version: "1.0"}
paths:
  /things:
    post:
      operationId: createThing
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [reqnull, required_status_checks, enforce_admins, required_pull_request_reviews, restrictions]
              properties:
                name: {type: string}
                plain: {type: string}
                desc: {type: [string, "null"]}
                required_status_checks: {type: [object, "null"], properties: {strict: {type: boolean}, contexts: {type: array, items: {type: string}}}}
                enforce_admins: {type: [boolean, "null"]}
                required_pull_request_reviews: {type: [object, "null"], properties: {dismiss_stale_reviews: {type: boolean}}}
                restrictions: {type: [object, "null"], properties: {users: {type: array, items: {type: string}}}}
                reqnull: {type: [object, "null"], properties: {a: {type: string}}}
                dflt: {type: [string, "null"], default: x}
                nested:
                  type: object
                  properties:
                    inner: {type: [string, "null"]}
                    innerPlain: {type: string}
                list: {type: array, items: {type: [string, "null"]}}
                listPlain: {type: array, items: {type: string}}
                viaref: {$ref: '#/components/schemas/Nul'}
                viarefPlain: {$ref: '#/components/schemas/NotNul'}
      responses:
        '201': {description: created}
  /things/{id}:
    get:
      operationId: getThing
      parameters:
        - {name: id, in: path, required: true, schema: {type: string}}
      responses:
        '200': {description: ok}
components:
  schemas:
    Nul: {type: [string, "null"]}
    NotNul: {type: string}
`

// Swagger 2.0 has no nullable keyword; the ecosystem uses x-nullable.
const nullableAdmV2 = `
swagger: "2.0"
info: {title: things, version: "1.0"}
paths:
  /things:
    post:
      operationId: createThing
      parameters:
        - name: body
          in: body
          schema:
            type: object
            required: [reqnull, required_status_checks, enforce_admins, required_pull_request_reviews, restrictions]
            properties:
              name: {type: string}
              plain: {type: string}
              desc: {type: string, x-nullable: true}
              required_status_checks: {type: object, x-nullable: true, properties: {strict: {type: boolean}, contexts: {type: array, items: {type: string}}}}
              enforce_admins: {type: boolean, x-nullable: true}
              required_pull_request_reviews: {type: object, x-nullable: true, properties: {dismiss_stale_reviews: {type: boolean}}}
              restrictions: {type: object, x-nullable: true, properties: {users: {type: array, items: {type: string}}}}
              reqnull: {type: object, x-nullable: true, properties: {a: {type: string}}}
              dflt: {type: string, x-nullable: true, default: x}
              nested:
                type: object
                properties:
                  inner: {type: string, x-nullable: true}
                  innerPlain: {type: string}
              list: {type: array, items: {type: string, x-nullable: true}}
              listPlain: {type: array, items: {type: string}}
              viaref: {$ref: '#/definitions/Nul'}
              viarefPlain: {$ref: '#/definitions/NotNul'}
              viaallof: {x-nullable: true, allOf: [{$ref: '#/definitions/Obj'}]}
              memberNull: {allOf: [{$ref: '#/definitions/NullObj'}]}
              memberPartial: {allOf: [{$ref: '#/definitions/NullObj'}, {$ref: '#/definitions/Obj'}]}
              memberTyped: {type: object, allOf: [{$ref: '#/definitions/NullObj'}]}
        - {name: qnull, in: query, type: string, x-nullable: true}
        - {name: qplain, in: query, type: string}
      responses:
        '201': {description: created}
  /things/{id}:
    get:
      operationId: getThing
      parameters:
        - {name: id, in: path, required: true, type: string}
      responses:
        '200': {description: ok}
definitions:
  Nul: {type: string, x-nullable: true}
  NotNul: {type: string}
  Obj: {type: object, properties: {q: {type: string}}}
  NullObj: {type: object, x-nullable: true, properties: {q: {type: string}}}
`

func renderNullableCRD(t *testing.T, oasText string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	rd := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, yaml.Unmarshal([]byte(`
apiVersion: ogen.krateo.io/v1alpha1
kind: RestDefinition
metadata: {name: thing}
spec:
  oasPath: /tmp/unused.yaml
  resourceGroup: example.krateo.io
  resource:
    kind: Thing
    identifiers: [name]
    verbsDescription:
      - {action: create, method: POST, path: /things}
      - {action: get, method: GET, path: "/things/{id}"}
`), rd))
	doc, err := oas2jsonschema.NewLibOASParser().Parse([]byte(strings.TrimSpace(oasText)))
	require.NoError(t, err)
	res, err := render.CRDs(context.Background(), rd, render.TargetGVK(rd, doc), oas2jsonschema.NewDocumentSet(doc), render.HasSecuritySchemes(doc))
	require.NoError(t, err)
	require.NotNil(t, res.CRD)
	return res.CRD
}

// admit runs the apiserver's own CR schema validation over {spec: spec} and returns what it refuses.
func admit(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition, spec map[string]any) field.ErrorList {
	t.Helper()
	var internal apiextensions.JSONSchemaProps
	require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil))
	v, _, err := apiservervalidation.NewSchemaValidator(&internal)
	require.NoError(t, err)
	return apiservervalidation.ValidateCustomResource(nil, map[string]any{
		"apiVersion": "example.krateo.io/v1alpha1", "kind": "Thing",
		"metadata": map[string]any{"name": "x"},
		"spec":     spec,
	}, v)
}

// The four required-and-nullable members of GitHub's PUT branch-protection body, which is what issue 1129
// was filed on: three object-typed, one boolean, all REQUIRED, null meaning "turn this protection off".
var githubProtectionMembers = []string{"required_status_checks", "enforce_admins", "required_pull_request_reviews", "restrictions"}

func nullableBase(over map[string]any) map[string]any {
	m := map[string]any{"id": "1", "reqnull": map[string]any{},
		"required_status_checks": map[string]any{}, "enforce_admins": true,
		"required_pull_request_reviews": map[string]any{}, "restrictions": map[string]any{}}
	for k, v := range over {
		m[k] = v
	}
	return m
}

func TestNullableIsAdmittedByTheApiserverOnEveryDialectAndPath(t *testing.T) {
	dialects := []struct {
		name, doc string
		allOf     bool // the dialect can spell "nullable wrapper around allOf"
	}{
		{"OAS 3.0", nullableAdmV3, true},
		{"OAS 3.1", nullableAdmV31, false},
		{"Swagger 2.0", nullableAdmV2, true},
	}
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			crd := renderNullableCRD(t, d.doc)

			// The apiserver must accept the CRD itself, with nullable beside a default included.
			assertApiserverAccepts(t, crd)

			// CONTROL: a plain CR is admitted, so every refusal below is the NULL's doing and not a
			// fixture that the apiserver would refuse anyway.
			require.Empty(t, admit(t, crd, nullableBase(nil)), "control CR must be admitted")
			require.Empty(t, admit(t, crd, nullableBase(map[string]any{"desc": "text"})), "a string in a nullable field")

			nullable := map[string]map[string]any{
				"scalar":             {"desc": nil},
				"required nullable":  {"reqnull": nil},
				"nullable with dflt": {"dflt": nil},
				"nested property":    {"nested": map[string]any{"inner": nil}},
				"array item":         {"list": []any{"a", nil}},
				"$ref'd schema":      {"viaref": nil},
			}
			if d.allOf {
				nullable["allOf wrapper"] = map[string]any{"viaallof": nil}
				nullable["allOf member"] = map[string]any{"memberNull": nil}
			}
			for name, over := range nullable {
				assert.Empty(t, admit(t, crd, nullableBase(over)), "%s: the vendor documents null here, the CRD must admit it", name)
			}

			notNullable := map[string]map[string]any{
				"scalar":          {"plain": nil},
				"nested property": {"nested": map[string]any{"innerPlain": nil}},
				"array item":      {"listPlain": []any{"a", nil}},
				"$ref'd schema":   {"viarefPlain": nil},
				"identifier":      {"name": nil},
			}
			if d.allOf {
				// Null is valid against an allOf only if EVERY branch admits it, and the wrapper itself.
				notNullable["allOf, one member not nullable"] = map[string]any{"memberPartial": nil}
				notNullable["allOf, typed wrapper not nullable"] = map[string]any{"memberTyped": nil}
			}
			for name, over := range notNullable {
				assert.NotEmpty(t, admit(t, crd, nullableBase(over)),
					"%s: NOT nullable in the document, null must still be REFUSED -- otherwise nullable is applied everywhere", name)
			}

			// The consumer's real shape: all four required-and-nullable members null AT ONCE, then each
			// absent in turn (an absent key must still be refused, null must not be).
			allNull := map[string]any{}
			for _, k := range githubProtectionMembers {
				allNull[k] = nil
			}
			assert.Empty(t, admit(t, crd, nullableBase(allNull)), "four required-and-nullable siblings, all null")
			for _, k := range githubProtectionMembers {
				absent := nullableBase(nil)
				delete(absent, k)
				assert.NotEmpty(t, admit(t, crd, absent), "%s is required: absent is refused even though null is legal", k)
			}

			// nullable + required: the KEY must still be present; null is a value, absent is not.
			missing := nullableBase(nil)
			delete(missing, "reqnull")
			assert.NotEmpty(t, admit(t, crd, missing), "required+nullable: an ABSENT key is still refused; only an explicit null is a value")
		})
	}
}

// Swagger 2.0 non-body parameter: hand-built, never reaches the shared converter (the #249/#255 shape).
func TestNullableNonBodyParameterIsAdmittedOnSwagger2(t *testing.T) {
	crd := renderNullableCRD(t, nullableAdmV2)
	require.Empty(t, admit(t, crd, nullableBase(map[string]any{"qplain": "s"})), "CONTROL: the parameter reaches the CRD")
	assert.Empty(t, admit(t, crd, nullableBase(map[string]any{"qnull": nil})))
	assert.NotEmpty(t, admit(t, crd, nullableBase(map[string]any{"qplain": nil})), "non-nullable query parameter still refuses null")
}
