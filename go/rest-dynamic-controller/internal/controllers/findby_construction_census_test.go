//go:build unit || integration

package restResources

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// FINDBY CONSTRUCTION-SITE CENSUS (issue 1186).
//
// `git grep apiaction.FindBy` returns 19 non-test references, and they are FOUR KINDS of thing: construction,
// a dependent of a construction, predicates, and dispatch on an action. Reporting that count as "the number
// of places a findby call is built" produced a wrong "one of four" claim. This test makes the real set
// explicit, so an audit of findby behaviour is complete by construction.
//
// WHAT COUNTS AS CONSTRUCTION. A site that decides the REQUEST PARAMETERS of a findby read:
//
//   - a call `APICallBuilder(cli, info, <action>)` where <action> RESOLVES to apiaction.FindBy. It resolves
//     either as the literal, or as a local variable that is assigned apiaction.FindBy anywhere in the
//     enclosing function. The second form is not hypothetical: exists.go passes `action`, which is Get until
//     the resource is not addressable and FindBy after. A census that matched the literal only would have
//     reported three sites and looked clean while missing it.
//   - a composite literal of a `CallInfo` whose Action field resolves to apiaction.FindBy (the hand-built
//     correlation.observe call).
//
// WHAT DOES NOT. Predicates (`EqualFold(v.Action, string(apiaction.FindBy))`), `==` comparisons, switch cases,
// client selection (`cs.For(ctx, string(apiaction.FindBy))`), log lines and comments all MENTION the symbol and
// read parameters from nowhere. Mentions are deliberately NOT counted: adding a predicate must not fail this
// test (TestFindByCensusMentionIsNotConstruction proves it).
//
// A DEPENDENT is a synthesised `VerbsDescription{Action: FindBy}`. It carries a verb name for the paginated
// walk and builds no request configuration of its own, so it is recorded against the construction whose
// configuration it reuses, and is not a parameter source.
//
// PARAMETER SOURCE is what an audit needs, not the site count. Three sites resolve the DECLARED findby verb
// through APICallBuilder, so they are ONE source; the correlation.observe CallInfo is the only site that
// builds its own and is the second. The query-parameter rule that withholds a spec field from a findby query
// (builder.go, BuildCallConfig, `callInfo.Action == apiaction.FindBy`) keys on callInfo.Action, so a new site
// must set it.

const (
	sourceDeclaredVerb = "declared findby verb (resolved by APICallBuilder)"
	sourceOwnCallInfo  = "own hand-built CallInfo (correlation.observe Method/Path, resolved through RequestedParams)"

	kindAPICallBuilder = "APICallBuilder"
	kindCallInfo       = "CallInfo literal"
	kindDependent      = "VerbsDescription literal"
)

// censusSite identifies a site by file, enclosing function and kind. NOT by line number, so an unrelated edit
// above it does not break the census.
type censusSite struct {
	File, Func, Kind string
}

func (s censusSite) String() string { return fmt.Sprintf("%s %s [%s]", s.File, s.Func, s.Kind) }

type expectedSite struct {
	censusSite
	Source string // the operation the site reads request parameters from; "" for a dependent
	Of     string // for a dependent: the construction whose configuration it reuses
}

// The list. The test iterates THIS and looks each entry up in the tree, and then checks the tree for anything
// not listed, so a site that disappears and a site that appears both fail.
var expectedConstruction = []expectedSite{
	{censusSite{"controllers/restResources.go", "(*handler).Observe", kindAPICallBuilder}, sourceDeclaredVerb, ""},
	{censusSite{"controllers/delete_identifier_recovery.go", "(*handler).recoverDeleteIdentifier", kindAPICallBuilder}, sourceDeclaredVerb, ""},
	{censusSite{"controllers/exists.go", "(*handler).existsUnwrapped", kindAPICallBuilder}, sourceDeclaredVerb, ""},
	{censusSite{"controllers/dispatch.go", "(*handler).observeDispatch", kindCallInfo}, sourceOwnCallInfo, ""},
}

var expectedDependents = []expectedSite{
	{censusSite{"controllers/dispatch.go", "(*handler).observeDispatch", kindDependent}, "",
		"controllers/dispatch.go (*handler).observeDispatch [CallInfo literal]"},
}

// Declared denominators. Every one is printed, so a run that inspected nothing cannot read as success.
const (
	wantConstructionSites = 4
	wantParameterSources  = 2
)

// foundSite is one detected site.
type foundSite struct {
	censusSite
	Line int
}

// censusScan walks parsed files (name -> source) and returns every construction site and dependent, plus the
// number of FindBy references seen so the printout can show what was classified as mention.
func censusScan(t *testing.T, sources map[string]string) (construction, dependents []foundSite, references int) {
	t.Helper()
	fset := token.NewFileSet()
	names := make([]string, 0, len(sources))
	for n := range sources {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, sources[name], 0)
		require.NoError(t, err, name)
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && isFindBySelector(sel) {
				references++
			}
			return true
		})
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fname := funcName(fd)
			findByVars := varsAssignedFindBy(fd)
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					if calleeName(x.Fun) == "APICallBuilder" && len(x.Args) == 3 && resolvesToFindBy(x.Args[2], findByVars) {
						construction = append(construction, foundSite{censusSite{name, fname, kindAPICallBuilder}, fset.Position(x.Pos()).Line})
					}
				case *ast.CompositeLit:
					switch typeName(x.Type) {
					case "CallInfo":
						if fieldResolvesToFindBy(x, findByVars) {
							construction = append(construction, foundSite{censusSite{name, fname, kindCallInfo}, fset.Position(x.Pos()).Line})
						}
					case "VerbsDescription":
						if fieldResolvesToFindBy(x, findByVars) {
							dependents = append(dependents, foundSite{censusSite{name, fname, kindDependent}, fset.Position(x.Pos()).Line})
						}
					}
				}
				return true
			})
		}
	}
	return construction, dependents, references
}

func isFindBySelector(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "FindBy" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "apiaction"
}

// unwrapString strips a string(...) conversion.
func unwrapString(e ast.Expr) ast.Expr {
	if c, ok := e.(*ast.CallExpr); ok && len(c.Args) == 1 {
		if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "string" {
			return c.Args[0]
		}
	}
	return e
}

func resolvesToFindBy(e ast.Expr, vars map[string]bool) bool {
	e = unwrapString(e)
	if isFindBySelector(e) {
		return true
	}
	id, ok := e.(*ast.Ident)
	return ok && vars[id.Name]
}

// fieldResolvesToFindBy reports whether a composite literal has `Action: <something resolving to FindBy>`.
func fieldResolvesToFindBy(lit *ast.CompositeLit, vars map[string]bool) bool {
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Action" && resolvesToFindBy(kv.Value, vars) {
			return true
		}
	}
	return false
}

// varsAssignedFindBy returns the local names that are assigned apiaction.FindBy anywhere in the function.
// Deliberately conservative in one direction: a variable that is ever FindBy counts, because the call that
// consumes it can then build a findby (exists.go: `action` is Get, then FindBy).
func varsAssignedFindBy(fd *ast.FuncDecl) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range x.Rhs {
				if i < len(x.Lhs) && isFindBySelector(unwrapString(rhs)) {
					if id, ok := x.Lhs[i].(*ast.Ident); ok {
						out[id.Name] = true
					}
				}
			}
		case *ast.ValueSpec:
			for i, v := range x.Values {
				if i < len(x.Names) && isFindBySelector(unwrapString(v)) {
					out[x.Names[i].Name] = true
				}
			}
		}
		return true
	})
	return out
}

func calleeName(e ast.Expr) string {
	switch f := e.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func typeName(e ast.Expr) string { return calleeName(e) }

func funcName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	switch r := fd.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if id, ok := r.X.(*ast.Ident); ok {
			return "(*" + id.Name + ")." + fd.Name.Name
		}
	case *ast.Ident:
		return "(" + r.Name + ")." + fd.Name.Name
	}
	return fd.Name.Name
}

const censusFailureAdvice = `
A findby construction site was added or removed. To fix this:
  1. Add (or remove) the entry in expectedConstruction / expectedDependents and update wantConstructionSites /
     wantParameterSources.
  2. Record the OPERATION the new site reads its request parameters from. Two sites that resolve the same
     declared verb are one source; only a hand-built CallInfo is a new one.
  3. CHECK the site against the findby query-parameter rule: BuildCallConfig withholds a spec field from a
     findby query (builder.go, 'callInfo.Action == apiaction.FindBy'). A new CallInfo MUST set Action to
     apiaction.FindBy or that withholding silently stops applying on the new path. Do not just edit the list
     to make this test pass.`

// censusCompare checks the list against what was found, in BOTH directions, iterating the list first.
func censusCompare(expected []expectedSite, found []foundSite, what string) []string {
	var problems []string
	have := map[censusSite]bool{}
	for _, f := range found {
		have[f.censusSite] = true
	}
	want := map[censusSite]bool{}
	for _, e := range expected {
		want[e.censusSite] = true
		if !have[e.censusSite] { // an entry LEAVING the tree
			problems = append(problems, fmt.Sprintf("listed %s no longer found in the tree: %s", what, e.censusSite))
		}
	}
	for _, f := range found {
		if !want[f.censusSite] { // an entry APPEARING in the tree
			problems = append(problems, fmt.Sprintf("unlisted %s at %s:%d: %s", what, f.File, f.Line, f.censusSite))
		}
	}
	return problems
}

func censusSummary(construction, dependents []foundSite, references int) string {
	return fmt.Sprintf("findby construction census: %d of %d construction sites accounted for, %d parameter sources, %d dependent(s); %d apiaction.FindBy references inspected, the rest are mentions",
		len(construction), wantConstructionSites, distinctSources(expectedConstruction), len(dependents), references)
}

func distinctSources(es []expectedSite) int {
	s := map[string]bool{}
	for _, e := range es {
		s[e.Source] = true
	}
	return len(s)
}

// censusCheck is the whole assertion, returning the failure text ("" when clean).
func censusCheck(t *testing.T, sources map[string]string) (string, string) {
	construction, dependents, refs := censusScan(t, sources)
	summary := censusSummary(construction, dependents, refs)
	problems := append(censusCompare(expectedConstruction, construction, "construction site"),
		censusCompare(expectedDependents, dependents, "dependent")...)
	if refs == 0 || len(construction) == 0 {
		problems = append(problems, "the census inspected nothing; an empty match is not success")
	}
	if len(problems) == 0 {
		return "", summary
	}
	return strings.Join(problems, "\n") + "\n" + summary + censusFailureAdvice, summary
}

// realTree reads every non-test Go file under internal/, keyed by a path relative to internal/.
func realTree(t *testing.T) map[string]string {
	t.Helper()
	root := ".."
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	}))
	return out
}

// Negative control: the real tree passes, with a non-zero, declared denominator.
func TestFindByConstructionCensus(t *testing.T) {
	msg, summary := censusCheck(t, realTree(t))
	t.Log(summary)
	assert.Empty(t, msg)

	// The declared denominators, and the parameter-source claim itself.
	assert.Len(t, expectedConstruction, wantConstructionSites)
	assert.Equal(t, wantParameterSources, distinctSources(expectedConstruction))
	for _, e := range expectedConstruction {
		switch e.Kind {
		case kindAPICallBuilder:
			assert.Equal(t, sourceDeclaredVerb, e.Source, e.censusSite.String())
		case kindCallInfo:
			assert.Equal(t, sourceOwnCallInfo, e.Source, e.censusSite.String())
		}
	}
	// Every dependent must name a construction that is in the list.
	for _, d := range expectedDependents {
		found := false
		for _, e := range expectedConstruction {
			if d.Of == e.censusSite.String() {
				found = true
			}
		}
		assert.True(t, found, "dependent %s names no listed construction: %q", d.censusSite, d.Of)
	}
}

// ---- controls, over in-memory fixtures layered on the real tree ----

func withFixture(t *testing.T, name, src string) map[string]string {
	m := realTree(t)
	m[name] = src
	return m
}

// Positive control: a new construction site makes the census FAIL, naming it.
func TestFindByCensusNewConstructionFails(t *testing.T) {
	for name, src := range map[string]string{
		"literal APICallBuilder": `package x
func (h *handler) brandNew() { builder.APICallBuilder(c, i, apiaction.FindBy) }`,
		"hand-built CallInfo": `package x
func (h *handler) brandNew() { _ = &builder.CallInfo{Action: apiaction.FindBy} }`,
		// The arm exists.go implies: the action goes through a variable.
		"action through a variable": `package x
func (h *handler) brandNew() {
	action := apiaction.Get
	if cond { action = apiaction.FindBy }
	builder.APICallBuilder(c, i, action)
}`,
		"action through a typed var declaration": `package x
func (h *handler) brandNew() {
	var action apiaction.APIAction = apiaction.FindBy
	builder.APICallBuilder(c, i, action)
}`,
	} {
		t.Run(name, func(t *testing.T) {
			msg, _ := censusCheck(t, withFixture(t, "controllers/zz_fixture.go", src))
			require.NotEmpty(t, msg, "a new construction site must fail the census")
			assert.Contains(t, msg, "unlisted construction site")
			assert.Contains(t, msg, "controllers/zz_fixture.go (*handler).brandNew")
			assert.Contains(t, msg, "builder.go, 'callInfo.Action == apiaction.FindBy'")
			t.Log("\n" + msg)
		})
	}
}

// Control 4: a MENTION is not construction. A new predicate, comparison, switch case or client selection
// must not fail the census; if it did, this would be a symbol counter.
func TestFindByCensusMentionIsNotConstruction(t *testing.T) {
	src := `package x
func (h *handler) predicate(v verb) bool {
	if strings.EqualFold(v.Action, string(apiaction.FindBy)) { return true }
	if act == apiaction.FindBy { _, _ = cs.For(ctx, string(apiaction.FindBy)) }
	switch act { case apiaction.FindBy: }
	log.Debug("not found", "action", apiaction.FindBy)
	builder.APICallBuilder(c, i, apiaction.Get)
	return false
}`
	msg, summary := censusCheck(t, withFixture(t, "controllers/zz_predicate.go", src))
	t.Log(summary)
	assert.Empty(t, msg, "a mention must not fail the census")

	// And the fixture really added references, so the arm is not vacuous.
	_, _, base := censusScan(t, realTree(t))
	_, _, with := censusScan(t, withFixture(t, "controllers/zz_predicate.go", src))
	assert.Greater(t, with, base)
}

// A listed site leaving the tree must fail too: the list is iterated, not just the tree.
func TestFindByCensusRemovedSiteFails(t *testing.T) {
	m := realTree(t)
	delete(m, "controllers/exists.go")
	msg, _ := censusCheck(t, m)
	require.NotEmpty(t, msg)
	assert.Contains(t, msg, "no longer found in the tree: controllers/exists.go (*handler).existsUnwrapped")
	t.Log("\n" + msg)
}

// An empty scan must not read as success.
func TestFindByCensusEmptyScanFails(t *testing.T) {
	msg, _ := censusCheck(t, map[string]string{"controllers/a.go": "package x"})
	require.NotEmpty(t, msg)
	assert.Contains(t, msg, "inspected nothing")
}
