package oas2jsonschema

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestAMappingSuppliedIdentifierMakesAnActionOnlyKindsCreateUnreachable pins the SECOND gap issue 1139's
// fix closed, a false negative in issue 629's warning. Before, an identifier supplied by a findby
// fieldMapping was read as absent, so a create-only kind was judged not-matchable and the warning stayed
// silent -- while findby DID match and the kind's only effect never fired again with every condition green.
//
// Both routes to matchability must warn identically: mapping-supplied, and literally present. If the
// mapping arm passed alone the test would pin the mechanism rather than the behaviour. The two silent
// arms hold the early return: an unmatchable findby must not produce "your only verb can never run".
func TestAMappingSuppliedIdentifierMakesAnActionOnlyKindsCreateUnreachable(t *testing.T) {
	supply := []FieldMappingEntry{{InResponse: "request.name", InCustomResource: "spec.name"}}
	cases := []struct {
		name       string
		identifier string // ironicShapedDoc's item carries uuid, NOT name
		mapping    []FieldMappingEntry
		wantWarn   bool
	}{
		{"absent but supplied by a findby mapping", "name", supply, true},
		{"literally present", "uuid", nil, true},
		{"absent and not supplied stays silent", "name", nil, false},
		{"absent, mapping on a different field, stays silent", "name",
			[]FieldMappingEntry{{InResponse: "power_state", InCustomResource: "spec.state"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := findByVerb("/v1/nodes", "", "nodes")
			fb.FieldMapping = tc.mapping
			g := matchGen([]string{tc.identifier}, []Verb{{Action: ActionCreate, Method: "POST", Path: "/v1/nodes"}, fb}, ironicShapedDoc())
			assert.True(t, g.isActionOnly(), "fixture must be the action-only shape")
			errs := g.warnCreateUnreachableForActionOnlyKind(g.matchability())
			if tc.wantWarn {
				if assert.Len(t, errs, 1) {
					var sge SchemaGenerationError
					assert.True(t, errors.As(errs[0], &sge))
					assert.Equal(t, CodeCreateUnreachableForActionOnlyKind, sge.Code)
				}
			} else {
				assert.Empty(t, errs)
			}
		})
	}
}
