package oas2jsonschema

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1261. A kind whose observe is addressed by a NESTED spec field that a WRAPPED update body also
// carries was invisible to every detector in the package, on two independently sufficient counts: the
// address resolver rejected any nested source, and the body walk recorded depth-1 names only. These tests
// pin both halves, the resolution that was chosen over two others, and each condition that keeps the
// check quiet -- so that "any kind with a nested address" cannot pass them.
//
// The fixture mirrors a real shape rather than inventing one: a wrapped PUT body, a path parameter and a
// body property in different spellings (volume_id vs volumeId), and an identifier that is a nested path.
// Those three are what made the shape invisible, so a flat same-spelling fixture would pass against a
// check blind to the only kind this exists for.

// nestedAddressDoc builds POST/GET/PUT over /things/{scope_id}/parts[/{part_id}]. The PUT body is given
// per test so each condition can be moved on its own; the CREATE body fixes what the generated spec has.
func nestedAddressDoc(createBody, putBody, item *Schema) *mockOASDocument {
	if item == nil {
		item = obj(prop("part", obj(prop("partId", scalar("string")), prop("device", scalar("string")))))
	}
	ok := map[int]ResponseInfo{200: {Content: map[string]*Schema{"application/json": item}}}
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		"/things/{scope_id}/parts": {Ops: map[string]Operation{
			"post": &mockOperation{
				Parameters:  []ParameterInfo{pparam("scope_id")},
				RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": createBody}},
				Responses:   ok,
			},
			// A collection route, so a findby can be added by the tests that need a second route.
			"get": &mockOperation{
				Parameters: []ParameterInfo{pparam("scope_id"), qparam("name")},
				Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
					"application/json": arr(item),
				}}},
			},
		}},
		"/things/{scope_id}/parts/{part_id}": {Ops: map[string]Operation{
			"get": &mockOperation{
				Parameters: []ParameterInfo{pparam("scope_id"), pparam("part_id")},
				Responses:  ok,
			},
			"put": &mockOperation{
				Parameters:  []ParameterInfo{pparam("scope_id"), pparam("part_id")},
				RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": putBody}},
				Responses:   ok,
			},
		}},
	}}
}

// wrappedBody is the shape the fixture is about: the addressed field sits one level BELOW a wrapper, and
// is spelled differently from the path parameter that binds it (partId vs part_id).
func wrappedBody(leaves ...Property) *Schema { return obj(prop("part", obj(leaves...))) }

func partID() Property { return prop("partId", scalar("string")) }
func device() Property { return prop("device", scalar("string")) }

// nestedAddressGen: observe = GET .../parts/{part_id} with part_id bound to the NESTED spec.part.partId;
// update = PUT on the same path with the same binding. The create body decides the spec.
func nestedAddressGen(putBody *Schema, mutate func(*ResourceConfig)) *OASSchemaGenerator {
	nested := []FieldMappingEntry{{InPath: "part_id", InCustomResource: "spec.part.partId"}}
	rc := &ResourceConfig{
		Identifiers: []string{"part.partId"},
		Verbs: []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/things/{scope_id}/parts"},
			{Action: ActionGet, Method: "GET", Path: "/things/{scope_id}/parts/{part_id}", FieldMapping: nested},
			{Action: ActionUpdate, Method: "PUT", Path: "/things/{scope_id}/parts/{part_id}", FieldMapping: nested},
		},
	}
	if mutate != nil {
		mutate(rc)
	}
	return &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		resourceConfig:  rc,
		docs:            NewDocumentSet(nestedAddressDoc(wrappedBody(partID(), device()), putBody, nil)),
	}
}

// SUBJECT. The kind the issue exists for: every observe route is addressed by spec.part.partId, and the
// update's own wrapped body carries exactly that leaf. Before issue 1261 this produced NO warning of any
// kind; the regression this guards is a silent return to that.
func TestANestedAddressCarriedByAWrappedUpdateBodyWarns(t *testing.T) {
	g := nestedAddressGen(wrappedBody(partID(), device()), nil)
	ws := warningsWithCode(t, g, CodeObserveAddressedWithoutRecoveryRoute)
	require.Len(t, ws, 1, "the nested address is carried by the wrapped body: this must be reported")
	assert.Contains(t, ws[0].Error(), "spec.part.partId",
		"the message must name the FULL path, not the wrapper it sits under")
	assert.NotContains(t, ws[0].Error(), "spec.part,",
		"naming the wrapper alone would point the author at the wrong field")
}

// CARRIAGE IS LOAD-BEARING. The same wrapped body, same nested address, but the body no longer carries
// the addressed leaf -- only its sibling. Without this the check would be "any kind with a nested
// address", which is most of them.
func TestANestedAddressTheUpdateBodyDoesNotCarryIsSilent(t *testing.T) {
	g := nestedAddressGen(wrappedBody(device()), nil)
	assert.Empty(t, warningsWithCode(t, g, CodeObserveAddressedWithoutRecoveryRoute))
	assert.Empty(t, warningsWithCode(t, g, CodeObserveAddressedByUpdatedField))
}

// THE RESOLUTION, pinned. This is the case that chose FULL PATH over the status sibling's first segment.
// The body wraps and changes a DIFFERENT leaf: resolved to its first segment the address reads "part",
// which the body does carry, so a first-segment implementation warns here -- on the commonest body shape
// there is. The full path does not, because changing part.device does not relocate part.partId.
//
// It is the same fixture as the silence test above by construction; what it adds is the STATEMENT of why
// that silence is required, so a later switch to first-segment resolution fails with a reason attached.
func TestAWrappedBodyChangingASiblingLeafDoesNotWarn(t *testing.T) {
	g := nestedAddressGen(wrappedBody(device()), nil)
	ws := warningsWithCode(t, g, CodeObserveAddressedWithoutRecoveryRoute)
	assert.Empty(t, ws, "first-segment resolution would match the wrapper \"part\" and warn; "+
		"the address is part.partId and the body changes part.device, which does not move it")

	// CONTROL for this control: the only difference that may make it speak is the addressed leaf being
	// present. If this did not warn, the test above would be passing for the wrong reason.
	ws2 := warningsWithCode(t, nestedAddressGen(wrappedBody(partID(), device()), nil),
		CodeObserveAddressedWithoutRecoveryRoute)
	require.Len(t, ws2, 1, "CONTROL: adding the addressed leaf back to the same body must warn")
}

// EVERY ROUTE, pinned. A second observe route addressed by a key no update carries is a route back to the
// object, and the kind stays silent. This is the condition the issue identified as separating the shape
// from an ordinary full-replace PUT.
func TestASecondObserveRouteOnAStableKeyIsSilent(t *testing.T) {
	// The findby must be able to RECOGNISE the object in its response, so the identifier it claims has to
	// be a field the response carries and the update body does not (issue 1219). A fixture that declares
	// an identifier the response lacks is Indeterminate, no recovery route is credited, and the test would
	// pass or fail for a reason that has nothing to do with the nested address.
	withName := obj(prop("name", scalar("string")),
		prop("part", obj(partID(), device())))
	g := nestedAddressGen(wrappedBody(partID(), device()), func(rc *ResourceConfig) {
		rc.Identifiers = []string{"name"}
		rc.Verbs = append(rc.Verbs, Verb{
			Action: ActionFindBy, Method: "GET", Path: "/things/{scope_id}/parts",
			FieldMapping: []FieldMappingEntry{{InQuery: "name", InCustomResource: "spec.name"}},
		})
	})
	g.docs = NewDocumentSet(nestedAddressDoc(withName, wrappedBody(partID(), device()), withName))
	assert.Empty(t, warningsWithCode(t, g, CodeObserveAddressedWithoutRecoveryRoute),
		"a findby on spec.name -- a key no update body carries, and one its response carries so the "+
			"object can be recognised -- is the route back: the kind keeps a recovery path")

	// CONTROL: the same kind with that findby removed must warn, or the silence above is not the findby's
	// doing. Without this the test passes on any fixture that happens to be quiet.
	gNoFind := nestedAddressGen(wrappedBody(partID(), device()), func(rc *ResourceConfig) {
		rc.Identifiers = []string{"name"}
	})
	gNoFind.docs = NewDocumentSet(nestedAddressDoc(withName, wrappedBody(partID(), device()), withName))
	require.Len(t, warningsWithCode(t, gNoFind, CodeObserveAddressedWithoutRecoveryRoute), 1,
		"CONTROL: with no findby there is no route back, so the same kind must warn")
}

// THE PREFIX PARTITION, pinned. A status-sourced address cannot be relocated by any edit a user can make,
// so it belongs to the create-populated-status detector and not to this family -- and that stays true now
// that the path is resolved whole. Without this the nested resolution would pull in every kind whose
// identity the vendor assigns, which is the common shape and cannot exhibit the defect at all.
func TestANestedStatusSourcedAddressIsSilent(t *testing.T) {
	g := nestedAddressGen(wrappedBody(partID(), device()), func(rc *ResourceConfig) {
		fromStatus := []FieldMappingEntry{{InPath: "part_id", InCustomResource: "status.part.partId"}}
		rc.Verbs[1].FieldMapping = fromStatus
		rc.Verbs[2].FieldMapping = fromStatus
	})
	assert.Empty(t, warningsWithCode(t, g, CodeObserveAddressedWithoutRecoveryRoute))
}

// An indexed path stays excluded: whether an edit to one element is an edit the body carries is a
// question nothing in this family answers, and resolving it to a path would assert that it does.
func TestAnIndexedAddressSourceIsNotResolved(t *testing.T) {
	specProps := map[string]bool{"part": true}
	assert.Equal(t, "", specFieldPath(
		observeBinding{Param: "part_id", In: "path", Source: "spec.part[0].partId"}, specProps))
	// CONTROL: the same source without the index resolves, so the empty above is the index and not the
	// walk failing.
	assert.Equal(t, "part.partId", specFieldPath(
		observeBinding{Param: "part_id", In: "path", Source: "spec.part.partId"}, specProps))
}

// specFieldPath tests membership on the FIRST segment, because specProps is parsed from the spec schema's
// top level only -- but returns the whole path. Both halves need pinning: returning the first segment
// would be the resolution this package deliberately did not choose.
func TestSpecFieldPathChecksTheFirstSegmentAndReturnsTheWholePath(t *testing.T) {
	b := observeBinding{Param: "part_id", In: "path", Source: "spec.part.partId"}
	assert.Equal(t, "part.partId", specFieldPath(b, map[string]bool{"part": true}))
	assert.Equal(t, "", specFieldPath(b, map[string]bool{"other": true}),
		"a path whose first segment the spec does not have names no field")
	// A resolver or jq entry reads nothing we can name, at any depth.
	assert.Equal(t, "", specFieldPath(observeBinding{
		Param: "part_id", In: "path", Source: "spec.part.partId", Unknown: true}, map[string]bool{"part": true}))
}

// The body walk, directly: the leaf the address reads is what the old depth-1 walk could not see, and
// that difference is the whole of the body-side half of this issue.
func TestBodyPropertyPathsRecordsLeavesTheNameWalkCannot(t *testing.T) {
	body := wrappedBody(partID(), device())
	keys := func(m map[string]bool) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	assert.Equal(t, []string{"part"}, keys(bodyPropertyNames(body)),
		"premise: the depth-1 walk sees only the wrapper")
	assert.Equal(t, []string{"part", "part.device", "part.partId"}, keys(bodyPropertyPaths(body)))
	assert.False(t, bodyPropertyNames(body)["part.partId"], "the OLD carriage test misses the address")
	assert.True(t, bodyPropertyPaths(body)["part.partId"], "the NEW carriage test finds it")
}

// allOf is flattened at the CURRENT level (the generated spec flattens it the same way), while a property
// descends one. Getting this backwards would invent a level that does not exist in the request.
func TestBodyPropertyPathsFlattensAllOfAtTheSameLevel(t *testing.T) {
	body := &Schema{AllOf: []*Schema{
		obj(prop("part", obj(partID()))),
		obj(device()),
	}}
	paths := bodyPropertyPaths(body)
	assert.True(t, paths["part.partId"], "a property under an allOf member keeps the member's prefix")
	assert.True(t, paths["device"], "an allOf member's own property stays at the top level")
	assert.False(t, paths["allOf"], "the keyword is not a path segment")
}

// Array items are NOT descended into, matching specFieldPath's exclusion of indexed paths: a path through
// an array can never be matched, so walking one could only add paths nothing compares against.
func TestBodyPropertyPathsDoesNotDescendIntoArrayItems(t *testing.T) {
	body := obj(prop("parts", arr(obj(partID()))))
	paths := bodyPropertyPaths(body)
	assert.True(t, paths["parts"])
	assert.False(t, paths["parts.partId"], "an array element's property is not a path this family matches")
}
