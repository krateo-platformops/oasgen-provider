package server

import (
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// Issue 1184, at the render boundary: the warning must arrive in the response `errors` array at severity
// warning, and the shipped examples must not gain one.

const exampleRoot = "../../../../../../examples/"

func exampleDefinition(t *testing.T, dir string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(exampleRoot + dir + "/restdefinition.yaml")
	require.NoError(t, err)
	var rd map[string]any
	require.NoError(t, yaml.Unmarshal(b, &rd))
	return rd
}

// exampleOAS returns the OAS text the example's oasPath names: from the sample assets for the repo
// example, from the example's ConfigMap for the others.
func exampleOAS(t *testing.T, dir string, rd map[string]any) map[string]string {
	t.Helper()
	oasPath := rd["spec"].(map[string]any)["oasPath"].(string)
	if dir == "github-repo" {
		return map[string]string{oasPath: repoDoc(t)}
	}
	b, err := os.ReadFile(exampleRoot + dir + "/oas-configmap.yaml")
	require.NoError(t, err)
	var cm struct {
		Data map[string]string `json:"data"`
	}
	require.NoError(t, yaml.Unmarshal(b, &cm))
	key := oasPath[strings.LastIndex(oasPath, "/")+1:]
	require.Contains(t, cm.Data, key)
	return map[string]string{oasPath: cm.Data[key]}
}

func renderExample(t *testing.T, dir string, mutate func(rd map[string]any)) Response {
	t.Helper()
	rd := exampleDefinition(t, dir)
	if mutate != nil {
		mutate(rd)
	}
	return decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{rd},
		"oas":             exampleOAS(t, dir, rd),
	}))
}

func countCode(resp Response, code string) int {
	n := 0
	for _, p := range resp.Errors {
		if p.Code == code {
			n++
		}
	}
	return n
}

const observeStatusCode = string(oas2jsonschema.CodeObserveAddressedByCreatePopulatedStatus)

// CONTROL 2: no shipped example gains the warning. The total is logged so before/after can be compared.
func TestShippedExamplesGainNoObserveStatusWarning(t *testing.T) {
	for _, dir := range []string{"github-repo", "github-workflow-dispatch", "rdc-sample-resource"} {
		t.Run(dir, func(t *testing.T) {
			resp := renderExample(t, dir, nil)
			assert.Empty(t, errorsOf(resp))
			t.Logf("%s: total findings=%d, %s=%d", dir, len(resp.Errors), observeStatusCode, countCode(resp, observeStatusCode))
			assert.Zero(t, countCode(resp, observeStatusCode))
		})
	}
}

// CONTROL 4 + 1 + the recovery exclusion, on a REAL example. rdc-sample-resource addresses get by
// {id}, which is excluded from spec and filled from status, and it declares a spec-addressed findby.
// That findby is the recovery path, so the shipped definition is silent; removing it makes the same
// definition orphan-prone and the warning must arrive in the render errors at severity warning.
func TestObserveStatusWarningReachesTheRenderResponse(t *testing.T) {
	t.Run("with the findby: silent", func(t *testing.T) {
		assert.Zero(t, countCode(renderExample(t, "rdc-sample-resource", nil), observeStatusCode))
	})
	t.Run("without the findby: fires", func(t *testing.T) {
		resp := renderExample(t, "rdc-sample-resource", func(rd map[string]any) {
			res := rd["spec"].(map[string]any)["resource"].(map[string]any)
			var kept []any
			for _, v := range res["verbsDescription"].([]any) {
				if v.(map[string]any)["action"] != "findby" {
					kept = append(kept, v)
				}
			}
			res["verbsDescription"] = kept
		})
		var found *Problem
		for i, p := range resp.Errors {
			if p.Code == observeStatusCode {
				found = &resp.Errors[i]
			}
		}
		require.NotNil(t, found, "no %s in %+v", observeStatusCode, resp.Errors)
		assert.Equal(t, SeverityWarning, found.Severity)
		assert.Contains(t, found.Message, "status.id")
		assert.Empty(t, errorsOf(resp), "a warning, never a refusal")
		assert.NotEmpty(t, resp.CRDs, "the kind is still generated")
	})
}
