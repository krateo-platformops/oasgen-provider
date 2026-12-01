//go:build unit || integration

package restResources

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"testing"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #1066: a successful update used to leave TWO Normal events on the CR for one fact -- the runtime's
// "UpdatedExternalResource" and this controller's "ResourceUpdated". The runtime reports the success after
// Update returns nil, on the direct-HTTP and the updateApiRef paths alike, so RDC emits none, and
// reasonUpdated means exactly one thing: a failed update.
//
// Update itself cannot be driven offline (it builds its REST client from the cluster), so the guarantee is
// asserted at the source, and a behavioural control proves the recorder sees what reasonUpdated still emits.

// reasonUpdatedSites counts event.Normal / event.Warning calls whose reason argument is reasonUpdated.
func reasonUpdatedSites(t *testing.T) (normal, warning int) {
	t.Helper()
	src, err := os.ReadFile("restResources.go")
	require.NoError(t, err, "the file under test must be readable; a skipped check here is not a pass")
	f, err := parser.ParseFile(token.NewFileSet(), "restResources.go", src, 0)
	require.NoError(t, err)
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "event" {
			return true
		}
		if id, ok := call.Args[0].(*ast.Ident); !ok || id.Name != "reasonUpdated" {
			return true
		}
		switch sel.Sel.Name {
		case "Normal":
			normal++
		case "Warning":
			warning++
		}
		return true
	})
	return normal, warning
}

func TestReasonUpdatedHasNoNormalEmissionSite(t *testing.T) {
	normal, warning := reasonUpdatedSites(t)

	// CONTROL: the scanner must be able to see sites at all. The count is the number of Warning sites today;
	// zero would mean the scanner is blind and the Normal assertion below proves nothing.
	assert.Equal(t, 5, warning,
		"CONTROL: the scanner must find reasonUpdated's Warning sites (update failures and the two verb-keyed "+
			"warnings); if this changed deliberately, update the number")
	assert.Zero(t, normal,
		"SUBJECT: reasonUpdated is the reason of a FAILED update. A Normal under it duplicates the runtime's "+
			"UpdatedExternalResource on every successful update (#1066)")
}

// The recorder is not inert: the same handler fixture records the Warnings reasonUpdated still carries, and
// every one of them is a Warning with that reason. "No Normal events" cannot be read off an empty recorder.
func TestRDCWarningUnderReasonUpdatedIsRecordedAndNothingNormalIs(t *testing.T) {
	mg := driftMG(1, nil)
	h, _ := observeAuthzHandler(t, mg)
	evs := &recordingEvents{}
	h.eventRecorder = evs

	h.recordAuthorizationDenied(mg, "update", errors.New("403"), h.logger)
	stopped, err := h.stopOnEndpointRefusal(context.Background(), mg, "update", realRefusal(t), h.logger)
	require.NoError(t, err)
	require.True(t, stopped, "SETUP: the refusal path must have run")

	got := evs.all()
	require.Len(t, got, 2, "CONTROL: both failing-update paths must be visible to the recorder")
	var normal int
	for _, e := range got {
		assert.Equal(t, reasonUpdated, e.Reason)
		if e.Type == event.TypeNormal {
			normal++
		}
		assert.Equal(t, event.TypeWarning, e.Type, "a failure under reasonUpdated is a Warning")
	}
	assert.Zero(t, normal, "SUBJECT: no Normal event comes from RDC on the update paths")
}
