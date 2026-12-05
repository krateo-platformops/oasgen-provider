package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// assertNoOverclaim pins issue 1139's second defect: the warning states a condition, never a consequence.
func assertNoOverclaim(t *testing.T, msg string) {
	t.Helper()
	for _, banned := range []string{"never match", "can never", "creating", "duplicate", "not-found"} {
		assert.NotContains(t, msg, banned, "the warning must state what was observed, not what will happen")
	}
}

// TestFindByFieldMappingScopesTheMatchabilityWarning is issue 1139's acceptance matrix.
//
// ROW 3 IS THE POINT AND IT IS SYNTHETIC ON PURPOSE. Measured against the two largest consumer corpora:
// the 36-kind corpus has 0 of 36 kinds with an identifier absent from the findby response AND a findby
// fieldMapping on a different field (its single absent-identifier kind maps the identifier itself, so it
// is silent either way); the 17-kind corpus has 0 findby fieldMapping entries at all. No real corpus can
// therefore tell a correct fix from the naive "suppress whenever the verb has any fieldMapping", which
// passes rows 1, 2 and 4. Do not delete row 3 as redundant: it is the only arm that fails the naive fix.
func TestFindByFieldMappingScopesTheMatchabilityWarning(t *testing.T) {
	onIdentifier := FieldMappingEntry{InResponse: "request.name", InCustomResource: "spec.name"}
	onOtherField := FieldMappingEntry{InResponse: "power_state", InCustomResource: "spec.state"}

	cases := []struct {
		name        string
		identifier  string // ironicShapedDoc's item carries uuid and power_state, NOT name
		mapping     []FieldMappingEntry
		wantWarning bool
	}{
		{"1 absent, no mapping", "name", nil, true},
		{"2 absent, mapping on the identifier", "name", []FieldMappingEntry{onIdentifier}, false},
		{"3 absent, mapping on a DIFFERENT field (discriminating)", "name", []FieldMappingEntry{onOtherField}, true},
		{"4 present, no mapping", "uuid", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := findByVerb("/v1/nodes", "", "")
			fb.FieldMapping = tc.mapping
			g := matchGen([]string{tc.identifier}, []Verb{
				{Action: ActionCreate, Method: "POST", Path: "/v1/nodes"},
				fb,
				{Action: ActionGet, Method: "GET", Path: "/v1/nodes/{uuid}"},
			}, ironicShapedDoc())
			errs := g.warnIdentifiersMissingFromFindByResponse(g.matchability())
			if tc.wantWarning {
				sge := requireOneWarning(t, errs)
				assert.Contains(t, sge.Message, `"name"`)
				assertNoOverclaim(t, sge.Message)
			} else {
				assert.Empty(t, errs)
			}
		})
	}

	t.Run("a mapping under get does not supply a findby identifier", func(t *testing.T) {
		g := matchGen([]string{"name"}, []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/v1/nodes"},
			findByVerb("/v1/nodes", "", ""),
			{Action: ActionGet, Method: "GET", Path: "/v1/nodes/{uuid}", FieldMapping: []FieldMappingEntry{onIdentifier}},
		}, ironicShapedDoc())
		requireOneWarning(t, g.warnIdentifiersMissingFromFindByResponse(g.matchability()))
	})

	t.Run("request-direction entry does not count", func(t *testing.T) {
		fb := findByVerb("/v1/nodes", "", "")
		fb.FieldMapping = []FieldMappingEntry{{InBody: "name", InCustomResource: "spec.name"}}
		g := matchGen([]string{"name"}, []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/v1/nodes"}, fb,
			{Action: ActionGet, Method: "GET", Path: "/v1/nodes/{uuid}"},
		}, ironicShapedDoc())
		requireOneWarning(t, g.warnIdentifiersMissingFromFindByResponse(g.matchability()))
	})

	t.Run("a destination that merely contains the identifier does not supply it", func(t *testing.T) {
		// "surname" CONTAINS "name": a Contains/HasSuffix matcher would wrongly silence this.
		fb := findByVerb("/v1/nodes", "", "")
		fb.FieldMapping = []FieldMappingEntry{{InResponse: "request.name", InCustomResource: "spec.surname"}}
		g := matchGen([]string{"name"}, []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/v1/nodes"}, fb,
			{Action: ActionGet, Method: "GET", Path: "/v1/nodes/{uuid}"},
		}, ironicShapedDoc())
		requireOneWarning(t, g.warnIdentifiersMissingFromFindByResponse(g.matchability()))
	})

	t.Run("status. prefix is stripped", func(t *testing.T) {
		fb := findByVerb("/v1/nodes", "", "")
		fb.FieldMapping = []FieldMappingEntry{{InResponse: "request.name", InCustomResource: "status.name"}}
		g := matchGen([]string{"name"}, []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/v1/nodes"}, fb,
			{Action: ActionGet, Method: "GET", Path: "/v1/nodes/{uuid}"},
		}, ironicShapedDoc())
		assert.Empty(t, g.warnIdentifiersMissingFromFindByResponse(g.matchability()))
	})
}
