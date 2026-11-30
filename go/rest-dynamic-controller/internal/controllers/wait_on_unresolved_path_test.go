package restResources

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"testing"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/stretchr/testify/require"
)

// Issue 1008: an unresolved path parameter on Update is a WAIT, not a retried error.
//
// The helper returns (handled=true, nil) so Update returns nil -- no ERROR, no entry in the runtime's
// error-retry budget -- and persists the reason. Every OTHER failure must come back (false, nil) so Update
// still returns the error and the runtime still retries it.
func TestAnUnresolvedPathOnUpdateIsAWaitAndIsPersisted(t *testing.T) {
	mg := driftMG(1, nil)
	h, dyn := observeAuthzHandler(t, mg)

	refusal := &restclient.UnresolvedPathError{Path: "/repos/{repositoryId}", Missing: []string{"repositoryId"}}
	require.True(t, restclient.IsUnresolvedPath(refusal), "SETUP: the fixture error must be the typed refusal")
	require.Empty(t, persistedReadyReason(t, dyn, mg.GetName()), "SETUP: the seeded object must start with no Ready reason")

	handled, err := h.waitOnUnresolvedPath(context.Background(), mg, "update", refusal, h.logger)

	require.NoError(t, err, "SUBJECT: a wait must not return an error, or the runtime logs ERROR and spends its retry budget")
	require.True(t, handled, "SUBJECT: the refusal was not classified as a wait, so Update would return it as an error")
	require.Equal(t, "Updating", persistedReadyReason(t, dyn, mg.GetName()),
		"SUBJECT: the reason must be PERSISTED (read back from the client), not just set in memory")
}

// The transients that must keep being retried. Each is checked for BOTH halves of the contract: not handled
// (so Update returns the error) and nothing written (so no wait is recorded for a real failure).
func TestGenuineTransientFailuresOnUpdateAreStillRetried(t *testing.T) {
	for name, cause := range map[string]error{
		"503 from the vendor":      &restclient.StatusError{StatusCode: http.StatusServiceUnavailable},
		"500 from the vendor":      &restclient.StatusError{StatusCode: http.StatusInternalServerError},
		"transport failure":        errors.New("dial tcp 10.0.0.1:443: connect: connection refused"),
		"a message that says so":   errors.New("refusing to request /x/{id}: unresolved path parameter(s) [id]"),
		"a wrapped vendor failure": errors.Join(errors.New("update"), &restclient.StatusError{StatusCode: http.StatusBadGateway}),
	} {
		t.Run(name, func(t *testing.T) {
			mg := driftMG(1, nil)
			h, dyn := observeAuthzHandler(t, mg)

			handled, err := h.waitOnUnresolvedPath(context.Background(), mg, "update", cause, h.logger)

			require.NoError(t, err, "SETUP: classification of a non-matching error must not itself fail")
			require.False(t, handled, "SUBJECT: this failure was treated as a wait, so it would no longer be retried")
			require.Empty(t, persistedReadyReason(t, dyn, mg.GetName()), "SUBJECT: a real failure must not record a wait")
		})
	}
}

// CALL SITE. The helper is dead code unless Update calls it, and every unit test above passes on an uncalled
// function. Assert the call is inside Update, and that Update still returns the error after it (the retry
// path for everything the helper declines).
func TestUpdateConsultsTheWaitClassification(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "restResources.go", nil, 0)
	require.NoError(t, err, "SETUP: parsing restResources.go")

	var updateFn *ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "Update" && fn.Recv != nil {
			updateFn = fn
		}
	}
	require.NotNil(t, updateFn, "SETUP: handler.Update not found; this check has lost its subject")

	var calls, returnsErr int
	ast.Inspect(updateFn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "waitOnUnresolvedPath" {
				calls++
			}
		case *ast.ReturnStmt:
			if len(x.Results) == 1 {
				if id, ok := x.Results[0].(*ast.Ident); ok && id.Name == "err" {
					returnsErr++
				}
			}
		}
		return true
	})
	require.Equal(t, 1, calls, "SUBJECT: Update must call waitOnUnresolvedPath exactly once")
	require.Positive(t, returnsErr, "SUBJECT: Update must still return err for the failures the helper declines")
}
