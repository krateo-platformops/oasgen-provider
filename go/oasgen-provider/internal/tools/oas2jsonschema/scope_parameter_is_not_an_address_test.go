package oas2jsonschema

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1286. ObserveAddressedWithoutRecoveryRoute fired on a kind whose `get` takes its identity from
// `status` -- the shape its own doc promises is exempt -- because the get's path also carries scope
// segments (an organization, a project) that happen to exist as spec properties. Condition 2 credited a
// route as spec-addressed on ANY spec-resolving binding, so one scope parameter carrying no identity kept
// such kinds in scope, and nothing a rename could touch was ever involved.
//
// The fixture is the consumer shape that reported it, not an invention: a findby on two query parameters
// bound to a NESTED spec field, a get whose {id} comes from status, and a wrapped update body that carries
// the findby's key. A fleet of 25 RestDefinitions measured nine such kinds, each going from 1 warning to 0
// when {organization}/{project} were rebound to a status source.

const checksCollection = "/{organization}/{project}/_apis/pipelines/checks/configurations"
const checksSingle = checksCollection + "/{id}"

// resourceRef is the nested spec object the findby addresses by: spec.resource.{id,type}.
func resourceRef() Property {
	return prop("resource", obj(prop("id", scalar("string")), prop("type", scalar("string"))))
}

// checksDoc builds POST/GET on the collection and GET/PUT on the single route. Every route carries the two
// scope path parameters, which is the point: they become spec properties by the same-name auto-fill.
func checksDoc() *mockOASDocument {
	item := obj(prop("id", scalar("string")), resourceRef())
	ok := map[int]ResponseInfo{200: {Content: map[string]*Schema{"application/json": item}}}
	scope := []ParameterInfo{pparam("organization"), pparam("project")}
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		checksCollection: {Ops: map[string]Operation{
			"post": &mockOperation{
				Parameters:  scope,
				RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": obj(resourceRef())}},
				Responses:   ok,
			},
			"get": &mockOperation{
				Parameters: append(append([]ParameterInfo{}, scope...), qparam("resourceType"), qparam("resourceId")),
				Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
					"application/json": arr(item),
				}}},
			},
		}},
		checksSingle: {Ops: map[string]Operation{
			"get": &mockOperation{Parameters: append(append([]ParameterInfo{}, scope...), pparam("id")), Responses: ok},
			"put": &mockOperation{
				Parameters: append(append([]ParameterInfo{}, scope...), pparam("id")),
				// The update carries the findby's key, which is what makes the kind a candidate at all.
				RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": obj(resourceRef())}},
				Responses:   ok,
			},
		}},
	}}
}

// checksGen: findby on spec.resource.{type,id}, update carrying both, and a get whose {id} source is given
// per test -- the ONE variable between the subject and its positive control.
//
// Identifiers is resource.id, a field the update body CARRIES, so the findby is deliberately not a recovery
// route (issue 1219's positive-identity clause). Without that the kind would be silent on condition 4 and
// the subject below would pass for a reason that has nothing to do with this issue.
func checksGen(getIDSource string) *OASSchemaGenerator {
	findby := []FieldMappingEntry{
		{InQuery: "resourceType", InCustomResource: "spec.resource.type"},
		{InQuery: "resourceId", InCustomResource: "spec.resource.id"},
	}
	rc := &ResourceConfig{
		Identifiers: []string{"resource.id"},
		Verbs: []Verb{
			{Action: ActionCreate, Method: "POST", Path: checksCollection},
			{Action: ActionFindBy, Method: "GET", Path: checksCollection, FieldMapping: findby},
			{Action: ActionGet, Method: "GET", Path: checksSingle,
				FieldMapping: []FieldMappingEntry{{InPath: "id", InCustomResource: getIDSource}}},
			{Action: ActionUpdate, Method: "PUT", Path: checksSingle,
				FieldMapping: []FieldMappingEntry{{InPath: "id", InCustomResource: "status.id"}}},
		},
	}
	return &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		resourceConfig:  rc,
		docs:            NewDocumentSet(checksDoc()),
	}
}

// INSTRUMENT CHECK, and it has to come first. If the generated spec did NOT have `organization` and
// `project`, the subject below would be silent no matter what this detector does -- specFieldPath would
// resolve those bindings to nothing and the route would fail condition 2 on its own. Then the subject would
// pass before the fix as well, and prove nothing. This asserts the fixture really does reproduce the
// precondition the issue describes.
func TestTheScopeParametersAreSpecPropertiesInThisFixture(t *testing.T) {
	res, err := checksGen("status.id").Generate()
	require.NoError(t, err)
	var parsed struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(res.SpecSchema, &parsed))
	assert.Contains(t, parsed.Properties, "organization",
		"the auto-fill precondition: without this property the subject is silent for an unrelated reason")
	assert.Contains(t, parsed.Properties, "project")
}

// SUBJECT. The get's identity comes from status.id, so an edit to spec.resource.id cannot cost us the
// object: the get still finds it. That route is the recovery route the doc promises, and the kind must be
// silent -- the scope parameters it shares with every other route carry no identity.
func TestAGetAddressedByStatusIsStillARecoveryRouteWhenItsPathCarriesScope(t *testing.T) {
	assert.Empty(t, recoveryWarnings(t, checksGen("status.id")))
}

// CONTROL 1, one variable from the subject: the get's {id} bound to the spec field the update body carries.
// The kind is still REPORTED -- by the issue 1183 sibling, which owns the shape where the update's own
// address is not what breaks, and this detector then defers by its one-report-per-definition rule. So the
// subject's silence is specific to the status-addressed get, not a shape this package drops on the floor.
//
// MEASURED, and it is why the first version of this control asserted the wrong code: with the get bound to
// spec.resource.id every observe route is broken by the edit, which is exactly 1183's quantifier, so 1183
// claims it and 1192 returns nil. A control asserting 1192 here fails for a reason that has nothing to do
// with issue 1286.
func TestTheSameKindIsReportedByTheSiblingDetectorWhenTheGetIsAddressedBySpec(t *testing.T) {
	g := checksGen("spec.resource.id")
	assert.Len(t, warningsWithCode(t, g, CodeObserveAddressedByUpdatedField), 1,
		"the 1183 detector owns this shape")
	assert.Empty(t, recoveryWarnings(t, g),
		"and this detector defers to it: one report per definition")
}

// CONTROL 2, the positive control for THIS code on THIS fixture family. The update addresses itself by the
// same field its body carries, which is the half issue 1183 deliberately excludes (a rename and a working
// full replace are statically identical there), so 1183 goes silent and the recovery-route question is the
// live one. Every observe route reads a carried field and the findby cannot recognise the object by a key no
// update changes, so the warning is correct and must fire -- before this change and after it.
func TestThisFixtureStillWarnsWhenTheUpdateAddressesItselfByTheCarriedField(t *testing.T) {
	g := checksGen("spec.resource.id")
	g.resourceConfig.Verbs[3].FieldMapping = []FieldMappingEntry{
		{InPath: "id", InCustomResource: "spec.resource.id"},
	}
	assert.Len(t, recoveryWarnings(t, g), 1)
}
