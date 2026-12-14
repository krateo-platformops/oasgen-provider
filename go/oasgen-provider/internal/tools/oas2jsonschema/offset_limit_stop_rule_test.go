package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1240. As with the pageNumber sibling, these go through Generate -- the real path -- so a detector
// that is wired nowhere fails them rather than passing on a unit call.

func stopRuleWarnings(t *testing.T, g *OASSchemaGenerator) []error {
	t.Helper()
	res, err := g.Generate()
	require.NoError(t, err)
	var out []error
	for _, w := range res.GenerationWarnings {
		if c, ok := CodeOf(w); ok && c == string(CodeOffsetLimitWithoutStopRule) {
			out = append(out, w)
		}
	}
	return out
}

func TestOffsetLimitWithoutStopRuleWarns(t *testing.T) {
	ws := stopRuleWarnings(t, statusGen(func(rc *ResourceConfig) {
		rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets",
			HasPagination: true, OffsetLimitWithoutStopRule: true})
	}))
	require.Len(t, ws, 1)
	p, _ := PathOf(ws[0])
	assert.Equal(t, "spec.resource.verbsDescription[2]", p)
	// Both remedies must be named: an author who hit this needs to know which one their vendor supports,
	// and the message is the only place that says so.
	assert.Contains(t, ws[0].Error(), "response.body.totalItemsPath")
	assert.Contains(t, ws[0].Error(), "response.endsOnEmptyPage")
	// And both failing shapes, because "without a stop rule" alone reads as "you declared none" to someone
	// who in fact declared two.
	assert.Contains(t, ws[0].Error(), "With neither")
	assert.Contains(t, ws[0].Error(), "with both")
}

// Negative control: an offsetLimit verb whose declaration IS walkable, and a verb with no pagination at
// all, are both silent. Without this the warning could fire on every verb and the test above still pass.
func TestOffsetLimitWithOneStopRuleDoesNotWarn(t *testing.T) {
	ws := stopRuleWarnings(t, statusGen(func(rc *ResourceConfig) {
		rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets",
			HasPagination: true})
	}))
	assert.Empty(t, ws)
	assert.Empty(t, stopRuleWarnings(t, statusGen(nil)))
}

// The warning is ADVISORY: the kind must still generate. A fatal error here would refuse a whole
// RestDefinition over one unusable verb, which is not the trade the other pagination checks make.
func TestOffsetLimitWithoutStopRuleDoesNotBlockGeneration(t *testing.T) {
	g := statusGen(func(rc *ResourceConfig) {
		rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets",
			HasPagination: true, OffsetLimitWithoutStopRule: true})
	})
	res, err := g.Generate()
	// A fatal check would surface HERE, as Generate's error: there is no GenerationErrors field, so that
	// is the whole channel for "this RestDefinition is refused".
	require.NoError(t, err)
	assert.NotEmpty(t, res.GenerationWarnings, "the warning must be present...")
	// ...and the kind must still have been generated. This is the assertion that would actually fail if
	// the check ever became fatal, rather than restating require.NoError above.
	assert.NotEmpty(t, res.SpecSchema, "...and the kind must still generate a spec schema")
}
