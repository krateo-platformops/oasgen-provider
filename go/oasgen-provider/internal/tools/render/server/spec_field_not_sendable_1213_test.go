package server

import (
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1213, at the render boundary, over the shipped examples. Two of the three are silent. github-repo
// fires ONCE, and rightly: its create body carries five fields its update body does not (create-only
// options such as the init-time templates), which is exactly the shape the warning names. The firing arm and
// its negative control are in oas2jsonschema (TestSpecFieldNotSendable*); this is the call-site assertion
// that the warning reaches the response `errors` array at severity warning, and nowhere it should not.

const specFieldNotSendableCode = string(oas2jsonschema.CodeSpecFieldNotSendableByUpdate)

func TestShippedExamplesSpecFieldNotSendableWarning(t *testing.T) {
	want := map[string]int{"github-repo": 1, "github-workflow-dispatch": 0, "rdc-sample-resource": 0}
	inspected := 0
	for dir, n := range want {
		t.Run(dir, func(t *testing.T) {
			resp := renderExample(t, dir, nil)
			require.NotEmpty(t, resp.CRDs, "DENOMINATOR: the example rendered a kind, so a zero below is a measurement")
			inspected++
			assert.Equal(t, n, countCode(resp, specFieldNotSendableCode))
			assert.Empty(t, errorsOf(resp), "a warning, never a refusal")
			for _, p := range resp.Errors {
				if p.Code != specFieldNotSendableCode {
					continue
				}
				assert.Equal(t, SeverityWarning, p.Severity)
				assert.Contains(t, p.Field, "verbsDescription[")
				for _, f := range []string{"auto_init", "gitignore_template", "license_template", "team_id", "has_downloads"} {
					assert.Contains(t, p.Message, `"`+f+`"`)
				}
				assert.Contains(t, p.Message, "5 of ", "N of M is stated")
				assert.NotContains(t, p.Message, `"org"`, "a path parameter has a destination and is never named")
				assert.NotContains(t, p.Message, `"name"`, "a body field the update declares is never named")
			}
		})
	}
	assert.Equal(t, len(want), inspected, "DENOMINATOR: every shipped example was inspected")
}
