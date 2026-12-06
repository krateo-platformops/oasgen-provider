//go:build unit

package render_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
)

// Pins two facts measured when plumbing went v1.102.0 -> v1.129.0, THROUGH render.CRDs (the production
// RestDefinition path), because the behaviours differ between crdgen called directly and crdgen called
// by us:
//
//   - `const: null` is a real tightening in crdgen v1.129.0 called directly (it emits `enum: [null]`),
//     but UNREACHABLE here: oasgen's OAS conversion discards `const` before crdgen sees it, so the
//     rendered field carries no enum. `const: "fixed"` is discarded the same way, which is the control
//     showing this is not specific to null. If a later change starts carrying `const`, these arms fail
//     and the reachability fact must be re-measured, not the assertion loosened.
//   - an untyped node (no `type`) keeps its `default` and `description` at v1.129.0; v1.102.0 dropped
//     them. The effect is silent defaulting of stored objects, not a new refusal.
//
// Every arm first asserts the typed sibling and the field itself EXIST in the rendered CRD, so a document
// that failed to parse or a field that was dropped cannot make an "absent enum" assertion pass vacuously.

const constNullUntypedDefaultDoc = `openapi: 3.1.0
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
                mode: {type: string, const: null, description: "const null"}
                bare: {const: null}
                fixed: {type: string, const: fixed}
                ratio: {default: 5, description: "untyped ratio"}
      responses:
        '201': {description: created}
  /things/{id}:
    get:
      operationId: getThing
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses:
        '200': {description: ok, content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
`

func renderConstNullUntypedDefault(t *testing.T) map[string]apiextensionsv1.JSONSchemaProps {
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
	doc, err := oas2jsonschema.NewLibOASParser().Parse([]byte(constNullUntypedDefaultDoc))
	require.NoError(t, err)
	res, err := render.CRDs(context.Background(), rd, render.TargetGVK(rd, doc), oas2jsonschema.NewDocumentSet(doc), render.HasSecuritySchemes(doc))
	require.NoError(t, err)
	require.NotNil(t, res.CRD)
	spec, ok := res.CRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	require.True(t, ok, "no spec in generated CRD")
	// Non-trivial render guard: the typed sibling must be there, or nothing below means anything.
	require.Contains(t, spec.Properties, "name", "fixture rendered empty; spec has %v", propNames(spec.Properties))
	require.Equal(t, "string", spec.Properties["name"].Type)
	return spec.Properties
}

func TestRenderConstNullCarriesNoEnum(t *testing.T) {
	props := renderConstNullUntypedDefault(t)

	for _, name := range []string{"mode", "bare", "fixed"} {
		p, ok := props[name]
		require.True(t, ok, "spec.%s absent; spec has %v", name, propNames(props))
		require.Empty(t, p.Enum, "spec.%s carries an enum: `const` is now reaching crdgen through render.CRDs. "+
			"Re-measure admission before accepting this; do not just loosen the arm.", name)
	}
	// What each field DID render, so "no enum" is read against a known shape.
	require.Equal(t, "string", props["mode"].Type)
	require.Equal(t, "const null", props["mode"].Description)
	require.Equal(t, "string", props["fixed"].Type)
	require.NotNil(t, props["bare"].XPreserveUnknownFields)
	require.True(t, *props["bare"].XPreserveUnknownFields)
}

func TestRenderUntypedNodeKeepsDefaultAndDescription(t *testing.T) {
	props := renderConstNullUntypedDefault(t)

	ratio, ok := props["ratio"]
	require.True(t, ok, "spec.ratio absent; spec has %v", propNames(props))
	require.Empty(t, ratio.Type, "the fixture's node must stay untyped or this arm tests something else")
	require.NotNil(t, ratio.Default, "plumbing v1.129.0 keeps `default` on an untyped node; v1.102.0 dropped it")
	require.JSONEq(t, "5", string(ratio.Default.Raw))
	require.Equal(t, "untyped ratio", ratio.Description)
}
