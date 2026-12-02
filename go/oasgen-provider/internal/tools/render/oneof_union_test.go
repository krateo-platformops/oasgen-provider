package render_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"sigs.k8s.io/yaml"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
)

// Issue 563: a property that is a bare oneOf/anyOf has no `type`, and oasgen used to drop the union and
// the description beside it, so the CRD said nothing about what the field was.
//
// WHAT IS ASSERTED, AND AGAINST WHAT. Not against the YAML we expect: against the apiserver's OWN
// pieces -- the structural-schema builder (refuses a CRD the apiserver would refuse to install), the
// schema validator that judges a custom resource, and the pruner that decides whether a value survives
// storage. Admission and pruning are the claims; the shape of the schema is not.
//
// HONEST SCOPE OF THE FIX. At plumbing v1.102.0 (crdgen) an untyped node already renders as "any value",
// so the three GitHub shapes were ADMITTED before this change too. What was lost, and is asserted here,
// is the description and the warning. The union is now handed to crdgen, which owns the structural
// degradation and reports it.

const oneOfDocTemplate = `
%s
paths:
  /things:
    post:
      operationId: createThing
      %s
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
        '200': {description: ok}
`

const oas3Header = `openapi: 3.0.3
info: {title: things, version: "1.0"}`

const oas2Header = `swagger: "2.0"
info: {title: things, version: "1.0"}
consumes: ["application/json"]
produces: ["application/json"]`

func oas3Body(valueSchema string) string {
	return `requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
                value:
` + indent(valueSchema, "                  ")
}

func oas2Body(valueSchema string) string {
	return `parameters:
        - name: body
          in: body
          schema:
            type: object
            properties:
              name: {type: string}
              value:
` + indent(valueSchema, "                ")
}

func indent(s, prefix string) string {
	var out []string
	for _, l := range strings.Split(strings.Trim(s, "\n"), "\n") {
		out = append(out, prefix+l)
	}
	return strings.Join(out, "\n")
}

const githubValue = `
description: The value to set for the field. For multi-select fields, provide an array of option names.
oneOf:
  - type: string
  - type: number
  - type: array
    items: {type: string}
`

func renderOneOf(t *testing.T, header string, body func(string) string, valueSchema string) (*apiextensionsv1.CustomResourceDefinition, []string) {
	t.Helper()
	oasText := fmt.Sprintf(oneOfDocTemplate, header, body(valueSchema))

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

	doc, err := oas2jsonschema.NewLibOASParser().Parse([]byte(strings.TrimSpace(oasText)))
	require.NoError(t, err)
	res, err := render.CRDs(context.Background(), rd, render.TargetGVK(rd, doc), oas2jsonschema.NewDocumentSet(doc), render.HasSecuritySchemes(doc))
	require.NoError(t, err)
	require.NotNil(t, res.CRD)

	// The apiserver must accept the CRD at all; a union it cannot install is the failure to avoid.
	assertApiserverAccepts(t, res.CRD)

	var warnings []string
	for _, w := range res.GenerationWarnings {
		warnings = append(warnings, w.Error())
	}
	return res.CRD, warnings
}

// valueSchemaOf returns spec.value from the generated CRD, failing loudly if the field is absent: a
// generator that dropped the field would otherwise make every admission assertion below vacuous.
func valueSchemaOf(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) apiextensionsv1.JSONSchemaProps {
	t.Helper()
	spec, ok := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	require.True(t, ok)
	v, ok := spec.Properties["value"]
	require.True(t, ok, "spec.value is absent from the generated CRD, so no admission assertion about it means anything")
	return v
}

// admitsValue asks the apiserver's schema validator whether spec.value would accept v, and whether the
// pruner keeps it (a value the validator accepts but pruning strips is lost at storage).
func admitsValue(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition, v any) (admitted, kept bool) {
	t.Helper()
	var internal apiextensions.JSONSchemaProps
	require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil))

	validator, _, err := validation.NewSchemaValidator(&internal)
	require.NoError(t, err)
	obj := map[string]any{"spec": map[string]any{"id": "x", "name": "n", "value": v}}
	admitted = len(validation.ValidateCustomResource(nil, obj, validator)) == 0

	structural, err := schema.NewStructural(&internal)
	require.NoError(t, err, "the generated schema is not structural")
	before, _ := json.Marshal(v)
	pruning.Prune(obj, structural, true)
	after, _ := json.Marshal(obj["spec"].(map[string]any)["value"])
	return admitted, string(before) == string(after)
}

func hasWarning(warnings []string, substr string) bool {
	for _, w := range warnings {
		if strings.Contains(w, substr) {
			return true
		}
	}
	return false
}

// SUBJECT. The three shapes GitHub accepts for `issues/create`'s `value`, from BOTH document versions.
// The acceptance criterion is "a bare-type oneOf renders identically from an OAS 2 and an OAS 3
// document": both adapters feed one converter, and this holds them to it.
func TestBareOneOfOfDivergentScalarsAdmitsEveryMemberShape(t *testing.T) {
	for name, tc := range map[string]struct {
		header string
		body   func(string) string
	}{
		"OAS 3": {oas3Header, oas3Body},
		"OAS 2": {oas2Header, oas2Body},
	} {
		t.Run(name, func(t *testing.T) {
			crd, warnings := renderOneOf(t, tc.header, tc.body, githubValue)
			value := valueSchemaOf(t, crd)

			for label, v := range map[string]any{
				"string":        "High",
				"number":        float64(3),
				"integer":       int64(3),
				"array<string>": []any{"a", "b"},
			} {
				admitted, kept := admitsValue(t, crd, v)
				require.True(t, admitted, "the apiserver REFUSES %s (%v) for spec.value, which GitHub accepts", label, v)
				require.True(t, kept, "the apiserver would PRUNE %s (%v) from spec.value at storage", label, v)
			}

			require.Contains(t, value.Description, "For multi-select fields",
				"the description beside the oneOf was lost")
			require.True(t, hasWarning(warnings, "spec.value"),
				"a oneOf was degraded with no warning naming the field; warnings: %v", warnings)
		})
	}
}

// INSTRUMENT CONTROL. The issue's premise was that the old rendering was `type: object`. The harness
// above must be able to tell that apart from the right answer, or "admitted" proves nothing.
func TestOneOfHarnessRefusesTheTypeObjectRendering(t *testing.T) {
	crd, _ := renderOneOf(t, oas3Header, oas3Body, githubValue)
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	spec.Properties["value"] = apiextensionsv1.JSONSchemaProps{
		Type:                   "object",
		XPreserveUnknownFields: boolPtr(true),
	}
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = spec

	for _, v := range []any{"High", float64(3), []any{"a", "b"}} {
		admitted, _ := admitsValue(t, crd, v)
		require.False(t, admitted, "the harness admitted %v under `type: object`; it cannot discriminate", v)
	}
}

func boolPtr(b bool) *bool { return &b }

// COMPATIBLE-TYPE NEGATIVE CONTROL. integer|number is not divergent, and crdgen says so: it keeps a
// native junction (no degradation, no warning) and the numbers it names stay validated -- a string is
// still refused, which a flattened any-value would not do.
func TestBareOneOfOfCompatibleNumbersIsNotFlattened(t *testing.T) {
	crd, warnings := renderOneOf(t, oas3Header, oas3Body, `
description: A numeric quantity.
oneOf:
  - type: integer
  - type: number
`)
	value := valueSchemaOf(t, crd)
	require.Equal(t, "A numeric quantity.", value.Description)
	require.False(t, hasWarning(warnings, "spec.value"), "a compatible union was reported as degraded: %v", warnings)

	for _, v := range []any{int64(3), float64(3.5)} {
		admitted, kept := admitsValue(t, crd, v)
		require.True(t, admitted && kept, "%v refused or pruned", v)
	}
	admitted, _ := admitsValue(t, crd, "High")
	require.False(t, admitted, "a numeric union admitted a string: it was flattened to any-value without a warning")
}

// integer|string is the one divergent pair a structural schema CAN express (x-kubernetes-int-or-string),
// so it must not be flattened either.
func TestBareOneOfOfIntegerAndStringIsIntOrString(t *testing.T) {
	crd, warnings := renderOneOf(t, oas3Header, oas3Body, `
description: Port or name.
anyOf:
  - type: integer
  - type: string
`)
	require.True(t, valueSchemaOf(t, crd).XIntOrString, "integer|string did not become x-kubernetes-int-or-string")
	require.False(t, hasWarning(warnings, "spec.value"), "%v", warnings)
	for _, v := range []any{"http", int64(80)} {
		admitted, kept := admitsValue(t, crd, v)
		require.True(t, admitted && kept, "%v refused or pruned", v)
	}
	admitted, _ := admitsValue(t, crd, []any{"a"})
	require.False(t, admitted)
}

// CONTROL: a oneOf beside a declared TYPE is left exactly as it rendered before. This is the shape most
// documents use (type: object + variants), and forwarding it would change generated CRDs and add
// warnings fleet-wide.
func TestTypedParentWithOneOfRendersAsBefore(t *testing.T) {
	crd, warnings := renderOneOf(t, oas3Header, oas3Body, `
type: object
description: A variant.
oneOf:
  - type: object
    properties: {a: {type: string}}
  - type: object
    properties: {b: {type: string}}
`)
	value := valueSchemaOf(t, crd)
	require.Equal(t, "object", value.Type)
	require.Empty(t, value.OneOf)
	require.False(t, hasWarning(warnings, "spec.value"), "%v", warnings)
}
