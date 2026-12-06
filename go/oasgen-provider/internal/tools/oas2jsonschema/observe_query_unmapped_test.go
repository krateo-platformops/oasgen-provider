package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1178: a correlation.observe is verb-like but not a declared verb, and the runtime builds its call
// with Action FindBy, so its query parameters are withheld exactly like a findby verb's. The render
// warning must inspect that operation too, with its own path and its own remedy.

const (
	observeDispatchPath = "/dispatches"
	observeRunsPath     = "/runs"
)

func observeDoc(params ...ParameterInfo) *mockOASDocument {
	runs := &mockOperation{
		Parameters: params,
		Responses: map[int]ResponseInfo{200: {Content: map[string]*Schema{
			"application/json": arr(obj(prop("name", scalar("string")))),
		}}},
	}
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		observeDispatchPath: {Ops: map[string]Operation{"post": &mockOperation{}}},
		observeRunsPath:     {Ops: map[string]Operation{"get": runs}},
		// A declared findby (when present) reads the same operation, so the two sources can be told apart
		// only by path, never by the parameter set.
		unmappedPath: {Ops: map[string]Operation{"get": runs}},
	}}
}

func dispatchWithObserve(queries ...StaticValue) Verb {
	return Verb{
		Action: ActionDispatch, Method: "POST", Path: observeDispatchPath,
		Correlation: &Correlation{
			FromSpec: "token", ObserveMethod: "GET", ObservePath: observeRunsPath,
			ObserveQueries: queries, EchoedAt: ".token",
		},
	}
}

func observeGen(doc *mockOASDocument, verbs ...Verb) *OASSchemaGenerator {
	return &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		resourceConfig:  &ResourceConfig{Identifiers: []string{"name"}, Verbs: verbs},
		docs:            NewDocumentSet(doc),
	}
}

const observePathStr = "spec.resource.verbsDescription[0].correlation.observe.queries"

// The only findby-action call is the observe: it warns, at the observe's own path.
func TestAnUnmappedObserveQueryParameterIsNamedAtTheObservePath(t *testing.T) {
	g := observeGen(observeDoc(qparam("state")), dispatchWithObserve())
	errs := g.warnFindByQueryParametersUnmapped()
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), `correlation.observe query parameter "state"`)
	assert.Contains(t, errs[0].Error(), "correlation.observe.queries")
	assert.NotContains(t, errs[0].Error(), "inQuery", "the observe has no fieldMapping, so the remedy must not offer one")
	code, _ := CodeOf(errs[0])
	assert.Equal(t, string(CodeFindByQueryParameterUnmapped), code)
	p, ok := PathOf(errs[0])
	require.True(t, ok)
	assert.Equal(t, observePathStr, p)
	assert.NotContains(t, p, "fieldMapping")
}

// The control arm: a declared findby verb and NO observe warns at the verb's path, unchanged.
func TestADeclaredFindByWithNoObserveStillWarnsAtTheVerbPath(t *testing.T) {
	g := unmappedGen(nil, findByWith(nil), observeDoc(qparam("state")))
	errs := g.warnFindByQueryParametersUnmapped()
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), `findby query parameter "state"`)
	p, _ := PathOf(errs[0])
	assert.Equal(t, "spec.resource.verbsDescription[1].fieldMapping", p)
}

// Four exclusions on an observe parameter. The fieldMapping one is inverted on purpose: the observe call
// carries no fieldMapping, so an inQuery mapping on the dispatch verb does NOT supply it and must not
// suppress (the mapping applies to the dispatch POST only).
func TestObserveExclusions(t *testing.T) {
	t.Run("static observe.queries", func(t *testing.T) {
		g := observeGen(observeDoc(qparam("state"), qparam("org")),
			dispatchWithObserve(StaticValue{Name: "state", Value: "open"}))
		errs := g.warnFindByQueryParametersUnmapped()
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0].Error(), `"org"`)
	})
	t.Run("excludedSpecFields", func(t *testing.T) {
		g := observeGen(observeDoc(qparam("state"), qparam("org")), dispatchWithObserve())
		g.resourceConfig.ExcludedSpecFields = []string{"state"}
		errs := g.warnFindByQueryParametersUnmapped()
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0].Error(), `"org"`)
	})
	t.Run("configurationFields", func(t *testing.T) {
		g := observeGen(observeDoc(qparam("state"), qparam("org")), dispatchWithObserve())
		g.resourceConfig.ConfigurationFields = []ConfigurationField{{FromOpenAPI: FromOpenAPI{Name: "state", In: "query"}}}
		errs := g.warnFindByQueryParametersUnmapped()
		require.Len(t, errs, 1, "the sibling parameter still warns, so an empty result is not a disabled traversal")
		assert.Contains(t, errs[0].Error(), `"org"`)
	})
	t.Run("inQuery mapping on the dispatch verb does NOT suppress", func(t *testing.T) {
		v := dispatchWithObserve()
		v.FieldMapping = []FieldMappingEntry{{InQuery: "state", InCustomResource: "spec.state"}}
		g := observeGen(observeDoc(qparam("state")), v)
		require.Len(t, g.warnFindByQueryParametersUnmapped(), 1)
	})
}

// Both sources, one unmapped parameter each: two warnings, two different paths.
func TestDeclaredFindByAndObserveWarnSeparately(t *testing.T) {
	g := observeGen(observeDoc(qparam("state")), dispatchWithObserve(),
		Verb{Action: ActionFindBy, Method: "GET", Path: unmappedPath})
	errs := g.warnFindByQueryParametersUnmapped()
	require.Len(t, errs, 2)
	paths := map[string]string{}
	for _, e := range errs {
		p, ok := PathOf(e)
		require.True(t, ok)
		paths[p] = e.Error()
	}
	require.Len(t, paths, 2, "the two warnings must have different paths")
	assert.Contains(t, paths[observePathStr], "correlation.observe query parameter")
	assert.Contains(t, paths["spec.resource.verbsDescription[1].fieldMapping"], "findby query parameter")
}

// Wiring: Generate carries the observe warning into GenerationWarnings.
func TestTheObserveWarningReachesGenerationWarnings(t *testing.T) {
	g := observeGen(observeDoc(qparam("state")), dispatchWithObserve())
	result, err := g.Generate()
	require.NoError(t, err)
	var found bool
	for _, w := range result.GenerationWarnings {
		if p, ok := PathOf(w); ok && p == observePathStr {
			found = true
		}
	}
	assert.True(t, found, "got %v", result.GenerationWarnings)
}
