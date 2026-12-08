package server

import (
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const branchesOASPath = "configmap://gh-system/branches/branches.yaml"

// branchesDoc holds one path that the repo document does not have, so a lookup that reads the wrong
// document cannot find it.
const branchesDoc = `openapi: 3.0.0
info:
  title: Branches
  version: 1.0.0
paths:
  /branches/{branch}:
    get:
      parameters:
        - name: branch
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: ok
`

func withLookup(rd map[string]any, lookup map[string]any) map[string]any {
	res := rd["spec"].(map[string]any)["resource"].(map[string]any)
	res["dependentLookups"] = []any{lookup}
	return rd
}

func findingsWithCode(resp Response, code string) []Problem {
	var out []Problem
	for _, p := range resp.Errors {
		if p.Code == code {
			out = append(out, p)
		}
	}
	return out
}

// A dependentLookup's path is checked against ITS document, and its oasPath override reaches the
// generator. Each arm is a separate subtest.
func TestRender_DependentLookupPathIsCheckedAgainstItsOwnDocument(t *testing.T) {
	render := func(t *testing.T, lookup map[string]any, oas map[string]string) Response {
		t.Helper()
		return decode(t, post(t, New(nil), map[string]any{
			"restDefinitions": []any{withLookup(restDefinition("a", "Repo"), lookup)},
			"oas":             oas,
		}))
	}
	both := map[string]string{oasPath: repoDoc(t), branchesOASPath: branchesDoc}
	pathCode := string(oas2jsonschema.CodeLookupPathNotFound)

	t.Run("arm 1: no override, path in spec.oasPath's document", func(t *testing.T) {
		resp := render(t, map[string]any{"name": "repo", "method": "GET", "path": "/repos/{org}/{name}"}, map[string]string{oasPath: repoDoc(t)})
		assert.Empty(t, errorsOf(resp), "%+v", resp.Errors)
	})
	t.Run("arm 2: override, path only in the override document", func(t *testing.T) {
		resp := render(t, map[string]any{"name": "branch", "method": "GET", "path": "/branches/{branch}", "oasPath": branchesOASPath}, both)
		assert.Empty(t, errorsOf(resp), "%+v", resp.Errors)
	})
	t.Run("arm 3: path in neither document warns", func(t *testing.T) {
		resp := render(t, map[string]any{"name": "branch", "method": "GET", "path": "/nowhere", "oasPath": branchesOASPath}, both)
		got := findingsWithCode(resp, pathCode)
		require.Len(t, got, 1, "%+v", resp.Errors)
		assert.Equal(t, SeverityWarning, got[0].Severity, "a bad lookup path fails loudly at runtime: warn, do not refuse")
		assert.Empty(t, errorsOf(resp))
		assert.Equal(t, "spec.resource.dependentLookups[0].path", got[0].Field)
		assert.Empty(t, findingsWithCode(resp, CodeOASDocumentMissing))
	})
	t.Run("arm 4: override document not supplied is the missing-document error, not the path error", func(t *testing.T) {
		resp := render(t, map[string]any{"name": "branch", "method": "GET", "path": "/branches/{branch}", "oasPath": branchesOASPath}, map[string]string{oasPath: repoDoc(t)})
		require.Len(t, resp.Errors, 1, "%+v", resp.Errors)
		assert.Equal(t, CodeOASDocumentMissing, resp.Errors[0].Code)
		assert.NotEqual(t, pathCode, resp.Errors[0].Code)
		assert.Equal(t, "spec.resource.dependentLookups[0].oasPath", resp.Errors[0].Field)
		assert.Contains(t, resp.Errors[0].Message, "no document supplied for oasPath")
	})
	t.Run("arm 5: method not defined on an existing path warns", func(t *testing.T) {
		resp := render(t, map[string]any{"name": "branch", "method": "DELETE", "path": "/branches/{branch}", "oasPath": branchesOASPath}, both)
		got := findingsWithCode(resp, pathCode)
		require.Len(t, got, 1, "%+v", resp.Errors)
		assert.Equal(t, SeverityWarning, got[0].Severity)
		assert.Equal(t, "spec.resource.dependentLookups[0].method", got[0].Field)
	})
	t.Run("an oasPath naming spec.oasPath itself is accepted and checked against it", func(t *testing.T) {
		resp := render(t, map[string]any{"name": "repo", "method": "GET", "path": "/repos/{org}/{name}", "oasPath": oasPath}, map[string]string{oasPath: repoDoc(t)})
		assert.Empty(t, errorsOf(resp), "%+v", resp.Errors)
		assert.Empty(t, findingsWithCode(resp, pathCode))
	})
}
