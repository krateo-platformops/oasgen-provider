package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1184. The detector warns only when EVERY get/findby route is addressed by a status field the
// create response populates. These tests pin the positive arm and each exclusion, so that "warn on any
// status path" cannot pass them.

func pparam(name string) ParameterInfo {
	return ParameterInfo{Name: name, In: "path", Required: true, Schema: scalar("string")}
}

// statusDoc: POST /widgets (body: name), GET /widgets/{id}, GET /widgets/by/{ref} and GET /widgets (the
// collection, for findby).
func statusDoc() *mockOASDocument {
	item := obj(prop("id", scalar("string")), prop("name", scalar("string")), prop("ref", scalar("string")))
	read := func(p ...ParameterInfo) *mockOperation {
		return &mockOperation{Parameters: p, Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{"application/json": item}}}}
	}
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		"/widgets": {Ops: map[string]Operation{
			"post": &mockOperation{RequestBody: RequestBodyInfo{Content: map[string]*Schema{
				"application/json": obj(prop("name", scalar("string"))),
			}}},
			"get": &mockOperation{Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
				"application/json": arr(item),
			}}}},
		}},
		"/widgets/{id}":     {Ops: map[string]Operation{"get": read(pparam("id"))}},
		"/widgets/by/{ref}": {Ops: map[string]Operation{"get": read(pparam("ref"))}},
	}}
}

func statusGen(mutate func(*ResourceConfig)) *OASSchemaGenerator {
	rc := &ResourceConfig{
		Identifiers: []string{"id"},
		Verbs: []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/widgets"},
			{Action: ActionGet, Method: "GET", Path: "/widgets/{id}"},
		},
	}
	if mutate != nil {
		mutate(rc)
	}
	return &OASSchemaGenerator{generatorConfig: DefaultGeneratorConfig(), resourceConfig: rc, docs: NewDocumentSet(statusDoc())}
}

func observeStatusWarnings(t *testing.T, g *OASSchemaGenerator) []error {
	t.Helper()
	res, err := g.Generate()
	require.NoError(t, err)
	var out []error
	for _, w := range res.GenerationWarnings {
		if c, ok := CodeOf(w); ok && c == string(CodeObserveAddressedByCreatePopulatedStatus) {
			out = append(out, w)
		}
	}
	return out
}

// CONTROL 1 + wiring: a get addressed by {id}, id a create-populated status identifier, no spec property
// of that name, no findby. Fires through Generate, at the verb's path.
func TestObserveAddressedByCreatePopulatedStatusWarns(t *testing.T) {
	ws := observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) { rc.ExcludedSpecFields = []string{"id"} }))
	require.Len(t, ws, 1)
	p, _ := PathOf(ws[0])
	assert.Equal(t, "spec.resource.verbsDescription[1]", p)
	assert.Contains(t, ws[0].Error(), "status.id")
}

// The same by an explicit mapping rather than the same-name fill.
func TestExplicitInPathFromStatusWarns(t *testing.T) {
	ws := observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) {
		rc.Identifiers = []string{"name"}
		rc.AdditionalStatusFields = []string{"ref"}
		rc.Verbs[1] = Verb{Action: ActionGet, Method: "GET", Path: "/widgets/by/{ref}",
			FieldMapping: []FieldMappingEntry{{InPath: "ref", InCustomResource: "status.ref"}}}
	}))
	require.Len(t, ws, 1)
	assert.Contains(t, ws[0].Error(), "status.ref")
}

// CONTROL 3 (boundary): the parameter name is NOT a status field -> no warning. This is the arm that
// separates "create-populated" from "any status path".
func TestPathParameterNotCreatePopulatedDoesNotWarn(t *testing.T) {
	ws := observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) {
		rc.Identifiers = []string{"name"} // id is not a status field
	}))
	assert.Empty(t, ws)
}

// CONTROL 3b: id IS a status field but the generated spec carries a property id too, and spec wins the
// same-name fill (builder.go BuildCallConfig), so the status value is not shown to be needed.
func TestStatusFieldAlsoInSpecDoesNotWarn(t *testing.T) {
	g := statusGen(nil) // id not excluded: the required path parameter stays a spec property
	res, err := g.Generate()
	require.NoError(t, err)
	require.Contains(t, string(res.SpecSchema), `"id"`, "premise: the spec must carry id, or this arm proves nothing")
	assert.Empty(t, observeStatusWarnings(t, statusGen(nil)))
}

// A mapping sourced from spec, or carrying a resolver/jq, is not a status read.
func TestMappingNotFromStatusDoesNotWarn(t *testing.T) {
	for name, m := range map[string]FieldMappingEntry{
		"spec source": {InPath: "id", InCustomResource: "spec.id"},
		"jq":          {InPath: "id", InCustomResource: "status.id", ValueMappingType: "jq"},
		"resolver":    {InPath: "id", InCustomResource: "status.id", ResolverType: "dependentLookup"},
	} {
		t.Run(name, func(t *testing.T) {
			ws := observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) {
				rc.ExcludedSpecFields = []string{"id"}
				rc.Verbs[1].FieldMapping = []FieldMappingEntry{m}
			}))
			assert.Empty(t, ws)
		})
	}
}

// CONTROL 4 (recovery path): a spec-addressed findby makes the kind recoverable even though get is
// status-addressed. A findby whose own parameter is status-bound is NOT one.
func TestSpecAddressedFindByIsTheRecoveryPath(t *testing.T) {
	withFindBy := func(fm ...FieldMappingEntry) func(*ResourceConfig) {
		return func(rc *ResourceConfig) {
			rc.ExcludedSpecFields = []string{"id"}
			rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets", FieldMapping: fm})
		}
	}
	t.Run("spec-addressed findby: no warning", func(t *testing.T) {
		assert.Empty(t, observeStatusWarnings(t, statusGen(withFindBy())))
	})
	t.Run("control: same get alone still warns", func(t *testing.T) {
		require.Len(t, observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) { rc.ExcludedSpecFields = []string{"id"} })), 1)
	})
	t.Run("findby filtered by a status field is not a recovery path", func(t *testing.T) {
		ws := observeStatusWarnings(t, statusGen(withFindBy(FieldMappingEntry{InQuery: "id", InCustomResource: "status.id"})))
		assert.Len(t, ws, 1)
	})
	t.Run("findby whose path parameter is status-bound is not a recovery path", func(t *testing.T) {
		ws := observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) {
			rc.ExcludedSpecFields = []string{"id"}
			rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets/{id}"})
		}))
		assert.Len(t, ws, 1)
	})
}

// A get QUERY parameter sourced from status is a filter, not an address: excluded.
func TestGetQueryFromStatusIsExcluded(t *testing.T) {
	ws := observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) {
		rc.Identifiers = []string{"name"}
		rc.Verbs[1] = Verb{Action: ActionGet, Method: "GET", Path: "/widgets/by/{ref}",
			FieldMapping: []FieldMappingEntry{
				{InPath: "ref", InCustomResource: "spec.ref"},
				{InQuery: "id", InCustomResource: "status.name"},
			}}
	}))
	assert.Empty(t, ws)
}

// The warning tells the author the findby recovery path has a precondition: its key must identify the
// object uniquely at the vendor, or the findby may adopt a different object.
func TestObserveStatusWarningStatesFindByUniquenessPrecondition(t *testing.T) {
	ws := observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) { rc.ExcludedSpecFields = []string{"id"} }))
	require.Len(t, ws, 1)
	assert.Contains(t, ws[0].Error(), "UNIQUELY")
	assert.Contains(t, ws[0].Error(), "may match a different object")
}

// No create verb: nothing populates status from a create.
func TestNoCreateVerbDoesNotWarn(t *testing.T) {
	ws := observeStatusWarnings(t, statusGen(func(rc *ResourceConfig) {
		rc.ExcludedSpecFields = []string{"id"}
		rc.Verbs = rc.Verbs[1:]
	}))
	assert.Empty(t, ws)
}
