package render_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #584: the generator defines "success" from the DOCUMENT's declared 2xx (union the defaults and any
// successCodes), as the runtime already does.
//
// THE REPO CORPUS CANNOT EXERCISE THIS. Measured over 21 valid renders and 4 remote documents, none changed,
// because none of the corpus's non-200/201 operations is a get/findby used by a rendering RestDefinition. A
// zero there is not evidence of safety, so these fixtures are built to order and assert the RENDERED CRD.
//
// What the change does and does not do, which these tests pin from both sides:
//   - it never adds or removes a status PATH: paths come from the declared names (identifiers plus
//     additionalStatusFields), the response schema only supplies each field's TYPE;
//   - it changes a TYPE: a get whose only success code is outside {200, 201} used to fall back to `string`
//     with a warning, and now takes the type the document gives it.

// oasForCodes renders a document whose GET answers getCode with {id: string, count: integer}, optionally
// with a POST answering postCode with the given extra body property. An empty code omits that operation.
func oasForCodes(getCode, postCode, postExtra string) string {
	var b strings.Builder
	b.WriteString("openapi: 3.0.0\ninfo: {title: t, version: \"1.0.0\"}\npaths:\n")
	if postCode != "" {
		extra := ""
		if postExtra != "" {
			extra = fmt.Sprintf("\n                  %s: {type: integer}", postExtra)
		}
		fmt.Fprintf(&b, `  /things:
    post:
      operationId: createThing
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
      responses:
        "%s":
          description: created
          content:
            application/json:
              schema:
                type: object
                properties:
                  id: {type: string}%s
`, postCode, extra)
	}
	if getCode != "" {
		fmt.Fprintf(&b, `  /things/{id}:
    get:
      operationId: getThing
      parameters:
        - {name: id, in: path, required: true, schema: {type: string}}
      responses:
        "%s":
          description: ok
          content:
            application/json:
              schema:
                type: object
                properties:
                  id: {type: string}
                  count: {type: integer}
`, getCode)
	}
	return b.String()
}

type renderedStatus struct {
	types    map[string]string // status field -> CRD type
	warnings []string
	res      *render.Result
}

// renderStatus renders doc with the given verbs and returns the status property types and every warning.
// Parse and render failures are require-failures with a "SETUP:" prefix, so a broken fixture cannot be
// read as the subject misbehaving -- the measurement's first attempt mis-indented its documents, every
// schema came out empty, and the control read `string`; that is the failure these messages exist to name.
func renderStatus(t *testing.T, doc string, verbs []definitionv1alpha1.VerbsDescription, additional []string) renderedStatus {
	t.Helper()
	parsed, err := oas2jsonschema.NewLibOASParser().Parse([]byte(doc))
	require.NoError(t, err, "SETUP: the fixture document does not parse")
	docs := oas2jsonschema.NewDocumentSet(parsed)

	cr := &definitionv1alpha1.RestDefinition{Spec: definitionv1alpha1.RestDefinitionSpec{
		ResourceGroup: "things.example.com",
		OASPath:       "configmap://krateo-system/things/doc.yaml",
		Resource: definitionv1alpha1.Resource{
			Kind:                   "Thing",
			Identifiers:            []string{"id"},
			AdditionalStatusFields: additional,
			VerbsDescription:       verbs,
		},
	}}
	res, err := render.CRDs(context.Background(), cr, render.TargetGVK(cr, docs.Default()), docs, render.HasSecuritySchemes(docs.Default()))
	require.NoError(t, err, "SETUP: the fixture RestDefinition does not render")
	require.NotNil(t, res.CRD, "SETUP: no CRD rendered")

	require.NotEmpty(t, res.CRD.Spec.Versions)
	root := res.CRD.Spec.Versions[0].Schema.OpenAPIV3Schema
	status, ok := root.Properties["status"]
	require.True(t, ok, "SETUP: the rendered CRD has no status")

	out := renderedStatus{types: map[string]string{}, res: res}
	for name, p := range status.Properties {
		out.types[name] = p.Type
	}
	for _, w := range append(append([]error{}, res.GenerationWarnings...), res.ValidationWarnings...) {
		out.warnings = append(out.warnings, w.Error())
	}
	return out
}

func getVerb() definitionv1alpha1.VerbsDescription {
	return definitionv1alpha1.VerbsDescription{Action: "get", Method: "GET", Path: "/things/{id}"}
}

func createVerb() definitionv1alpha1.VerbsDescription {
	return definitionv1alpha1.VerbsDescription{Action: "create", Method: "POST", Path: "/things"}
}

func hasNoStatusSchemaWarning(ws []string) bool {
	for _, w := range ws {
		if strings.Contains(w, "could not find a GET or FINDBY response schema") {
			return true
		}
	}
	return false
}

// THE CHANGE'S WHOLE POINT. A get whose only success code is 206 is a real success the runtime accepts; the
// generator used to decline to read it and typed `count` as string.
func TestGetAtOnly206TypesTheStatusFromTheDocument(t *testing.T) {
	got := renderStatus(t, oasForCodes("206", "", ""), []definitionv1alpha1.VerbsDescription{getVerb()}, []string{"count"})

	require.Contains(t, got.types, "count", "SETUP: the declared status field must exist at all")
	assert.Equal(t, "integer", got.types["count"],
		"SUBJECT: the document types count as integer under 206; before #584 this was string")
	assert.False(t, hasNoStatusSchemaWarning(got.warnings),
		"the fallback warning must not fire when the schema WAS found: %v", got.warnings)
}

// THE CONTROL. Without this arm "types come through" and "the fix worked" are indistinguishable: it is
// integer before AND after, and it is what catches a fixture whose schemas are empty (the measurement's
// first attempt read `string` here).
func TestGetAt200TypesTheStatusAsBefore(t *testing.T) {
	got := renderStatus(t, oasForCodes("200", "", ""), []definitionv1alpha1.VerbsDescription{getVerb()}, []string{"count"})

	require.Contains(t, got.types, "count", "SETUP: the declared status field must exist at all")
	assert.Equal(t, "integer", got.types["count"],
		"SETUP-OR-SUBJECT: a 200 get has always typed count as integer; if this reads string the FIXTURE is "+
			"broken (empty schemas), not the change")
}

// No status path may appear because a create answers 202: the create response never feeds the CRD, only
// declared names do. `extra` is in the 202 body and NOT in the get, and is NOT a declared status field.
func TestCreateAt202DoesNotAddAStatusPath(t *testing.T) {
	doc := oasForCodes("200", "202", "extra")
	verbs := []definitionv1alpha1.VerbsDescription{createVerb(), getVerb()}
	got := renderStatus(t, doc, verbs, []string{"count"})

	require.Contains(t, got.types, "count", "SETUP: declared fields must exist")
	assert.NotContains(t, got.types, "extra",
		"SUBJECT: a field only the 202 body carries must not become a status path")

	// Same RestDefinition against the document with the create at 200 (the pre-#584 reading): identical.
	base := renderStatus(t, oasForCodes("200", "200", "extra"), verbs, []string{"count"})
	assert.Equal(t, base.types, got.types, "202 vs 200 must not change a single status type")
}

// A create-only kind has no get/findby, so there is no status schema either before or after; the 202 must
// change nothing.
func TestCreateOnlyAt202IsUnchanged(t *testing.T) {
	verbs := []definitionv1alpha1.VerbsDescription{createVerb()}
	at202 := renderStatus(t, oasForCodes("", "202", ""), verbs, nil)
	at200 := renderStatus(t, oasForCodes("", "200", ""), verbs, nil)

	assert.Equal(t, at200.types, at202.types, "SUBJECT: create-only status must not depend on 200 vs 202")
	assert.ElementsMatch(t, keys(at200.types), keys(at202.types))
}

// Only 2xx counts. A declared 4xx carrying a body describes a failure and must NEVER be treated as the
// get's success schema: count stays string, with the fallback warning.
func TestADeclared4xxDoesNotBecomeASuccess(t *testing.T) {
	// Sanity: the SAME document at 200 types count as integer, so a `string` below is the 404 being
	// refused rather than a broken fixture.
	ok := renderStatus(t, oasForCodes("200", "", ""), []definitionv1alpha1.VerbsDescription{getVerb()}, []string{"count"})
	require.Equal(t, "integer", ok.types["count"], "SETUP: the fixture shape must type count at 200")

	got := renderStatus(t, oasForCodes("404", "", ""), []definitionv1alpha1.VerbsDescription{getVerb()}, []string{"count"})
	require.Contains(t, got.types, "count", "SETUP: the declared status field must exist at all")
	assert.Equal(t, "string", got.types["count"],
		"SUBJECT: a 404 schema must not be read as a success; count falls back to string")
	assert.True(t, hasNoStatusSchemaWarning(got.warnings),
		"the fallback warning must still fire for a get with no 2xx schema: %v", got.warnings)
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
