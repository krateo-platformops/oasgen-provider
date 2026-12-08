package server

import (
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1242 at the render boundary: a RestDefinition whose findby declares pageNumber with no end
// signal must carry the warning in the response, and declaring a header or a body signal must not.
// This is the test that distinguishes "implemented" from "wired": it goes through the real converter.

const pageNumberEndSignalCode = string(oas2jsonschema.CodePageNumberWithoutEndSignal)

func withPageNumber(response map[string]any) func(rd map[string]any) {
	return func(rd map[string]any) {
		res := rd["spec"].(map[string]any)["resource"].(map[string]any)
		for _, v := range res["verbsDescription"].([]any) {
			vm := v.(map[string]any)
			if vm["action"] != "findby" {
				continue
			}
			pn := map[string]any{
				"request":  map[string]any{"pageIn": "query", "pagePath": "page", "startPage": 1},
				"maxPages": 5,
			}
			if response != nil {
				pn["response"] = response
			}
			vm["pagination"] = map[string]any{"type": "pageNumber", "pageNumber": pn}
		}
	}
}

func TestPageNumberEndSignalWarningReachesTheRenderResponse(t *testing.T) {
	t.Run("no response: fires", func(t *testing.T) {
		resp := renderExample(t, "rdc-sample-resource", withPageNumber(nil))
		var found *Problem
		for i, p := range resp.Errors {
			if p.Code == pageNumberEndSignalCode {
				found = &resp.Errors[i]
			}
		}
		require.NotNil(t, found, "no %s in %+v", pageNumberEndSignalCode, resp.Errors)
		assert.Equal(t, SeverityWarning, found.Severity)
		assert.Empty(t, errorsOf(resp), "a warning, never a refusal")
		assert.NotEmpty(t, resp.CRDs)
	})
	t.Run("header signal: silent", func(t *testing.T) {
		resp := renderExample(t, "rdc-sample-resource", withPageNumber(map[string]any{
			"header": map[string]any{"name": "Link", "matches": "rel=\"next\"", "absentMeans": "lastPage"}}))
		assert.Zero(t, countCode(resp, pageNumberEndSignalCode))
	})
	t.Run("body signal: silent", func(t *testing.T) {
		resp := renderExample(t, "rdc-sample-resource", withPageNumber(map[string]any{
			"body": map[string]any{"totalPagesPath": "total_pages"}}))
		assert.Zero(t, countCode(resp, pageNumberEndSignalCode))
	})
	t.Run("shipped example without pagination: silent", func(t *testing.T) {
		assert.Zero(t, countCode(renderExample(t, "rdc-sample-resource", nil), pageNumberEndSignalCode))
	})
}
