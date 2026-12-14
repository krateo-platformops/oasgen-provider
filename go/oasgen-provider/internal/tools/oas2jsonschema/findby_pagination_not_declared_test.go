package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pagedPath = "/things"

func pathParam(name string) ParameterInfo {
	return ParameterInfo{Name: name, In: "path", Schema: scalar("string")}
}

// pagedDoc: GET /things declares the given parameters and returns a collection; POST /things creates.
func pagedDoc(params ...ParameterInfo) *mockOASDocument {
	return &mockOASDocument{Paths: map[string]*mockPathItem{
		pagedPath: {Ops: map[string]Operation{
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

func pagedGen(findBy Verb, doc *mockOASDocument, lookupIsComplete bool) *OASSchemaGenerator {
	return &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		resourceConfig: &ResourceConfig{
			Identifiers:      []string{"name"},
			LookupIsComplete: lookupIsComplete,
			Verbs:            []Verb{{Action: ActionCreate, Method: "POST", Path: pagedPath}, findBy},
		},
		docs: NewDocumentSet(doc),
	}
}

func pagedFindBy(hasPagination bool) Verb {
	return Verb{Action: ActionFindBy, Method: "GET", Path: pagedPath, HasPagination: hasPagination}
}

// The positive arm: the warning fires, carries its code and path, names every pagination parameter it
// matched, and names the family so the author knows which block to declare.
func TestAFindByWithNoPaginationOnAPagedOperationIsReported(t *testing.T) {
	g := pagedGen(pagedFindBy(false), pagedDoc(qparam("offset"), qparam("limit")), false)
	errs := g.warnFindByPaginationNotDeclared()
	require.Len(t, errs, 1, "one warning per findby verb, not one per parameter")

	code, ok := CodeOf(errs[0])
	require.True(t, ok)
	assert.Equal(t, string(CodeFindByPaginationNotDeclared), code)
	path, ok := PathOf(errs[0])
	require.True(t, ok)
	assert.Equal(t, "spec.resource.verbsDescription[1]", path)

	msg := errs[0].Error()
	assert.Contains(t, msg, "offset, limit", "both matched parameters are named, in declaration order")
	assert.Contains(t, msg, "offset + limit", "the family tells the author which block to declare")
	assert.Contains(t, msg, "EXACTLY ONE PAGE")
	assert.Contains(t, msg, "DUPLICATE")
	assert.Contains(t, msg, "lookupIsComplete", "the alternative remedy is offered")
}

// NEGATIVE CONTROL 1 -- the author declared a block. Same document, so the only thing that changed is
// the declaration: without this the positive arm cannot distinguish a working detector from one that
// fires on every findby it sees.
func TestADeclaredPaginationBlockSilencesTheWarning(t *testing.T) {
	g := pagedGen(pagedFindBy(true), pagedDoc(qparam("offset"), qparam("limit")), false)
	assert.Empty(t, g.warnFindByPaginationNotDeclared())
}

// NEGATIVE CONTROL 2 -- a findby with no pagination block whose operation declares no pagination-shaped
// parameter. Proves the VOCABULARY is what fires, not the missing block alone.
func TestAFindByWithNoPaginationAndNoPagedParametersIsSilent(t *testing.T) {
	g := pagedGen(pagedFindBy(false), pagedDoc(qparam("sort"), qparam("org")), false)
	assert.Empty(t, g.warnFindByPaginationNotDeclared())
}

// The token family, which is the arm a consumer fleet confirmed: four of its paginated kinds are
// continuation-token based, so a check that recognised only offset+limit would report a false zero on
// exactly the kinds that are already correct.
func TestTheContinuationTokenFamilyIsRecognised(t *testing.T) {
	g := pagedGen(pagedFindBy(false), pagedDoc(qparam("continuationToken")), false)
	errs := g.warnFindByPaginationNotDeclared()
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "cursor or continuation token")
}

// One parameter wearing four conventions is one parameter. $top is OData, page_size is snake, page-size
// is kebab, pageSize is camel.
func TestSpellingConventionsNormaliseToOneKey(t *testing.T) {
	for _, name := range []string{"$top", "page_size", "page-size", "pageSize", "PageNumber", "MaxResults"} {
		t.Run(name, func(t *testing.T) {
			g := pagedGen(pagedFindBy(false), pagedDoc(qparam(name)), false)
			errs := g.warnFindByPaginationNotDeclared()
			require.Len(t, errs, 1, "%q must be recognised as pagination-shaped", name)
			assert.Contains(t, errs[0].Error(), name, "the warning names the parameter as the document spells it")
		})
	}
}

// The deliberate exclusions, pinned so that widening the vocabulary is a conscious edit to this list and
// not a side effect. Each of these is overwhelmingly something else on a real API.
func TestAmbiguousParameterNamesAreNotClaimed(t *testing.T) {
	for _, name := range []string{"size", "count", "max", "after", "before", "p", "n", "state"} {
		t.Run(name, func(t *testing.T) {
			g := pagedGen(pagedFindBy(false), pagedDoc(qparam(name)), false)
			assert.Empty(t, g.warnFindByPaginationNotDeclared(), "%q must not be read as pagination", name)
		})
	}
}

// Query only. A path parameter named offset is part of the resource's address, not a window into a
// collection -- and the same name in the other location must prove the check reads `in`.
func TestAPathParameterNamedOffsetIsNotPagination(t *testing.T) {
	g := pagedGen(pagedFindBy(false), pagedDoc(pathParam("offset"), pathParam("limit")), false)
	assert.Empty(t, g.warnFindByPaginationNotDeclared())
}

// Scope: the findby. A get addresses one object, so a paged collection is not what it reads.
func TestANonFindByVerbIsNotReported(t *testing.T) {
	g := pagedGen(Verb{Action: ActionGet, Method: "GET", Path: pagedPath}, pagedDoc(qparam("offset")), false)
	assert.Empty(t, g.warnFindByPaginationNotDeclared())
}

// lookupIsComplete asserts the vendor returns every candidate in one call. An operation declaring offset
// and limit is the vendor saying it need not. The assertion is CONTRADICTED, not exempted -- a silent
// exemption would turn the one load-bearing assertion in this area into a way to switch the check off.
func TestLookupIsCompleteIsContradictedRatherThanExempting(t *testing.T) {
	with := pagedGen(pagedFindBy(false), pagedDoc(qparam("offset")), true)
	errsWith := with.warnFindByPaginationNotDeclared()
	require.Len(t, errsWith, 1, "lookupIsComplete must not silence the warning")
	assert.Contains(t, errsWith[0].Error(), "lookupIsComplete IS set")
	assert.Contains(t, errsWith[0].Error(), "contradicts it")

	// Control: the same fixture without the assertion carries no such clause, so the clause is keyed on
	// the field and not present in every message.
	without := pagedGen(pagedFindBy(false), pagedDoc(qparam("offset")), false)
	errsWithout := without.warnFindByPaginationNotDeclared()
	require.Len(t, errsWithout, 1)
	assert.NotContains(t, errsWithout[0].Error(), "lookupIsComplete IS set")
}

// Wiring: Generate must carry the warning into GenerationWarnings, with its code. Without this the
// detector can be correct and uncalled, which every other check in this file would still pass.
func TestThePaginationNotDeclaredWarningReachesGenerationWarnings(t *testing.T) {
	g := pagedGen(pagedFindBy(false), pagedDoc(qparam("offset"), qparam("limit")), false)
	result, err := g.Generate()
	require.NoError(t, err)
	require.NotEmpty(t, result.GenerationWarnings, "the generator emitted nothing at all -- the fixture is broken, not the subject")

	var found bool
	for _, w := range result.GenerationWarnings {
		if c, ok := CodeOf(w); ok && c == string(CodeFindByPaginationNotDeclared) {
			found = true
			assert.Contains(t, w.Error(), "offset, limit")
		}
	}
	assert.True(t, found, "got %v", result.GenerationWarnings)
}
