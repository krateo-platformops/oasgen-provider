package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const unmappedPath = "/widgets"

func qparam(name string) ParameterInfo {
	return ParameterInfo{Name: name, In: "query", Schema: scalar("string")}
}

// unmappedDoc: GET /widgets declares the given parameters and returns a collection.
func unmappedDoc(params ...ParameterInfo) *mockOASDocument {
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		unmappedPath: {Ops: map[string]Operation{
			"post": &mockOperation{RequestBody: RequestBodyInfo{Content: map[string]*Schema{
				"application/json": obj(prop("name", scalar("string"))),
			}}},
			"get": &mockOperation{
				Parameters: params,
				Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
					"application/json": arr(obj(prop("name", scalar("string")))),
				}}},
			},
		}},
	}}
}

func unmappedGen(excluded []string, findBy Verb, doc *mockOASDocument) *OASSchemaGenerator {
	return &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		resourceConfig: &ResourceConfig{
			Identifiers:        []string{"name"},
			ExcludedSpecFields: excluded,
			Verbs:              []Verb{{Action: ActionCreate, Method: "POST", Path: unmappedPath}, findBy},
		},
		docs: NewDocumentSet(doc),
	}
}

func findByWith(mutate func(*Verb)) Verb {
	v := Verb{Action: ActionFindBy, Method: "GET", Path: unmappedPath}
	if mutate != nil {
		mutate(&v)
	}
	return v
}

func unmappedNames(t *testing.T, errs []error) []string {
	t.Helper()
	var names []string
	for _, e := range errs {
		code, ok := CodeOf(e)
		require.True(t, ok)
		assert.Equal(t, string(CodeFindByQueryParameterUnmapped), code)
		names = append(names, e.Error())
	}
	return names
}

// The positive arm, and the message: it names the parameter and says what changed.
func TestAnUnmappedFindByQueryParameterIsNamed(t *testing.T) {
	g := unmappedGen(nil, findByWith(nil), unmappedDoc(qparam("sort"), qparam("org")))
	errs := g.warnFindByQueryParametersUnmapped()
	require.Len(t, errs, 2, "each unmapped parameter gets its own warning")
	msgs := unmappedNames(t, errs)
	assert.Contains(t, msgs[0], `"sort"`)
	assert.Contains(t, msgs[1], `"org"`)
	for _, m := range msgs {
		assert.Contains(t, m, "no explicit mapping")
		assert.Contains(t, m, "Before this version it was filled from a spec or status field of the same name")
		assert.Contains(t, m, "sent without it")
		assert.Contains(t, m, "inQuery")
	}
	p, ok := PathOf(errs[0])
	require.True(t, ok)
	assert.Equal(t, "spec.resource.verbsDescription[1].fieldMapping", p)
}

// The remedy names its precondition: the mapping must be sourced from the parameter's OWN field, because a
// mapping sourced from a different field removes the parameter's property from the generated spec.
func TestTheRemedyNamesSelfSourcing(t *testing.T) {
	g := unmappedGen(nil, findByWith(nil), unmappedDoc(qparam("sort")))
	errs := g.warnFindByQueryParametersUnmapped()
	require.Len(t, errs, 1)
	m := errs[0].Error()
	assert.Contains(t, m, "sourced from the parameter's own field (inCustomResource: spec.sort)")
	assert.Contains(t, m, "DIFFERENT field removes the parameter's own property from the generated spec")
	assert.Contains(t, m, "a strict client is refused")
	assert.Contains(t, m, "Leave it out if the vendor can change that property",
		"the second clause must survive")
}

// Exclusion 1: an explicit mapping is the fixed state. Includes the escaped binding spelling.
func TestAMappedFindByQueryParameterIsNotWarned(t *testing.T) {
	for _, tc := range []struct{ name, inQuery string }{{"plain", "sort"}, {"escaped", `["sort"]`}} {
		t.Run(tc.name, func(t *testing.T) {
			v := findByWith(func(v *Verb) {
				v.FieldMapping = []FieldMappingEntry{{InQuery: tc.inQuery, InCustomResource: "spec.order"}}
			})
			errs := unmappedGen(nil, v, unmappedDoc(qparam("sort"), qparam("org"))).warnFindByQueryParametersUnmapped()
			require.Len(t, errs, 1, "only the parameter with no mapping is warned")
			assert.Contains(t, errs[0].Error(), `"org"`)
		})
	}
}

// A mapping on ANOTHER verb does nothing for findby, so the warning stays. This is the arm that fails a
// resource-wide "any mapping anywhere" suppression.
func TestAMappingOnAnotherVerbDoesNotSuppress(t *testing.T) {
	g := unmappedGen(nil, findByWith(nil), unmappedDoc(qparam("sort")))
	g.resourceConfig.Verbs = append(g.resourceConfig.Verbs, Verb{
		Action: ActionUpdate, Method: "PUT", Path: unmappedPath,
		FieldMapping: []FieldMappingEntry{{InQuery: "sort", InCustomResource: "spec.order"}},
	})
	require.Len(t, g.warnFindByQueryParametersUnmapped(), 1)
}

// Exclusion 2: excludedSpecFields. There is no spec field of that name, so nothing was ever auto-filled.
func TestAnExcludedSpecFieldQueryParameterIsNotWarned(t *testing.T) {
	g := unmappedGen([]string{"sort"}, findByWith(nil), unmappedDoc(qparam("sort"), qparam("org")))
	errs := g.warnFindByQueryParametersUnmapped()
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), `"org"`)
}

// Exclusion 3: a static queries entry goes through a separate path the change did not touch.
func TestAStaticQueryParameterIsNotWarned(t *testing.T) {
	v := findByWith(func(v *Verb) { v.StaticQueries = []StaticValue{{Name: "sort", Value: "asc"}} })
	errs := unmappedGen(nil, v, unmappedDoc(qparam("sort"), qparam("org"))).warnFindByQueryParametersUnmapped()
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), `"org"`)
}

// A configurationFields entry feeds the same query map, so it is not withheld either.
func TestAConfigurationFieldQueryParameterIsNotWarned(t *testing.T) {
	g := unmappedGen(nil, findByWith(nil), unmappedDoc(qparam("sort")))
	g.resourceConfig.ConfigurationFields = []ConfigurationField{{FromOpenAPI: FromOpenAPI{Name: "sort", In: "query"}}}
	assert.Empty(t, g.warnFindByQueryParametersUnmapped())
}

// Scope: only findby, only query.
func TestOnlyFindByQueryParametersAreConsidered(t *testing.T) {
	doc := unmappedDoc(
		ParameterInfo{Name: "id", In: "path", Required: true, Schema: scalar("string")},
		ParameterInfo{Name: "X-Trace", In: "header", Schema: scalar("string")},
	)
	assert.Empty(t, unmappedGen(nil, findByWith(nil), doc).warnFindByQueryParametersUnmapped())

	// The same query parameter on a get verb (not findby) keeps its auto-fill and is not reported.
	g := unmappedGen(nil, Verb{Action: ActionGet, Method: "GET", Path: unmappedPath}, unmappedDoc(qparam("sort")))
	assert.Empty(t, g.warnFindByQueryParametersUnmapped())
}

// Wiring: Generate must carry the warning into GenerationWarnings, with its code.
func TestTheUnmappedWarningReachesGenerationWarnings(t *testing.T) {
	g := unmappedGen(nil, findByWith(nil), unmappedDoc(qparam("sort")))
	result, err := g.Generate()
	require.NoError(t, err)
	var found bool
	for _, w := range result.GenerationWarnings {
		if c, ok := CodeOf(w); ok && c == string(CodeFindByQueryParameterUnmapped) {
			found = true
			assert.Contains(t, w.Error(), `"sort"`)
		}
	}
	assert.True(t, found, "got %v", result.GenerationWarnings)
}
