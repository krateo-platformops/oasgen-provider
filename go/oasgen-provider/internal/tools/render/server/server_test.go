package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const oasPath = "configmap://gh-system/repo/repo.yaml"

func repoDoc(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../../../samples/usage_guide/assets/repo.yaml")
	require.NoError(t, err)
	return string(b)
}

// restDefinition is the examples/github-repo RestDefinition with its verbs overridable.
func restDefinition(name, kind string, verbs ...map[string]any) map[string]any {
	if len(verbs) == 0 {
		verbs = []map[string]any{
			{"action": "create", "method": "POST", "path": "/orgs/{org}/repos"},
			{"action": "get", "method": "GET", "path": "/repos/{org}/{name}"},
			{"action": "update", "method": "PATCH", "path": "/repos/{org}/{name}"},
			{"action": "delete", "method": "DELETE", "path": "/repos/{org}/{name}"},
		}
	}
	return map[string]any{
		"apiVersion": "ogen.krateo.io/v1alpha1",
		"kind":       "RestDefinition",
		"metadata":   map[string]any{"name": name, "namespace": "gh-system"},
		"spec": map[string]any{
			"oasPath":       oasPath,
			"resourceGroup": "github.ogen.krateo.io",
			"resource":      map[string]any{"kind": kind, "verbsDescription": verbs},
		},
	}
}

func post(t *testing.T, h http.Handler, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/render", bytes.NewReader(b)))
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) Response {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp Response
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func errorsOf(resp Response) []Problem {
	var out []Problem
	for _, p := range resp.Errors {
		if p.Severity == SeverityError {
			out = append(out, p)
		}
	}
	return out
}

func TestHealthz(t *testing.T) {
	t.Attr("okf-feature", "preview")
	rec := httptest.NewRecorder()
	New(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "ok", rec.Body.String())
}

func TestRender_RejectsNonPostAndBadBodies(t *testing.T) {
	h := New(nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/render", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/render", strings.NewReader("{not json")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = post(t, h, map[string]any{"restDefinitions": []any{}, "oas": map[string]string{}})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	h.MaxBodyBytes = 64
	rec = post(t, h, map[string]any{"restDefinitions": []any{restDefinition("a", "Repo")}, "oas": map[string]string{oasPath: repoDoc(t)}})
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}

func TestRender_ListsAreNeverNull(t *testing.T) {
	rec := post(t, New(nil), map[string]any{"restDefinitions": []any{map[string]any{"kind": "ConfigMap"}}})
	require.Equal(t, http.StatusOK, rec.Code)
	for _, key := range []string{`"crds":[]`, `"configurationCrds":[]`, `"skippedSecuritySchemes":[]`} {
		assert.Contains(t, rec.Body.String(), key)
	}
}

func TestRender_MissingDocumentNamesTheOASPath(t *testing.T) {
	t.Attr("okf-feature", "preview")
	resp := decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{restDefinition("gh-repo", "Repo")},
		"oas":             map[string]string{"configmap://gh-system/repo/other.yaml": repoDoc(t)},
	}))
	errs := errorsOf(resp)
	require.Len(t, errs, 1)
	assert.Equal(t, "gh-system/gh-repo", errs[0].RestDefinition)
	assert.Equal(t, "spec.oasPath", errs[0].Field)
	assert.Contains(t, errs[0].Message, oasPath)
	assert.Empty(t, resp.CRDs)
}

func TestRender_UnparseableDocument(t *testing.T) {
	resp := decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{restDefinition("gh-repo", "Repo")},
		"oas":             map[string]string{oasPath: "this is not an OpenAPI document"},
	}))
	errs := errorsOf(resp)
	require.Len(t, errs, 1)
	assert.Equal(t, "spec.oasPath", errs[0].Field)
}

// The controller refuses a poll path the OAS does not declare (validateAsyncPollPaths); render must refuse it
// the same way and point at the field.
func TestRender_AsyncPollPathIsAFieldError(t *testing.T) {
	create := map[string]any{
		"action": "create", "method": "POST", "path": "/orgs/{org}/repos",
		"async": map[string]any{"poll": map[string]any{
			"path": "/nowhere/{operationId}", "statusPath": "status", "successValues": []string{"done"},
		}},
	}
	get := map[string]any{"action": "get", "method": "GET", "path": "/repos/{org}/{name}"}
	resp := decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{restDefinition("gh-repo", "Repo", create, get)},
		"oas":             map[string]string{oasPath: repoDoc(t)},
	}))
	errs := errorsOf(resp)
	require.Len(t, errs, 1)
	assert.Equal(t, "spec.resource.verbsDescription[0].async.poll.path", errs[0].Field)
	assert.Contains(t, errs[0].Message, "not a path declared in the OAS document")
	assert.Empty(t, resp.CRDs)
}

// ValidateSchemas findings are warnings: the controller logs them and applies anyway, so render still
// returns the CRD. A get path the document lacks makes the create-vs-get comparison fail.
func TestRender_ValidateSchemasFindingsAreWarnings(t *testing.T) {
	t.Attr("okf-feature", "preview")
	create := map[string]any{"action": "create", "method": "POST", "path": "/orgs/{org}/repos"}
	get := map[string]any{"action": "get", "method": "GET", "path": "/not/in/the/document"}
	resp := decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{restDefinition("gh-repo", "Repo", create, get)},
		"oas":             map[string]string{oasPath: repoDoc(t)},
	}))
	assert.Empty(t, errorsOf(resp))
	require.NotEmpty(t, resp.Errors)
	for _, p := range resp.Errors {
		assert.Equal(t, SeverityWarning, p.Severity)
		assert.Equal(t, "gh-system/gh-repo", p.RestDefinition)
	}
	assert.Len(t, resp.CRDs, 1)
}

func TestRender_TwoRestDefinitionsOneCRDIsRefused(t *testing.T) {
	resp := decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{restDefinition("first", "Repo"), restDefinition("second", "Repo")},
		"oas":             map[string]string{oasPath: repoDoc(t)},
	}))
	// One finding per contested CRD: the resource CRD and the Configuration CRD.
	errs := errorsOf(resp)
	require.Len(t, errs, 2)
	for _, e := range errs {
		assert.Equal(t, "gh-system/second", e.RestDefinition)
		assert.Contains(t, e.Message, "gh-system/first")
	}
	assert.Len(t, resp.CRDs, 1)
	assert.Equal(t, "gh-system/first", resp.CRDs[0].Annotations["krateo.io/owned-by-restdefinition"])
}

func TestRender_OneBadRestDefinitionDoesNotSinkTheBatch(t *testing.T) {
	t.Attr("okf-feature", "preview")
	resp := decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{map[string]any{"kind": "ConfigMap"}, restDefinition("gh-repo", "Repo")},
		"oas":             map[string]string{oasPath: repoDoc(t)},
	}))
	errs := errorsOf(resp)
	require.Len(t, errs, 1)
	assert.Equal(t, "restDefinitions[0]", errs[0].RestDefinition)
	assert.Equal(t, "kind", errs[0].Field)
	assert.Len(t, resp.CRDs, 1)
	assert.Len(t, resp.ConfigurationCRDs, 1)
}

// ---- issue 984: every Problem carries a stable code ----

// A kind with only a create verb has no status schema to derive; the generator reports NoStatusSchema.
func noStatusRender(t *testing.T) Response {
	t.Helper()
	create := map[string]any{"action": "create", "method": "POST", "path": "/orgs/{org}/repos"}
	return decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{restDefinition("gh-repo", "Repo", create)},
		"oas":             map[string]string{oasPath: repoDoc(t)},
	}))
}

func TestRender_EveryProblemCarriesACode(t *testing.T) {
	t.Attr("okf-feature", "preview")
	get := map[string]any{"action": "get", "method": "GET", "path": "/not/in/the/document"}
	create := map[string]any{"action": "create", "method": "POST", "path": "/orgs/{org}/repos"}
	cases := map[string]map[string]any{
		"missing document": {"restDefinitions": []any{restDefinition("a", "Repo")}, "oas": map[string]string{"x": "y"}},
		"unparseable":      {"restDefinitions": []any{restDefinition("a", "Repo")}, "oas": map[string]string{oasPath: "nope"}},
		"wrong kind":       {"restDefinitions": []any{map[string]any{"kind": "ConfigMap"}}, "oas": map[string]string{}},
		"duplicate CRD":    {"restDefinitions": []any{restDefinition("a", "Repo"), restDefinition("b", "Repo")}, "oas": map[string]string{oasPath: repoDoc(t)}},
		"warnings":         {"restDefinitions": []any{restDefinition("a", "Repo", create, get)}, "oas": map[string]string{oasPath: repoDoc(t)}},
		"no status":        {"restDefinitions": []any{restDefinition("a", "Repo", create)}, "oas": map[string]string{oasPath: repoDoc(t)}},
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			resp := decode(t, post(t, New(nil), body))
			require.NotEmpty(t, resp.Errors, "the case must produce at least one finding or it proves nothing")
			for _, p := range resp.Errors {
				assert.NotEmpty(t, p.Code, "%s %q carries no code", p.Severity, p.Message)
				assert.NotEqual(t, CodeUnclassified, p.Code, "%q fell through to the last resort", p.Message)
			}
		})
	}
}

func TestRender_CodeMatchesTheDeclaredConstant(t *testing.T) {
	t.Run("generator warning: NoStatusSchema", func(t *testing.T) {
		resp := noStatusRender(t)
		var found bool
		for _, p := range resp.Errors {
			if p.Code == string(oas2jsonschema.CodeNoStatusSchema) {
				found = true
				assert.Equal(t, SeverityWarning, p.Severity)
			}
		}
		require.True(t, found, "no NoStatusSchema finding in %+v", resp.Errors)
	})
	t.Run("server error: missing document", func(t *testing.T) {
		resp := decode(t, post(t, New(nil), map[string]any{
			"restDefinitions": []any{restDefinition("a", "Repo")},
			"oas":             map[string]string{"x": "y"},
		}))
		require.Len(t, resp.Errors, 1)
		assert.Equal(t, CodeOASDocumentMissing, resp.Errors[0].Code)
	})
	t.Run("fatal generator refusal: AbsenceIsAuthoritativeRefused", func(t *testing.T) {
		rd := restDefinition("a", "Repo")
		res := rd["spec"].(map[string]any)["resource"].(map[string]any)
		res["absenceIsAuthoritative"] = map[string]any{"matchFieldsAreImmutable": true} // no findby verb at all
		resp := decode(t, post(t, New(nil), map[string]any{
			"restDefinitions": []any{rd},
			"oas":             map[string]string{oasPath: repoDoc(t)},
		}))
		errs := errorsOf(resp)
		require.Len(t, errs, 1)
		assert.Equal(t, string(oas2jsonschema.CodeAbsenceIsAuthoritativeRefused), errs[0].Code)
	})
	t.Run("WithCode renders its code over the wrapped message and the outermost code wins", func(t *testing.T) {
		inner := oas2jsonschema.SchemaGenerationError{Code: oas2jsonschema.CodeFieldNotFound, Message: "m"}
		wrapped := oas2jsonschema.WithCode(oas2jsonschema.CodeCRDGenWarning, inner)
		assert.Equal(t, "[CRDGenWarning] "+inner.Error(), wrapped.Error())
		c, ok := oas2jsonschema.CodeOf(wrapped)
		require.True(t, ok)
		assert.Equal(t, string(oas2jsonschema.CodeCRDGenWarning), c)
	})
}

// The compatibility assertion: the four fields a consumer already parses are exactly what they were, and
// the new key is the only addition.
func TestRender_CodeIsAdditive(t *testing.T) {
	resp := noStatusRender(t)
	require.NotEmpty(t, resp.Errors)
	raw, err := json.Marshal(resp.Errors)
	require.NoError(t, err)
	var items []map[string]any
	require.NoError(t, json.Unmarshal(raw, &items))
	require.Len(t, items, len(resp.Errors))
	for i, it := range items {
		keys := make([]string, 0, len(it))
		for k := range it {
			keys = append(keys, k)
		}
		assert.ElementsMatch(t, []string{"restDefinition", "field", "message", "severity", "code"}, keys)
		assert.Equal(t, resp.Errors[i].RestDefinition, it["restDefinition"])
		assert.Equal(t, resp.Errors[i].Field, it["field"])
		assert.Equal(t, resp.Errors[i].Message, it["message"])
		assert.Equal(t, resp.Errors[i].Severity, it["severity"])
	}
	// A legacy consumer decoding only the four fields still reads them.
	var old []struct {
		RestDefinition string `json:"restDefinition"`
		Field          string `json:"field"`
		Message        string `json:"message"`
		Severity       string `json:"severity"`
	}
	require.NoError(t, json.Unmarshal(raw, &old))
	require.Len(t, old, len(resp.Errors))
	for i, o := range old {
		assert.Equal(t, resp.Errors[i].RestDefinition, o.RestDefinition)
		assert.Equal(t, resp.Errors[i].Message, o.Message)
		assert.Equal(t, resp.Errors[i].Severity, o.Severity)
	}
	// Pinned prose for the known trigger. The Message now carries the code in brackets (issue 1235); the Code field is unchanged.
	var nss *Problem
	for i := range resp.Errors {
		if resp.Errors[i].Code == string(oas2jsonschema.CodeNoStatusSchema) {
			nss = &resp.Errors[i]
		}
	}
	require.NotNil(t, nss)
	assert.Equal(t, "generation error [NoStatusSchema]: no identifiers or additional status fields defined, skipping status schema generation", nss.Message)
	assert.Equal(t, "gh-system/gh-repo", nss.RestDefinition)
}

func TestRender_CodeSurvivesAJSONRoundTrip(t *testing.T) {
	resp := noStatusRender(t)
	b, err := json.Marshal(resp)
	require.NoError(t, err)
	var back Response
	require.NoError(t, json.Unmarshal(b, &back))
	require.Equal(t, resp.Errors, back.Errors)
	var codes []string
	for _, p := range back.Errors {
		codes = append(codes, p.Code)
	}
	assert.Contains(t, codes, string(oas2jsonschema.CodeNoStatusSchema))
	assert.Contains(t, string(b), `"code":"NoStatusSchema"`)
}

// Warnings that used to be bare fmt.Errorf values are coded now, with their prose untouched.
func TestRender_PreviouslyUncodedWarningCarriesItsCode(t *testing.T) {
	rd := restDefinition("a", "Repo")
	res := rd["spec"].(map[string]any)["resource"].(map[string]any)
	res["configurationFields"] = []any{map[string]any{
		"fromOpenAPI":        map[string]any{"name": "noSuchParameter", "in": "query"},
		"fromRestDefinition": map[string]any{"actions": []string{"*"}},
	}}
	resp := decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{rd},
		"oas":             map[string]string{oasPath: repoDoc(t)},
	}))
	var got []Problem
	for _, p := range resp.Errors {
		if p.Code == string(oas2jsonschema.CodeConfigurationFieldUnresolved) {
			got = append(got, p)
		}
	}
	require.Len(t, got, 1, "findings: %+v", resp.Errors)
	assert.Contains(t, got[0].Message, `configurationFields entry "noSuchParameter" (in: "query") is omitted`)
	assert.NotContains(t, got[0].Message, "generation error")
}

// A document whose only security scheme the Configuration CRD cannot express warns with its own code.
func TestRender_UnsupportedSecuritySchemeWarningCarriesItsCode(t *testing.T) {
	doc := strings.Replace(repoDoc(t), "type: http\n      scheme: bearer", "type: openIdConnect\n      openIdConnectUrl: https://example.com/.well-known/openid-configuration", 1)
	require.NotEqual(t, repoDoc(t), doc, "the substitution must apply or this test proves nothing")
	resp := decode(t, post(t, New(nil), map[string]any{
		"restDefinitions": []any{restDefinition("a", "Repo")},
		"oas":             map[string]string{oasPath: doc},
	}))
	var got []Problem
	for _, p := range resp.Errors {
		if p.Code == CodeUnsupportedSecuritySchemes {
			got = append(got, p)
		}
	}
	require.Len(t, got, 1, "findings: %+v", resp.Errors)
	assert.Equal(t, SeverityWarning, got[0].Severity)
	assert.Equal(t, "components.securitySchemes", got[0].Field)
}
