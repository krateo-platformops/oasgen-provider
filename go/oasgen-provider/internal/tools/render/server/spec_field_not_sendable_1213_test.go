package server

import (
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1213, at the render boundary, over ALL the shipped examples: every one is silent. github-repo is the
// control that matters. Its create body carries five fields its update body lacks (auto_init,
// gitignore_template, license_template, team_id, has_downloads), all create-time SCALARS, and an earlier
// version of the rule reported them. The rule is for top-level OBJECTS only. The firing arm and its negative
// control are in oas2jsonschema (TestSpecFieldNotSendable*).

const specFieldNotSendableCode = string(oas2jsonschema.CodeSpecFieldNotSendableByUpdate)

func TestShippedExamplesAreSilentOnSpecFieldNotSendable(t *testing.T) {
	dirs := []string{"github-repo", "github-workflow-dispatch", "rdc-sample-resource"}
	inspected := 0
	for _, dir := range dirs {
		t.Run(dir, func(t *testing.T) {
			resp := renderExample(t, dir, nil)
			require.NotEmpty(t, resp.CRDs, "DENOMINATOR: the example rendered a kind, so a zero below is a measurement")
			inspected++
			assert.Zero(t, countCode(resp, specFieldNotSendableCode))
			assert.Empty(t, errorsOf(resp), "a warning, never a refusal")
		})
	}
	assert.Equal(t, len(dirs), inspected, "DENOMINATOR: every shipped example was inspected")
}
