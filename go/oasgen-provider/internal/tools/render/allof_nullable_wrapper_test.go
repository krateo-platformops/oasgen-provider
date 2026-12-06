package render_test

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
)

// PR 1140 keeps the nested properties of a wrapper shaped `{allOf: [...], nullable: true}` with NO `type`
// of its own. Its only coverage was Go-constructed unit fixtures
// (TestAllOfNullableWrapperKeepsNestedProperties in oas2jsonschema). The shape was measured ABSENT from
// every document anyone could walk: azuredevops (57 allOf, 0 nullable), keycloak (0 nullable), github-kog
// (0 allOf, 9 nullable, all typed leaves) and our own samples/testdata (0 hits, though only 29 of 44
// candidate files parsed). So no document-driven test routed this shape through the renderer. This one
// does: OpenAPI text, the real parser, render.CRDs, then the apiserver's own validator. Do not delete it
// as redundant with the unit test.

const allOfWrapperDoc = `openapi: 3.0.3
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
              properties:
                name: {type: string}
                address:
                  allOf:
                    - type: object
                      properties:
                        city: {type: string}
                        zip: {type: string}
                  NULLABLE_LINE
      responses:
        '201': {description: created}
  /things/{id}:
    get:
      operationId: getThing
      parameters:
        - name: id
          in: path
          required: true
          schema: {type: string}
      responses:
        '200':
          description: ok
          content:
            application/json:
              schema:
                type: object
                properties:
                  name: {type: string}
`

func renderAllOfWrapper(t *testing.T, nullableLine string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	oasText := strings.Replace(allOfWrapperDoc, "NULLABLE_LINE", nullableLine, 1)

	rd := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, yaml.Unmarshal([]byte(`
apiVersion: ogen.krateo.io/v1alpha1
kind: RestDefinition
metadata:
  name: thing
spec:
  oasPath: /tmp/unused.yaml
  resourceGroup: example.krateo.io
  resource:
    kind: Thing
    identifiers: [name]
    verbsDescription:
      - action: create
        method: POST
        path: /things
      - action: get
        method: GET
        path: /things/{id}
`), rd))

	doc, err := oas2jsonschema.NewLibOASParser().Parse([]byte(oasText))
	require.NoError(t, err)
	res, err := render.CRDs(context.Background(), rd, render.TargetGVK(rd, doc), oas2jsonschema.NewDocumentSet(doc), render.HasSecuritySchemes(doc))
	require.NoError(t, err)
	require.NotNil(t, res.CRD)
	assertApiserverAccepts(t, res.CRD)
	return res.CRD
}

// addressSchema locates `address` in the generated CRD's spec, failing loudly if it is absent so that
// a dropped field cannot make the assertions below vacuous.
func addressSchema(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) apiextensionsv1.JSONSchemaProps {
	t.Helper()
	root := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	spec, ok := root.Properties["spec"]
	require.True(t, ok, "no spec in generated CRD")
	addr, ok := spec.Properties["address"]
	require.True(t, ok, "spec.address absent; spec has %v", propNames(spec.Properties))
	return addr
}

func propNames(m map[string]apiextensionsv1.JSONSchemaProps) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestRenderAllOfNullableWrapperKeepsNestedProperties(t *testing.T) {
	// Arm A: the wrapper carries nullable:true and no type -- the shape under test.
	// Arm B: the same document without the wrapper's nullable.
	// The arms differ ONLY in that flag. Nested properties must survive in both; what differs is whether
	// the generated field admits null.
	nullable := addressSchema(t, renderAllOfWrapper(t, "nullable: true"))
	plain := addressSchema(t, renderAllOfWrapper(t, ""))

	for _, arm := range []struct {
		name string
		addr apiextensionsv1.JSONSchemaProps
	}{{"nullable", nullable}, {"plain", plain}} {
		require.Equal(t, "object", arm.addr.Type, "%s arm: wrapper must inherit the member's type", arm.name)
		require.Contains(t, arm.addr.Properties, "city", "%s arm: nested property dropped", arm.name)
		require.Contains(t, arm.addr.Properties, "zip", "%s arm: nested property dropped", arm.name)
	}
	require.True(t, nullable.Nullable, "nullable arm: wrapper must admit null")
	require.False(t, plain.Nullable, "plain arm: wrapper must not admit null")
}
