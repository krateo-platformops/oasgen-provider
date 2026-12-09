package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1183. The detector warns only on an INTERSECTION: every get/findby route is addressed by a spec
// field that the update's body also carries. These tests pin the positive arm and each exclusion, so that
// "any spec-addressed observe" cannot pass them.

// updatedFieldDoc: POST /things (body: name, color), GET /things (collection, for findby),
// GET /things/{name}, and GET/PUT /things/by-id/{id}. The PUT body is built per test.
func updatedFieldDoc(putBody *Schema) *mockOASDocument {
	item := obj(prop("id", scalar("string")), prop("name", scalar("string")), prop("color", scalar("string")))
	ok := map[int]ResponseInfo{200: {Content: map[string]*Schema{"application/json": item}}}
	put := &mockOperation{Parameters: []ParameterInfo{pparam("id")}, Responses: ok}
	if putBody != nil {
		put.RequestBody = RequestBodyInfo{Content: map[string]*Schema{"application/json": putBody}}
	}
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		"/things": {Ops: map[string]Operation{
			"post": &mockOperation{RequestBody: RequestBodyInfo{Content: map[string]*Schema{
				"application/json": obj(prop("name", scalar("string")), prop("color", scalar("string"))),
			}}},
			"get": &mockOperation{Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
				"application/json": arr(item),
			}}}},
		}},
		"/things/{name}": {Ops: map[string]Operation{
			"get": &mockOperation{Parameters: []ParameterInfo{pparam("name")}, Responses: ok},
			"put": &mockOperation{Parameters: []ParameterInfo{pparam("name")}, Responses: ok,
				RequestBody: RequestBodyInfo{Content: map[string]*Schema{
					"application/json": obj(prop("name", scalar("string")), prop("color", scalar("string"))),
				}}},
		}},
		"/things/by-id/{id}": {Ops: map[string]Operation{
			"get": &mockOperation{Parameters: []ParameterInfo{pparam("id")}, Responses: ok},
			"put": put,
		}},
	}}
}

// updatedFieldGen: observe = GET /things/{name} (name auto-filled from spec.name); update =
// PUT /things/by-id/{id}, addressed by status id. Both name and color are in the update body unless the
// test narrows it.
func updatedFieldGen(putBody *Schema, mutate func(*ResourceConfig)) *OASSchemaGenerator {
	if putBody == nil {
		putBody = obj(prop("name", scalar("string")), prop("color", scalar("string")))
	}
	doc := updatedFieldDoc(putBody)
	rc := &ResourceConfig{
		Identifiers:            []string{"name"},
		AdditionalStatusFields: []string{"id"},
		ExcludedSpecFields:     []string{"id"},
		Verbs: []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/things"},
			{Action: ActionGet, Method: "GET", Path: "/things/{name}"},
			{Action: ActionUpdate, Method: "PUT", Path: "/things/by-id/{id}"},
		},
	}
	if mutate != nil {
		mutate(rc)
	}
	return &OASSchemaGenerator{generatorConfig: DefaultGeneratorConfig(), resourceConfig: rc, docs: NewDocumentSet(doc)}
}

func updatedFieldWarnings(t *testing.T, g *OASSchemaGenerator) []error {
	t.Helper()
	res, err := g.Generate()
	require.NoError(t, err)
	var out []error
	for _, w := range res.GenerationWarnings {
		if c, ok := CodeOf(w); ok && c == string(CodeObserveAddressedByUpdatedField) {
			out = append(out, w)
		}
	}
	return out
}

// CONTROL 1: the observe addresses by spec.name (path parameter, same-name fill) and the update body
// carries name. Fires at the kind-level path (issue 1256: the array, no index), naming the field and the
// verb the binding was read from.
func TestObserveAddressedByUpdatedFieldWarns(t *testing.T) {
	ws := updatedFieldWarnings(t, updatedFieldGen(nil, nil))
	require.Len(t, ws, 1)
	p, _ := PathOf(ws[0])
	assert.Equal(t, "spec.resource.verbsDescription", p)
	assert.Contains(t, ws[0].Error(), "spec.name")
	assert.Contains(t, ws[0].Error(), `path parameter "name"`)
}

// CONTROL 3 (boundary): the same observe, but the update body does NOT carry name. This is what makes the
// set an intersection and not "any spec-addressed observe".
func TestObserveAddressedByFieldTheUpdateDoesNotCarryIsSilent(t *testing.T) {
	g := updatedFieldGen(obj(prop("color", scalar("string"))), nil)
	res, err := g.Generate()
	require.NoError(t, err)
	require.Contains(t, string(res.SpecSchema), `"name"`, "premise: the spec carries name, so the observe IS spec-addressed")
	assert.Empty(t, updatedFieldWarnings(t, updatedFieldGen(obj(prop("color", scalar("string"))), nil)))
}

// An explicit mapping reaches the same walk: a path parameter bound from spec.name under another name.
func TestExplicitSpecMappingWarns(t *testing.T) {
	ws := updatedFieldWarnings(t, updatedFieldGen(nil, func(rc *ResourceConfig) {
		rc.Verbs[1].FieldMapping = []FieldMappingEntry{{InPath: "name", InCustomResource: "spec.name"}}
	}))
	require.Len(t, ws, 1)
}

// A findby addressed by an explicit inQuery from spec.name is an address too.
func TestFindByQueryFromSpecWarns(t *testing.T) {
	ws := updatedFieldWarnings(t, updatedFieldGen(nil, func(rc *ResourceConfig) {
		rc.Verbs[1] = Verb{Action: ActionFindBy, Method: "GET", Path: "/things",
			FieldMapping: []FieldMappingEntry{{InQuery: "name", InCustomResource: "spec.name"}}}
	}))
	require.Len(t, ws, 1)
	assert.Contains(t, ws[0].Error(), `query parameter "name"`)
}

// An update body field renamed by an inBody mapping changes the spec field it READS.
func TestUpdateBodyMappingReadsSpecField(t *testing.T) {
	ws := updatedFieldWarnings(t, updatedFieldGen(obj(prop("label", scalar("string"))), func(rc *ResourceConfig) {
		rc.Verbs[2].FieldMapping = []FieldMappingEntry{{InBody: "label", InCustomResource: "spec.name"}}
	}))
	require.Len(t, ws, 1)
	// and mapped away: the body's own `name` is no longer the spec field
	assert.Empty(t, updatedFieldWarnings(t, updatedFieldGen(obj(prop("name", scalar("string"))), func(rc *ResourceConfig) {
		rc.Verbs[2].FieldMapping = []FieldMappingEntry{{InBody: "name", InCustomResource: "spec.color"}}
	})))
}

// EXCLUSIONS, each against the positive control above.
func TestObserveAddressedByUpdatedFieldExclusions(t *testing.T) {
	require.Len(t, updatedFieldWarnings(t, updatedFieldGen(nil, nil)), 1, "control: the unmodified definition fires")
	cases := map[string]func(*ResourceConfig){
		"no update verb":    func(rc *ResourceConfig) { rc.Verbs = rc.Verbs[:2] },
		"no create verb":    func(rc *ResourceConfig) { rc.Verbs = rc.Verbs[1:] },
		"no get or findby":  func(rc *ResourceConfig) { rc.Verbs = []Verb{rc.Verbs[0], rc.Verbs[2]} },
		"delegated observe": func(rc *ResourceConfig) { rc.ObserveDelegated = true },
		"resolver on the route": func(rc *ResourceConfig) {
			rc.Verbs[1].FieldMapping = []FieldMappingEntry{{InPath: "name", InCustomResource: "spec.name", ResolverType: "dependentLookup"}}
		},
		"jq on the route": func(rc *ResourceConfig) {
			rc.Verbs[1].FieldMapping = []FieldMappingEntry{{InPath: "name", InCustomResource: "spec.name", ValueMappingType: "jq"}}
		},
		"nested source": func(rc *ResourceConfig) {
			rc.Verbs[1].FieldMapping = []FieldMappingEntry{{InPath: "name", InCustomResource: "spec.name.first"}}
		},
		"status source": func(rc *ResourceConfig) {
			rc.Verbs[1].FieldMapping = []FieldMappingEntry{{InPath: "name", InCustomResource: "status.id"}}
		},
		"two update verbs": func(rc *ResourceConfig) {
			rc.Verbs = append(rc.Verbs, Verb{Action: ActionUpdate, Method: "PUT", Path: "/things/{name}"})
		},
		// A route the edit does not break still finds the object: get by status id, plus the findby on name.
		"one route not addressed by the field": func(rc *ResourceConfig) {
			rc.Verbs = append(rc.Verbs, Verb{Action: ActionGet, Method: "GET", Path: "/things/by-id/{id}"})
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, updatedFieldWarnings(t, updatedFieldGen(nil, mutate)))
		})
	}
}

// A dispatch kind makes no create-versus-update decision, even when it also declares the verbs above.
func TestDispatchKindIsExcluded(t *testing.T) {
	assert.Empty(t, updatedFieldWarnings(t, updatedFieldGen(nil, func(rc *ResourceConfig) {
		rc.Verbs = append(rc.Verbs, Verb{Action: ActionDispatch, Method: "POST", Path: "/things"})
	})))
}

// A bodyless update changes nothing: it cannot be unreachable.
func TestBodylessUpdateIsExcluded(t *testing.T) {
	g := updatedFieldGen(nil, nil)
	g.docs = NewDocumentSet(updatedFieldDoc(nil))
	body, err := g.requestBodySchemaFor(ActionUpdate)
	require.NoError(t, err)
	require.Nil(t, body, "premise: the update declares no body")
	assert.Empty(t, updatedFieldWarnings(t, g))
}

// The update's OWN address is excluded: a full-replace PUT /things/{name} echoing name is the commonest
// shape and cannot be told from a rename statically; it is sent to the new value either way.
func TestUpdateAddressedByTheSameFieldIsExcluded(t *testing.T) {
	assert.Empty(t, updatedFieldWarnings(t, updatedFieldGen(nil, func(rc *ResourceConfig) {
		rc.Verbs[2] = Verb{Action: ActionUpdate, Method: "PUT", Path: "/things/{name}"}
	})))
}
