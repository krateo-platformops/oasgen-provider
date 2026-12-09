package server

import (
	"sort"
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1183, at the render boundary: the warning must arrive in the response `errors` array at severity
// warning, and the shipped examples must not gain one.

const observeUpdatedFieldCode = string(oas2jsonschema.CodeObserveAddressedByUpdatedField)

// CONTROL 2: no shipped example gains the warning. Every finding code is logged with its count so a
// before/after run (hook removed, hook present) can be compared exactly.
func TestShippedExamplesGainNoObserveUpdatedFieldWarning(t *testing.T) {
	for _, dir := range []string{"github-repo", "github-workflow-dispatch", "rdc-sample-resource"} {
		t.Run(dir, func(t *testing.T) {
			resp := renderExample(t, dir, nil)
			assert.Empty(t, errorsOf(resp))
			byCode := map[string]int{}
			for _, p := range resp.Errors {
				byCode[p.Code]++
			}
			var codes []string
			for c := range byCode {
				codes = append(codes, c)
			}
			sort.Strings(codes)
			t.Logf("%s: total findings=%d", dir, len(resp.Errors))
			for _, c := range codes {
				t.Logf("%s:   %s=%d", dir, c, byCode[c])
			}
			t.Logf("%s: %s=%d, %s=%d", dir, observeStatusCode, countCode(resp, observeStatusCode),
				observeUpdatedFieldCode, countCode(resp, observeUpdatedFieldCode))
			assert.Zero(t, countCode(resp, observeUpdatedFieldCode))
		})
	}
}

// CONTROL 4 + 1 on a REAL example. rdc-sample-resource's get is addressed by {id} (status). Binding that
// get's {id} to spec.name instead, with no findby, makes the only observe route spec-addressed by a field
// the update body (PUT /resource/{id}, addressed by status id) also carries.
func TestObserveUpdatedFieldWarningReachesTheRenderResponse(t *testing.T) {
	resp := renderExample(t, "rdc-sample-resource", func(rd map[string]any) {
		res := rd["spec"].(map[string]any)["resource"].(map[string]any)
		var kept []any
		for _, v := range res["verbsDescription"].([]any) {
			vd := v.(map[string]any)
			switch vd["action"] {
			case "findby":
				continue
			case "get":
				vd["fieldMapping"] = []any{map[string]any{"inPath": "id", "inCustomResource": "spec.name"}}
			}
			kept = append(kept, v)
		}
		res["verbsDescription"] = kept
	})
	var found *Problem
	for i, p := range resp.Errors {
		if p.Code == observeUpdatedFieldCode {
			found = &resp.Errors[i]
		}
	}
	require.NotNil(t, found, "no %s in %+v", observeUpdatedFieldCode, resp.Errors)
	assert.Equal(t, SeverityWarning, found.Severity)
	assert.Contains(t, found.Message, "spec.name")
	// Issue 1256: the kind-level anchor, asserted exactly rather than by Contains.
	assert.Equal(t, "spec.resource.verbsDescription", found.Field)
	assert.Empty(t, errorsOf(resp), "a warning, never a refusal")
	assert.NotEmpty(t, resp.CRDs, "the kind is still generated")
	t.Logf("restDefinition=%s field=%s severity=%s code=%s message=%s", found.RestDefinition, found.Field, found.Severity, found.Code, found.Message)
}
