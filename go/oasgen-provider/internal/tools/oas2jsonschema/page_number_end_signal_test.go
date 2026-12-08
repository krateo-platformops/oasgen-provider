package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1242. The warning is read off the verb the generator was given, and these tests go through
// Generate, the real path, so a detector that is never called fails them.

func endSignalWarnings(t *testing.T, g *OASSchemaGenerator) []error {
	t.Helper()
	res, err := g.Generate()
	require.NoError(t, err)
	var out []error
	for _, w := range res.GenerationWarnings {
		if c, ok := CodeOf(w); ok && c == string(CodePageNumberWithoutEndSignal) {
			out = append(out, w)
		}
	}
	return out
}

func TestPageNumberWithoutEndSignalWarns(t *testing.T) {
	ws := endSignalWarnings(t, statusGen(func(rc *ResourceConfig) {
		rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets",
			HasPagination: true, PageNumberWithoutEndSignal: true})
	}))
	require.Len(t, ws, 1)
	p, _ := PathOf(ws[0])
	assert.Equal(t, "spec.resource.verbsDescription[2]", p)
	assert.Contains(t, ws[0].Error(), "response.header")
	assert.Contains(t, ws[0].Error(), "absentMeans")
	assert.Contains(t, ws[0].Error(), "response.body")
}

// Negative control: a pageNumber verb that declares a signal, and a verb with no pagination, are silent.
func TestPageNumberWithEndSignalDoesNotWarn(t *testing.T) {
	ws := endSignalWarnings(t, statusGen(func(rc *ResourceConfig) {
		rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets", HasPagination: true})
	}))
	assert.Empty(t, ws)
	assert.Empty(t, endSignalWarnings(t, statusGen(nil)))
}
