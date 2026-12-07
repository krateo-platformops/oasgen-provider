package server

import (
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1192, at the render boundary: the warning reaches the response `errors` array at severity warning
// for the one shipped example with the hazardous shape, and for no other. This is the call-site assertion:
// it goes through the same render path the provider uses, not the detector function.

const observeRecoveryCode = string(oas2jsonschema.CodeObserveAddressedWithoutRecoveryRoute)

func TestShippedExamplesRecoveryRouteWarning(t *testing.T) {
	want := map[string]int{"github-repo": 1, "github-workflow-dispatch": 0, "rdc-sample-resource": 0}
	for dir, n := range want {
		t.Run(dir, func(t *testing.T) {
			resp := renderExample(t, dir, nil)
			assert.Equal(t, n, countCode(resp, observeRecoveryCode))
			assert.Empty(t, errorsOf(resp), "a warning, never a refusal")
			if n == 1 {
				for _, p := range resp.Errors {
					if p.Code == observeRecoveryCode {
						assert.Equal(t, SeverityWarning, p.Severity)
						assert.Contains(t, p.Message, "Add a findby on a stable key")
						assert.Contains(t, p.Field, "verbsDescription[")
					}
				}
			}
			require.NotEmpty(t, resp.CRDs, "the kind is still generated")
		})
	}
}
