package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1213. The spec comes from the CREATE body, the update request from the UPDATE body. A top-level spec
// field the update operation has no destination for is served and never sent. Both arms share one create
// schema, [metadata, properties]; only the update schema differs.

const (
	notSendableCreatePath = "/things"
	notSendableItemPath   = "/things/{id}"
)

func notSendableDoc(updateBody *Schema, createBody *Schema) *mockOASDocument {
	idParam := ParameterInfo{Name: "id", In: "path", Required: true, Schema: scalar("string")}
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		notSendableCreatePath: {Ops: map[string]Operation{
			"post": &mockOperation{RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": createBody}}},
		}},
		notSendableItemPath: {Ops: map[string]Operation{
			"put": &mockOperation{
				Parameters:  []ParameterInfo{idParam, {Name: "region", In: "query", Schema: scalar("string")}},
				RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": updateBody}},
			},
			"get": &mockOperation{
				Parameters: []ParameterInfo{idParam, {Name: "org", In: "path", Required: true, Schema: scalar("string")}},
				Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
					"application/json": obj(prop("id", scalar("string"))),
				}}},
			},
		}},
	}}
}

func notSendableCreateBody() *Schema {
	return obj(
		prop("metadata", obj(prop("name", scalar("string")))),
		prop("properties", obj(prop("keep", scalar("string")), prop("dropped", scalar("string")))),
		prop("region", obj(prop("x", scalar("string")))), // an UPDATE query parameter (object-valued so the rule WOULD fire without the destination)
		prop("org", obj(prop("x", scalar("string")))),    // a GET path parameter: addresses the object, not state the update carries
		prop("auto_init", scalar("boolean")),             // a create-only SCALAR: an instruction, never reported
		prop("template", scalar("string")),
	)
}

func notSendableGen(updateBody *Schema, mutate func(*ResourceConfig)) *OASSchemaGenerator {
	rc := &ResourceConfig{
		Identifiers: []string{"id"},
		Verbs: []Verb{
			{Action: ActionCreate, Method: "POST", Path: notSendableCreatePath},
			{Action: ActionGet, Method: "GET", Path: notSendableItemPath},
			{Action: ActionUpdate, Method: "PUT", Path: notSendableItemPath},
		},
	}
	if mutate != nil {
		mutate(rc)
	}
	return &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		resourceConfig:  rc,
		docs:            NewDocumentSet(notSendableDoc(updateBody, notSendableCreateBody())),
	}
}

// notSendableWarnings runs the production Generate and returns the warnings of this code, so the assertion
// is on the channel the render layer reads and not on the detector function alone.
func notSendableWarnings(t *testing.T, g *OASSchemaGenerator) []error {
	t.Helper()
	return warningsWithCode(t, g, CodeSpecFieldNotSendableByUpdate)
}

// ARM 1: the update declares only [metadata]. `properties` is reported, and ONLY properties: region (an
// update query param), id (an update path param) and org (another verb's path param) each have a home.
func TestSpecFieldNotSendableFiresForAnObjectTheUpdateOmits(t *testing.T) {
	g := notSendableGen(obj(prop("metadata", obj(prop("name", scalar("string"))))), nil)

	// SETUP: the spec really carries all five, so the denominator and the controls are not vacuous.
	spec, _, err := g.BuildSpecSchema()
	require.NoError(t, err)
	for _, f := range []string{`"metadata"`, `"properties"`, `"region"`, `"org"`, `"id"`, `"auto_init"`, `"template"`} {
		require.Contains(t, string(spec), f, "SETUP: the generated spec must carry %s", f)
	}

	ws := notSendableWarnings(t, g)
	require.Len(t, ws, 1, "exactly one field has no destination")
	code, _ := CodeOf(ws[0])
	assert.Equal(t, "SpecFieldNotSendableByUpdate", code)
	assert.Contains(t, ws[0].Error(), `"properties"`)
	assert.Contains(t, ws[0].Error(), "1 of 7 top-level spec fields", "the denominator is stated: N of M")
	assert.Contains(t, ws[0].Error(), "[metadata]", "the message names what the update body declares")
	for _, control := range []string{`"region"`, `"id"`, `"org"`, `"auto_init"`, `"template"`} {
		assert.NotContains(t, ws[0].Error(), "spec field "+control, "%s has a destination elsewhere and must not be named", control)
	}
	// Path follows the sibling convention: the verb index.
	p, _ := PathOf(ws[0])
	assert.Equal(t, "spec.resource.verbsDescription[2]", p)
}

// ARM 2, THE NEGATIVE CONTROL: the update declares [metadata, properties] (with one leaf fewer than create).
// The object is assembled and the dropped leaf is the prune's to report. This detector must stay silent.
func TestSpecFieldNotSendableStaysSilentWhenTheUpdateDeclaresTheObject(t *testing.T) {
	g := notSendableGen(obj(
		prop("metadata", obj(prop("name", scalar("string")))),
		prop("properties", obj(prop("keep", scalar("string")))),
	), nil)

	spec, _, err := g.BuildSpecSchema()
	require.NoError(t, err)
	require.Contains(t, string(spec), `"dropped"`, "SETUP: the create-only leaf is in the spec, so the asymmetry is real")

	assert.Empty(t, notSendableWarnings(t, g))
}

// A request-direction mapping on the update that reads the field gives it a destination.
func TestSpecFieldNotSendableIgnoresAFieldAnInBodyMappingReads(t *testing.T) {
	g := notSendableGen(obj(prop("metadata", obj(prop("name", scalar("string"))))), func(rc *ResourceConfig) {
		rc.Verbs[2].FieldMapping = []FieldMappingEntry{{InBody: "metadata.name", InCustomResource: "spec.properties.keep"}}
	})
	assert.Empty(t, notSendableWarnings(t, g))
}

// An identifier is a selector, not state the update must carry.
func TestSpecFieldNotSendableIgnoresAnIdentifier(t *testing.T) {
	g := notSendableGen(obj(prop("metadata", obj(prop("name", scalar("string"))))), func(rc *ResourceConfig) {
		rc.Identifiers = []string{"id", "properties"}
	})
	assert.Empty(t, notSendableWarnings(t, g))
}

// Silent where the question does not apply: no create (the spec IS the update body), a bodyless update, a
// dispatch kind, two updates.
func TestSpecFieldNotSendableDetectionSet(t *testing.T) {
	omit := obj(prop("metadata", obj(prop("name", scalar("string")))))

	t.Run("no create verb", func(t *testing.T) {
		g := notSendableGen(omit, func(rc *ResourceConfig) { rc.Verbs = rc.Verbs[1:] })
		assert.Empty(t, notSendableWarnings(t, g))
	})
	t.Run("two update verbs", func(t *testing.T) {
		g := notSendableGen(omit, func(rc *ResourceConfig) {
			rc.Verbs = append(rc.Verbs, Verb{Action: ActionUpdate, Method: "PUT", Path: notSendableItemPath})
		})
		assert.Empty(t, notSendableWarnings(t, g))
	})
	t.Run("update body names no property", func(t *testing.T) {
		g := notSendableGen(obj(), nil)
		assert.Empty(t, notSendableWarnings(t, g))
	})
	t.Run("control: the same definition fires", func(t *testing.T) {
		assert.Len(t, notSendableWarnings(t, notSendableGen(omit, nil)), 1)
	})
}
