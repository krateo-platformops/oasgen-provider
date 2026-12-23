package restResources

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// auditScopeNameForTest mirrors the instrumentation scope main.go passes to audit.New. The value does
// not affect conformance; it is here so the record a test checks is shaped like the one that ships.
const auditScopeNameForTest = "rest-dynamic-controller/audit"

// auditCallSiteShapes enumerates every emitAudit call site in restResources.go, by line, GROUPED BY THE
// ARGUMENT SHAPE each one passes.
//
// WHY SHAPES AND NOT TEN SEPARATE CASES. emitAudit reads nothing but its arguments, so two sites
// passing the same shape emit identical records and checking the second proves nothing the first did
// not. The informative unit is the shape; the `sites` list is what makes this a COMPLETE statement
// about all ten rather than a sample of some. TestEveryEmitAuditCallSiteIsCovered counts the sites in
// the source, so a site added later without a shape here fails rather than passing unnoticed.
var auditCallSiteShapes = []struct {
	name       string
	sites      []int
	method     string
	statusCode int
	callErr    error
}{
	{
		// A delegated write that failed. statusCode 0 is deliberate at these sites: the vendor's status
		// is snowplow's to report, not ours, so the record carries none.
		name:       "delegated write failed",
		sites:      []int{1878, 1921, 2360, 2714},
		method:     "",
		statusCode: 0,
		callErr:    errors.New("resolving update RESTAction demo-system/ra-1: snowplow returned 422: {}"),
	},
	{
		name:       "delegated write succeeded",
		sites:      []int{1881, 2363, 2717},
		method:     "",
		statusCode: 0,
		callErr:    nil,
	},
	{
		// A native call we issued ourselves: a real method and a real status code.
		name:       "native write succeeded",
		sites:      []int{2130, 2514, 2903},
		method:     "POST",
		statusCode: 201,
		callErr:    nil,
	},
	{
		// The same native sites when the call failed. Separate from the success case because outcome,
		// message and status all differ, and the schema's conditional rules key on outcome.
		name:       "native write failed",
		sites:      []int{2130, 2514, 2903},
		method:     "PUT",
		statusCode: 409,
		callErr:    errors.New("409 Conflict"),
	},
}

// TestEveryAuditRecordConformsToTheControllerSchema is the gate observability asked for before
// cause_ref lands.
//
// It is meaningful ONLY once the emitter declares a writer: with no writer, audit.CheckRecord cannot
// know which keys a controller must write, so it reports nothing and this test would pass over any
// record at all. That is why it arrives together with WithWriter(WriterController) rather than after.
//
// A failing run is the inventory: every gap is logged with the sites it affects BEFORE the assertion,
// so the output names all of them instead of only the first.
func TestEveryAuditRecordConformsToTheControllerSchema(t *testing.T) {
	for _, shape := range auditCallSiteShapes {
		t.Run(shape.name, func(t *testing.T) {
			rec := audittest.NewRecorder(t)
			h := &handler{auditEmitter: audit.New(
				rec.Logger(auditScopeNameForTest),
				audit.WithWriter(audit.WriterController),
			)}

			h.emitAudit(context.Background(), auditTestCR(),
				"https://api.arubacloud.com/v1/servers/srv-1",
				shape.method, shape.statusCode, shape.callErr)

			got := rec.Only(t)

			for _, v := range audit.CheckRecord(audit.WriterController, got.EventName(), audittest.Attributes(got)) {
				t.Logf("GAP  sites=%v  shape=%q  key=%s  reason=%s", shape.sites, shape.name, v.Key, v.Reason)
			}

			audittest.AssertConformant(t, audit.WriterController, got)
		})
	}
}

// TestEveryEmitAuditCallSiteIsCovered keeps the inventory honest. Counting the sites in the source is
// the only way to tell "all ten are covered" from "the ten I happened to look at are": the previous
// census of these sites said FOUR, and it was wrong by six.
func TestEveryEmitAuditCallSiteIsCovered(t *testing.T) {
	covered := map[int]bool{}
	for _, shape := range auditCallSiteShapes {
		for _, line := range shape.sites {
			covered[line] = true
		}
	}

	found := emitAuditCallSiteLines(t)
	require.NotEmpty(t, found, "found no emitAudit call sites at all: the scanner is broken, not the source")

	for _, line := range found {
		assert.True(t, covered[line],
			"emitAudit call site at restResources.go:%d is in no shape in auditCallSiteShapes; add it so its record is checked", line)
	}
	for line := range covered {
		assert.True(t, slices.Contains(found, line),
			"auditCallSiteShapes claims a call site at restResources.go:%d that no longer exists; the line numbers moved, so the inventory needs re-reading", line)
	}
	t.Logf("emitAudit call sites found in source: %d at lines %v", len(found), found)
}

// emitAuditCallSiteLines returns the line of every h.emitAudit(...) call in restResources.go. Parsing
// rather than grepping, so a mention in a comment or a string is not counted as a call site.
func emitAuditCallSiteLines(t *testing.T) []int {
	t.Helper()

	src, err := os.ReadFile("restResources.go")
	require.NoError(t, err, "the file under test must be readable; a skipped check here is not a pass")

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "restResources.go", src, 0)
	require.NoError(t, err)

	var lines []int
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "emitAudit" {
			return true
		}
		lines = append(lines, fset.Position(call.Pos()).Line)
		return true
	})
	slices.Sort(lines)
	return lines
}
