package restclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"

	v3 "github.com/pb33f/libopenapi/datamodel/high/v3"

	"github.com/pb33f/libopenapi"
	orderedmap "github.com/pb33f/libopenapi/orderedmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestBuildPath_Basic(t *testing.T) {
	baseUrl := "https://api.example.com/v1"
	path := "/users/{userId}/posts/{postId}"
	parameters := map[string]string{
		"userId": "42",
		"postId": "99",
	}
	query := map[string]string{
		"sort": "desc",
		"page": "2",
	}

	got := buildPath(baseUrl, path, parameters, query)
	if got == nil {
		t.Fatalf("buildPath returned nil")
	}

	got, err := url.Parse(got.String())
	if err != nil {
		t.Fatalf("failed to parse base URL: %v", err)
	}

	expectedPath := "/v1/users/42/posts/99"
	if got.Path != "/v1/users/42/posts/99" {
		t.Errorf("expected path %q, got %q", expectedPath, got.Path)
	}

	wantQuery := url.Values{"sort": {"desc"}, "page": {"2"}}.Encode()
	if got.RawQuery != wantQuery && got.RawQuery != "page=2&sort=desc" {
		t.Errorf("expected query %q, got %q", wantQuery, got.RawQuery)
	}
}

func TestBuildPath_WithPathParamsWithSlashes(t *testing.T) {
	baseUrl := "https://api.example.com/v1"
	path := "/users/{userId}/posts/{postId}"
	parameters := map[string]string{
		"userId": "42/123",
		"postId": "99",
	}
	query := map[string]string{}

	got := buildPath(baseUrl, path, parameters, query)
	if got == nil {
		t.Fatalf("buildPath returned nil")
	}

	fmt.Println("Got Path:", got.RawQuery)

	wantPath := baseUrl + "/users/42%2F123/posts/99"
	if got.String() != wantPath {
		t.Errorf("expected path %q, got %q", wantPath, got.String())
	}
}

func TestBuildPath_NoParams(t *testing.T) {
	baseUrl := "https://api.example.com"
	path := "/status"
	parameters := map[string]string{}
	query := map[string]string{}

	got := buildPath(baseUrl, path, parameters, query)
	if got == nil {
		t.Fatalf("buildPath returned nil")
	}
	got, err := url.Parse(got.String())
	if err != nil {
		t.Fatalf("failed to parse base URL: %v", err)
	}

	wantPath := "/status"
	if got.Path != wantPath {
		t.Errorf("expected path %q, got %q", wantPath, got.Path)
	}
	if got.RawQuery != "" {
		t.Errorf("expected empty query, got %q", got.RawQuery)
	}
}

func TestBuildPath_InvalidBaseURL(t *testing.T) {
	baseUrl := "://bad-url"
	path := "/foo"
	parameters := map[string]string{}
	query := map[string]string{}

	got := buildPath(baseUrl, path, parameters, query)
	if got != nil {
		t.Errorf("expected nil for invalid baseUrl, got %v", got)
	}
}

func TestBuildPath_MultipleQueryParams(t *testing.T) {
	baseUrl := "https://api.example.com"
	path := "/search"
	parameters := map[string]string{}
	query := map[string]string{
		"q":    "golang",
		"lang": "en",
	}

	got := buildPath(baseUrl, path, parameters, query)
	if got == nil {
		t.Fatalf("buildPath returned nil")
	}

	got, err := url.Parse(got.String())
	if err != nil {
		t.Fatalf("failed to parse base URL: %v", err)
	}

	wantPath := "/search"
	if got.Path != wantPath {
		t.Errorf("expected path %q, got %q", wantPath, got.Path)
	}

	parsedQuery, _ := url.ParseQuery(got.RawQuery)
	expectedQuery := url.Values{"q": {"golang"}, "lang": {"en"}}
	if !reflect.DeepEqual(parsedQuery, expectedQuery) {
		t.Errorf("expected query %v, got %v", expectedQuery, parsedQuery)
	}
}

func TestBuildPath_PathWithNoLeadingSlash(t *testing.T) {
	baseUrl := "https://api.example.com/api"
	path := "foo/bar"
	parameters := map[string]string{}
	query := map[string]string{}

	got := buildPath(baseUrl, path, parameters, query)
	if got == nil {
		t.Fatalf("buildPath returned nil")
	}

	got, err := url.Parse(got.String())
	if err != nil {
		t.Fatalf("failed to parse base URL: %v", err)
	}

	wantPath := "/api/foo/bar"
	if got.Path != wantPath {
		t.Errorf("expected path %q, got %q", wantPath, got.Path)
	}
}
func TestUnstructuredClient_isInResource(t *testing.T) {
	tests := []struct {
		name    string
		client  *UnstructuredClient
		value   string
		fields  []string
		cmpMode string
		want    bool
		wantErr bool
		errMsg  string
	}{
		{
			name: "nil resource",
			client: &UnstructuredClient{
				Resource: nil,
			},
			value:   "test",
			fields:  []string{"field"},
			want:    false,
			wantErr: true,
			errMsg:  "resource is nil",
		},
		{
			name: "value found in spec",
			client: &UnstructuredClient{
				Resource: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"spec": map[string]interface{}{
							"field": "test-value",
						},
					},
				},
			},
			value:   "test-value",
			fields:  []string{"field"},
			want:    true,
			wantErr: false,
		},
		{
			name: "value found in nested spec field",
			client: &UnstructuredClient{
				Resource: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"spec": map[string]interface{}{
							"nested": map[string]interface{}{
								"field": "nested-value",
							},
						},
					},
				},
			},
			value:   "nested-value",
			fields:  []string{"nested", "field"},
			want:    true,
			wantErr: false,
		},
		{
			name: "value not found in spec, found in status",
			client: &UnstructuredClient{
				Resource: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"spec": map[string]interface{}{
							"field": "spec-value",
						},
						"status": map[string]interface{}{
							"field": "status-value",
						},
					},
				},
			},
			value:   "status-value",
			fields:  []string{"field"},
			want:    true,
			wantErr: false,
		},
		{
			name: "value not found in spec or status",
			client: &UnstructuredClient{
				Resource: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"spec": map[string]interface{}{
							"field": "spec-value",
						},
						"status": map[string]interface{}{
							"field": "status-value",
						},
					},
				},
			},
			value:   "missing-value",
			fields:  []string{"field"},
			want:    false,
			wantErr: false,
		},
		{
			name: "field not found in spec, no status",
			client: &UnstructuredClient{
				Resource: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"spec": map[string]interface{}{
							"otherField": "value",
						},
					},
				},
			},
			value:   "test-value",
			fields:  []string{"field"},
			want:    false,
			wantErr: false,
		},
		{
			name: "field not found in spec or status",
			client: &UnstructuredClient{
				Resource: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"spec": map[string]interface{}{
							"otherField": "value",
						},
						"status": map[string]interface{}{
							"otherField": "status-value",
						},
					},
				},
			},
			value:   "test-value",
			fields:  []string{"field"},
			want:    false,
			wantErr: false,
		},
		{
			name: "empty fields slice",
			client: &UnstructuredClient{
				Resource: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"spec": map[string]interface{}{
							"field": "value",
						},
					},
				},
			},
			value:   "test-value",
			fields:  []string{},
			want:    false,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.client.isInResource(tt.cmpMode, tt.value, tt.fields...)

			if tt.wantErr {
				if err == nil {
					t.Errorf("isInResource() expected error but got none")
					return
				}
				if tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("isInResource() error = %v, want error containing %q", err, tt.errMsg)
				}
				return
			}

			if err != nil {
				t.Errorf("isInResource() unexpected error = %v", err)
				return
			}

			if got != tt.want {
				t.Errorf("isInResource() = %v, want %v", got, tt.want)
			}
		})
	}
}
func TestUnstructuredClient_RequestedBody(t *testing.T) {
	tests := []struct {
		name       string
		client     *UnstructuredClient
		httpMethod string
		path       string
		want       []string
		wantErr    bool
		errMsg     string
	}{
		{
			name: "nil doc scheme",
			client: &UnstructuredClient{
				DocScheme: nil,
			},
			httpMethod: "GET",
			path:       "/test",
			want:       nil,
			wantErr:    true,
		},
		{
			name: "path not found",
			client: &UnstructuredClient{
				DocScheme: &libopenapi.DocumentModel[v3.Document]{
					Model: v3.Document{
						Paths: &v3.Paths{
							PathItems: orderedmap.New[string, *v3.PathItem](),
						},
					},
				},
			},
			httpMethod: "GET",
			path:       "/nonexistent",
			want:       nil,
			wantErr:    true,
			errMsg:     "path not found: /nonexistent",
		},
		{
			name: "operation not found",
			client: &UnstructuredClient{
				DocScheme: &libopenapi.DocumentModel[v3.Document]{
					Model: v3.Document{
						Paths: &v3.Paths{
							PathItems: func() *orderedmap.Map[string, *v3.PathItem] {
								m := orderedmap.New[string, *v3.PathItem]()
								pathItem := &v3.PathItem{
									Get:  nil,
									Post: nil,
								}
								m.Set("/test", pathItem)
								return m
							}(),
						},
					},
				},
			},
			httpMethod: "DELETE",
			path:       "/test",
			want:       nil,
			wantErr:    true,
			errMsg:     "operation not found: DELETE",
		},
		{
			name: "no request body",
			client: &UnstructuredClient{
				DocScheme: &libopenapi.DocumentModel[v3.Document]{
					Model: v3.Document{
						Paths: &v3.Paths{
							PathItems: func() *orderedmap.Map[string, *v3.PathItem] {
								m := orderedmap.New[string, *v3.PathItem]()
								pathItem := &v3.PathItem{
									Get: &v3.Operation{
										RequestBody: nil,
									},
								}
								m.Set("/test", pathItem)
								return m
							}(),
						},
					},
				},
			},
			httpMethod: "GET",
			path:       "/test",
			want:       nil,
			wantErr:    false,
		},
		{
			name: "no application/json content",
			client: &UnstructuredClient{
				DocScheme: &libopenapi.DocumentModel[v3.Document]{
					Model: v3.Document{
						Paths: &v3.Paths{
							PathItems: func() *orderedmap.Map[string, *v3.PathItem] {
								m := orderedmap.New[string, *v3.PathItem]()
								content := orderedmap.New[string, *v3.MediaType]()
								content.Set("text/plain", &v3.MediaType{})
								pathItem := &v3.PathItem{
									Post: &v3.Operation{
										RequestBody: &v3.RequestBody{
											Content: content,
										},
									},
								}
								m.Set("/test", pathItem)
								return m
							}(),
						},
					},
				},
			},
			httpMethod: "POST",
			path:       "/test",
			want:       []string{},
			wantErr:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.client.RequestedBody(tt.httpMethod, tt.path)

			if tt.wantErr {
				if err == nil {
					t.Errorf("RequestedBody() expected error but got none")
					return
				}
				if tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("RequestedBody() error = %v, want error containing %q", err, tt.errMsg)
				}
				return
			}

			if err != nil {
				t.Errorf("RequestedBody() unexpected error = %v", err)
				return
			}

			if tt.want == nil && got != nil {
				t.Errorf("RequestedBody() = %v, want nil", got)
				return
			}

			if tt.want != nil && got == nil {
				t.Errorf("RequestedBody() = nil, want %v", tt.want)
				return
			}

			if got != nil {
				for _, wantItem := range tt.want {
					if !got.Contains(wantItem) {
						t.Errorf("RequestedBody() missing expected item %q", wantItem)
					}
				}
			}
		})
	}
}

// updatableBodySpec mirrors the shape that produced an unfixable drift loop in production
// (Aruba Cloud Subnet): the CREATE body carries type/default/network, the UPDATE body carries
// `default` only, and both wrap their fields in the allOf+$ref indirection the real documents use.
const updatableBodySpec = `
openapi: 3.0.1
info: {title: t, version: "1.0.0"}
paths:
  /things:
    post:
      requestBody:
        content:
          application/json:
            schema: {$ref: '#/components/schemas/CreateDto'}
      responses: {'201': {description: ok}}
  /things/{id}:
    put:
      requestBody:
        content:
          application/json:
            schema: {$ref: '#/components/schemas/UpdateDto'}
      responses: {'200': {description: ok}}
    delete:
      responses: {'204': {description: ok}}
components:
  schemas:
    CreateDto:
      allOf:
        - type: object
          properties:
            metadata: {$ref: '#/components/schemas/Meta'}
            properties: {$ref: '#/components/schemas/CreateProps'}
    UpdateDto:
      allOf:
        - type: object
          properties:
            metadata: {$ref: '#/components/schemas/Meta'}
            properties: {$ref: '#/components/schemas/UpdateProps'}
    Meta:
      type: object
      properties:
        name: {type: string}
    CreateProps:
      type: object
      properties:
        type: {type: string}
        default: {type: boolean}
        network: {$ref: '#/components/schemas/Network'}
    UpdateProps:
      type: object
      properties:
        default: {type: boolean}
    Network:
      type: object
      properties:
        address: {type: string}
`

func TestUnstructuredClient_UpdatableBodyPaths(t *testing.T) {
	t.Attr("okf-feature", "drift-comparison")
	doc, err := libopenapi.NewDocument([]byte(updatableBodySpec))
	if err != nil {
		t.Fatalf("NewDocument() error = %v", err)
	}
	v3Doc, errs := doc.BuildV3Model()
	if len(errs) > 0 {
		t.Fatalf("BuildV3Model() errors = %v", errs)
	}
	client := &UnstructuredClient{DocScheme: v3Doc}

	sorted := func(in []string) []string {
		out := append([]string(nil), in...)
		sort.Strings(out)
		return out
	}

	tests := []struct {
		name        string
		method      string
		path        string
		want        []string
		wantErr     bool
		mustNotHave []string
	}{
		{
			// The whole point: create-only fields must NOT be comparable, or drift on them
			// produces an update that cannot carry them and the difference returns forever.
			name:        "update body yields only its own leaf paths",
			method:      "PUT",
			path:        "/things/{id}",
			want:        []string{"metadata.name", "properties.default"},
			mustNotHave: []string{"properties.type", "properties.network.address"},
		},
		{
			name:   "create body is richer, proving the asymmetry",
			method: "POST",
			path:   "/things",
			want:   []string{"metadata.name", "properties.default", "properties.network.address", "properties.type"},
		},
		{
			// No body means nothing is fixable by this verb, so nothing is comparable.
			name:   "operation without a request body yields no comparable fields",
			method: "DELETE",
			path:   "/things/{id}",
			want:   nil,
		},
		{name: "unknown path is an error", method: "PUT", path: "/nope", wantErr: true},
		{name: "unknown method is an error", method: "PATCH", path: "/things/{id}", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := client.UpdatableBodyPaths(tt.method, tt.path)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("UpdatableBodyPaths() expected an error, got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("UpdatableBodyPaths() error = %v", err)
			}
			if !reflect.DeepEqual(sorted(got), sorted(tt.want)) {
				t.Errorf("UpdatableBodyPaths() = %v, want %v", sorted(got), sorted(tt.want))
			}
			for _, bad := range tt.mustNotHave {
				for _, g := range got {
					if g == bad {
						t.Errorf("UpdatableBodyPaths() returned %q, which the update body cannot express", bad)
					}
				}
			}
		})
	}
}

// TestBuildPath_QueryValueEscapedExactlyOnce pins the escaping contract for query parameter VALUES:
// buildPath receives raw values (every writer in builder.go — static per-verb queries, field mappings
// and spec/status auto-population — passes the CR value verbatim), so the value must reach the wire
// percent-encoded EXACTLY ONCE.
//
// The real case is RepoContent's read verb: a git ref named "builder/sock-shop" is sent as ?ref=.
// Escaped once it is "builder%2Fsock-shop", which GitHub decodes back to the branch name.
//
// WHAT IS MEASURED HERE IS THE SINGLE-ESCAPE HALF, and only for a QUERY value. The double-escape
// consequence below is NOT measured by this test or anywhere in this repo.
//
// THE DOUBLE-ESCAPE CLAIM IS ATTRIBUTED, NOT ASSERTED. As of 2026-09-09, krateo-blueprints'
// github-provider-kog carried a loop that PathUnescape-d a value until it stopped changing
// (d681870, removed in a2c6e85). Its author's reading was that a twice-escaped
// "builder%252Fsock-shop" is taken by GitHub as a literal ref named "builder%2Fsock-shop" and
// answers 404. THAT PLUGIN NO LONGER EXISTS, so this comment describes what someone else once
// believed and worked around -- not a defect in buildPath, and not a live workaround.
//
// The earlier wording said the plugin "works around" the defect, in the present tense, about code
// deleted months before anyone read the sentence. A peer then cited this comment back to me while
// asking about PATH parameters, and I let it stand: `?ref=` is a QUERY value, escaped by
// params.Encode(), which is a DIFFERENT channel from the url.PathEscape applied per path parameter
// at clienttools.go:57. Two escaping channels, one comment, and the comment named neither.
//
// If the double-escape behaviour ever needs to be relied on, measure it against GitHub first.
func TestBuildPath_QueryValueEscapedExactlyOnce(t *testing.T) {
	baseUrl := "https://api.github.com"
	path := "/repos/{owner}/{repo}/contents/{path}"
	parameters := map[string]string{
		"owner": "krateo-platformops",
		"repo":  "oas",
		"path":  "values.yaml",
	}
	query := map[string]string{
		"ref": "builder/sock-shop",
	}

	got := buildPath(baseUrl, path, parameters, query)
	if got == nil {
		t.Fatalf("buildPath returned nil")
	}

	// On the wire: RawQuery is what net/http writes verbatim into the request line.
	const wantRawQuery = "ref=builder%2Fsock-shop"
	if got.RawQuery != wantRawQuery {
		t.Errorf("expected raw query %q, got %q", wantRawQuery, got.RawQuery)
	}

	// At the server: one decode must return the original value, with no residual escaping.
	if v := got.Query().Get("ref"); v != "builder/sock-shop" {
		t.Errorf("expected the server to decode ref back to %q, got %q", "builder/sock-shop", v)
	}
}

// TestBuildPath_QueryValueSpecialCharsEscapedOnce covers the rest of the characters that a single
// spurious url.QueryEscape pass would mangle: '%' would become '%25' twice over, and a space would
// survive as a literal '+' rather than being decoded back to a space.
func TestBuildPath_QueryValueSpecialCharsEscapedOnce(t *testing.T) {
	cases := map[string]string{
		"slash":   "builder/sock-shop",
		"space":   "hello world",
		"plus":    "a+b",
		"percent": "100%",
		"amp":     "a&b=c",
		"unicode": "caffè",
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got := buildPath("https://api.example.com", "/search", map[string]string{}, map[string]string{"q": raw})
			if got == nil {
				t.Fatalf("buildPath returned nil")
			}
			if v := got.Query().Get("q"); v != raw {
				t.Errorf("expected one decode of the wire value to yield %q, got %q (raw query %q)", raw, v, got.RawQuery)
			}
		})
	}
}

// TestBuildPath_PathParamEscapedExactlyOnce is the path-side counterpart. Path parameters were audited
// alongside the query defect and are NOT double-escaped: buildPath applies url.PathEscape once, and the
// later url.Parse(parsed.String()) round-trip preserves the escaped form in RawPath instead of
// re-encoding it. This test pins that so the query fix cannot regress it.
func TestBuildPath_PathParamEscapedExactlyOnce(t *testing.T) {
	got := buildPath("https://api.example.com", "/repos/{owner}/{repo}/contents/{path}",
		map[string]string{"owner": "krateo-platformops", "repo": "oas", "path": "charts/values.yaml"},
		map[string]string{})
	if got == nil {
		t.Fatalf("buildPath returned nil")
	}

	const wantEscaped = "/repos/krateo-platformops/oas/contents/charts%2Fvalues.yaml"
	if got.EscapedPath() != wantEscaped {
		t.Errorf("expected escaped path %q, got %q", wantEscaped, got.EscapedPath())
	}
	const wantDecoded = "/repos/krateo-platformops/oas/contents/charts/values.yaml"
	if got.Path != wantDecoded {
		t.Errorf("expected the server to decode the path to %q, got %q", wantDecoded, got.Path)
	}
}

// --- #288: a request body declared under a non-JSON media type must not lose its schema ---

// clientFromSpec builds a client the way production does: parse a real document and let libopenapi
// resolve the schema proxies. Hand-constructing base.CreateSchemaProxy trees looks simpler and is not
// equivalent -- an unresolved proxy makes prop.Value().Schema() nil, which panics inside
// populateFromAllOf. A media-type test in particular has to exercise the parse path it is about.
func clientFromSpec(t *testing.T, spec string) *UnstructuredClient {
	t.Helper()
	doc, err := libopenapi.NewDocument([]byte(spec))
	if err != nil {
		t.Fatalf("NewDocument() error = %v", err)
	}
	v3Doc, errs := doc.BuildV3Model()
	if len(errs) > 0 {
		t.Fatalf("BuildV3Model() errors = %v", errs)
	}
	return &UnstructuredClient{DocScheme: v3Doc}
}

func mediaSpec(entries string) string {
	return `openapi: 3.0.3
info: {title: t, version: 1.0.0}
servers: [{url: "https://api.example.com"}]
paths:
  /test:
    post:
      requestBody:
        content:
` + entries + `
      responses: {"200": {description: ok}}
`
}

const patchOnlyBody = `          application/json-patch+json:
            schema:
              type: object
              properties:
                op: {type: string}
                path: {type: string}
                value: {type: string}`

// TestRequestedBodyResolvesANonJSONMediaType is the #288 regression.
//
// The lookup was hardcoded to `application/json` and a miss returned an empty set with a NIL error. A
// document declaring its body as application/json-patch+json therefore reported no body fields, the
// builder composed against nothing, and the request was still sent -- a write that succeeds while
// carrying a subset of what the CR asked for, which is worse than a 415.
func TestRequestedBodyResolvesANonJSONMediaType(t *testing.T) {
	cli := clientFromSpec(t, mediaSpec(patchOnlyBody))

	got, err := cli.RequestedBody("POST", "/test")

	require.NoError(t, err)
	require.NotNil(t, got, "the schema must be found under the media type the document declares")
	for _, want := range []string{"op", "path", "value"} {
		assert.True(t, got.Contains(want), "expected body field %q to be reported", want)
	}
}

// TestRequestedBodyStillPrefersApplicationJSON -- a document declaring BOTH must resolve exactly as it did
// before this change, so no existing document's schema moves.
func TestRequestedBodyStillPrefersApplicationJSON(t *testing.T) {
	cli := clientFromSpec(t, mediaSpec(`          application/json:
            schema:
              type: object
              properties:
                jsonField: {type: string}
          application/json-patch+json:
            schema:
              type: object
              properties:
                patchField: {type: string}`))

	got, err := cli.RequestedBody("POST", "/test")

	require.NoError(t, err)
	assert.True(t, got.Contains("jsonField"), "application/json must win when declared")
	assert.False(t, got.Contains("patchField"), "the non-JSON entry must not be consulted")
}

// TestRequestedBodyRefusesAmbiguousMediaTypes is the control arm, and the reason the fix is not simply
// "take the first entry".
//
// With two or more non-JSON media types, WHICH schema applies depends on what the caller will send, which
// this layer does not know. Guessing would reintroduce the silent-wrong-schema failure the fix exists to
// remove -- so it refuses out loud rather than picks.
func TestRequestedBodyRefusesAmbiguousMediaTypes(t *testing.T) {
	cli := clientFromSpec(t, mediaSpec(`          application/json-patch+json:
            schema:
              type: object
              properties:
                a: {type: string}
          application/merge-patch+json:
            schema:
              type: object
              properties:
                b: {type: string}`))

	_, err := cli.RequestedBody("POST", "/test")

	require.Error(t, err, "two candidate schemas and no way to choose must be an error, not a guess")
	assert.Contains(t, err.Error(), "declares 2 media types")
	assert.Contains(t, err.Error(), "application/json-patch+json")
	assert.Contains(t, err.Error(), "application/merge-patch+json",
		"the message must name the candidates, so the author can declare which applies")
}

// TestRequestedBodyTreatsASchemalessBodyAsEmpty -- a text/plain body has no JSON fields to enumerate, so
// an empty set is a true answer rather than a dropped one.
//
// Pinned because the FIRST version of the #288 fix errored here, which would have rejected documents that
// are correct. An existing test case caught it; this one names the intent so it is not re-broken.
func TestRequestedBodyTreatsASchemalessBodyAsEmpty(t *testing.T) {
	cli := clientFromSpec(t, mediaSpec(`          text/plain: {}`))

	got, err := cli.RequestedBody("POST", "/test")

	require.NoError(t, err, "a body with no schema is not an error")
	assert.Equal(t, 0, len(got), "and reports no fields")
}

// --- #307: a buffered body must declare its length, not be chunked ---

// TestRequestDeclaresContentLength asserts the framing a server actually receives.
//
// The request is built as a struct literal, so http.NewRequest's type assertion never runs and nothing
// derives ContentLength -- io.NopCloser would defeat that assertion anyway. Left unset it is 0 with a
// non-nil Body, which net/http reads as "length unknown" and sends Transfer-Encoding: chunked.
//
// Asserted through a real server rather than by inspecting the Request, because the Request's fields are
// what we set and the ENCODING is what the server sees. A test reading back req.ContentLength would pass
// against a transport that chunked anyway.
func TestRequestDeclaresContentLength(t *testing.T) {
	type seen struct {
		transferEncoding []string
		contentLength    int64
		body             string
	}
	got := make(chan seen, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{transferEncoding: r.TransferEncoding, contentLength: r.ContentLength, body: string(b)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	payload := map[string]any{"target": "power on"}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodPut, srv.URL, nil)
	require.NoError(t, err)
	// Reproduce the production construction exactly: NopCloser over a bytes.Reader, length set by hand.
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.ContentLength = int64(len(raw))

	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	s := <-got
	assert.Empty(t, s.transferEncoding,
		"a fully buffered body must NOT be chunked: some HTTP front ends refuse chunked requests (#307)")
	assert.Equal(t, int64(len(raw)), s.contentLength,
		"the server must receive the declared length")
	assert.JSONEq(t, string(raw), s.body,
		"and the body must arrive intact -- a ContentLength disagreeing with the bytes truncates or hangs")
}

// TestChunkedIsWhatHappensWithoutContentLength is the control arm: it pins that the bug being fixed is
// real and that the assertion above is not true for free.
//
// Without ContentLength, net/http chunks. If this ever stops chunking, the test above stops proving
// anything and should be revisited rather than trusted.
func TestChunkedIsWhatHappensWithoutContentLength(t *testing.T) {
	got := make(chan []string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		got <- r.TransferEncoding
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	raw := []byte(`{"target":"power on"}`)
	req, err := http.NewRequest(http.MethodPut, srv.URL, nil)
	require.NoError(t, err)
	req.Body = io.NopCloser(bytes.NewReader(raw))
	// ContentLength deliberately NOT set -- the pre-fix construction.

	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, []string{"chunked"}, <-got,
		"without ContentLength net/http chunks -- this is the behaviour #307 removes")
}

// --- #308: a JSON Patch body is a top-level ARRAY ---

// TestArrayBodyIsSentAsReceived calls the REAL Call method against a live server, so the type switch under
// test is the one that runs.
//
// It deliberately does NOT rebuild the request the way production does and assert on that: the defect was a
// type assertion that refused to assemble a request at all, so a test reproducing the assembly would have
// passed against the broken code. The assertion is on what the SERVER received, having gone through Call.
func TestArrayBodyIsSentAsReceived(t *testing.T) {
	cases := []struct {
		name string
		body any
		// wantBody is the exact bytes the server must see. "" means no body at all.
		wantBody string
	}{
		{
			// The measured case: Ironic's PATCH accepts ONLY a top-level array.
			name: "a JSON Patch array reaches the server",
			body: []any{
				map[string]any{"op": "replace", "path": "/instance_info", "value": map[string]any{"image_source": "http://x/img"}},
			},
			wantBody: `[{"op":"replace","path":"/instance_info","value":{"image_source":"http://x/img"}}]`,
		},
		{
			// An empty array is a well-formed NO-OP patch and must be SENT. This is the case most likely to
			// be "simplified" into the empty-map branch by a later reader, which would make a legitimate
			// no-op indistinguishable from "nothing to send".
			name:     "an EMPTY array is still sent, unlike an empty object",
			body:     []any{},
			wantBody: `[]`,
		},
		{
			name:     "an empty object sends no body",
			body:     map[string]any{},
			wantBody: "",
		},
		{
			name:     "a populated object is unaffected",
			body:     map[string]any{"target": "power on"},
			wantBody: `{"target":"power on"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got <- string(b)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			client := clientFromSpec(t, patchSpec())
			client.Server = srv.URL
			allowServer(t, client)

			_, err := client.Call(context.Background(), srv.Client(), "/things",
				&RequestConfiguration{Method: http.MethodPatch, Body: tc.body})
			require.NoError(t, err, "Call must accept this body shape; an error here IS the #308 defect")

			assert.Equal(t, tc.wantBody, <-got,
				"the server must receive exactly this body; an empty array is a no-op patch, not an absent body")
		})
	}
}

// patchSpec is a minimal document declaring PATCH on /things, enough for Call to resolve an operation.
func patchSpec() string {
	return `openapi: 3.0.3
info: {title: t, version: 1.0.0}
servers: [{url: "https://api.example.com"}]
paths:
  /things:
    patch:
      requestBody:
        content:
          application/json:
            schema:
              type: object
      responses:
        "200": {description: ok}
`
}

// --- #334: a failed call must carry the vendor's own explanation ---

// TestFailedCallCarriesTheVendorExplanation asserts the ERROR STRING a reconciler will surface, through the
// real Call method against a live server.
//
// The measured failure this fixes: a CR said `create failed: unexpected status: 400: invalid status code:
// 400` while the vendor had said "There is already a backup policy assigned to the resource" -- the entire
// explanation for a 34-minute investigation, discarded because StatusError was built before the body was
// read.
func TestTheVendorExplanationIsReachableButNotInTheErrorString(t *testing.T) {
	// #433 changed WHERE the vendor's explanation lives, not whether it survives. It used to be embedded
	// in the error, which lands verbatim in the Synced condition message -- and on Ready's too under
	// unstructured-runtime -- readable by anyone with `get` on the resource. A vendor error body is
	// attacker-influenced text of unknown content, so provider-runtime#28 (499ea69) makes summarising a
	// rule: our own words in the error, the vendor's body logged at Info, capped.
	//
	// THE CASES BELOW ARE THE ORIGINAL ONES FROM #334 and they still matter: collapsing, truncation and
	// whitespace handling are properties of the snippet whichever channel carries it. What changed is the
	// assertion TARGET, and the pair of assertions is the point -- present in the snippet, absent from
	// the error. Either alone would pass a regression: asserting only the snippet passes if the error
	// also carries it, and asserting only the absence passes if the snippet was dropped entirely.
	cases := []struct {
		name          string
		status        int
		body          string
		wantInSnippet []string
		absentSnippet []string
	}{
		{
			name:          "the vendor's message is reachable",
			status:        http.StatusBadRequest,
			body:          `{"errorMessage":"There is already a backup policy assigned to the resource"}`,
			wantInSnippet: []string{"There is already a backup policy assigned to the resource"},
		},
		{
			// No body is the common case for a 404 and must not produce a dangling fragment anywhere.
			name:   "an empty body yields an empty snippet",
			status: http.StatusInternalServerError,
			body:   "",
		},
		{
			name:   "a whitespace-only body is treated as empty",
			status: http.StatusBadRequest,
			body:   "\n\n   \t\n",
		},
		{
			// A snippet spanning lines is unreadable in a log line, which is now its only destination.
			name:          "a multi-line body is collapsed to one line",
			status:        http.StatusBadRequest,
			body:          "line one\nline two\n\tline three",
			wantInSnippet: []string{"line one line two line three"},
			absentSnippet: []string{"\n"},
		},
		{
			name:          "an oversized body is truncated and marked",
			status:        http.StatusBadRequest,
			body:          strings.Repeat("x", maxErrorBodyBytes+500),
			wantInSnippet: []string{"[truncated]"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := clientFromSpec(t, patchSpec())
			client.Server = srv.URL
			allowServer(t, client)

			_, err := client.Call(context.Background(), srv.Client(), "/things",
				&RequestConfiguration{Method: http.MethodPatch, Body: map[string]any{"a": "b"}})
			require.Error(t, err, "a rejected status must still be an error")

			msg := err.Error()
			snippet := VendorBodySnippet(err)

			// OUR OWN WORDS ARE STILL THERE. Without this the test passes against an error that says
			// nothing at all, which would be a worse regression than the one it guards.
			assert.Contains(t, msg, fmt.Sprintf("%d", tc.status),
				"the error a reconciler surfaces must still name the status code: that is our text, not "+
					"the vendor's, and it is the minimum an operator needs to classify the failure")

			for _, want := range tc.wantInSnippet {
				assert.Contains(t, snippet, want,
					"the vendor's explanation must still be REACHABLE via VendorBodySnippet -- #433 "+
						"relocated it, and discarding it would re-create #334's 34-minute investigation")
			}
			for _, absent := range tc.absentSnippet {
				assert.NotContains(t, snippet, absent, "this would be an unreadable fragment in a log line")
			}

			// THE #433 PROPERTY. The vendor's text must not be in the string that reaches a condition.
			if snippet != "" {
				assert.NotContains(t, msg, snippet,
					"the vendor's response text is in err.Error(), so it reaches the Synced condition "+
						"message (and Ready's, under unstructured-runtime) where anyone with `get` on the "+
						"resource can read it. It must be reachable only through VendorBodySnippet")
			}
		})
	}
}

// countingReader records how many bytes were actually pulled from the body.
type countingReader struct {
	remaining int
	read      int
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > c.remaining {
		n = c.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'y'
	}
	c.remaining -= n
	c.read += n
	return n, nil
}

func (c *countingReader) Close() error { return nil }

// TestErrorBodyReadIsBounded asserts BYTES READ, not message length.
//
// My first version of this asserted the length of the resulting error string, and I mutated to check it:
// swapping io.LimitReader for io.ReadAll COMPILED AND WAS NOT CAUGHT. Of course it wasn't -- the snippet is
// truncated to maxErrorBodyBytes afterwards either way, so a slurp-then-truncate produces a
// byte-for-byte identical message. The test comment had even named that exact risk before the assertion
// failed to address it.
//
// So this calls errorBodySnippet directly with a reader that counts. An unbounded read pulls all 5 MiB; a
// bounded one pulls maxErrorBodyBytes plus the single probe byte that detects truncation. Nothing else
// distinguishes them, which is why the earlier assertion could not.
func TestErrorBodyReadIsBounded(t *testing.T) {
	const bodySize = 5 * 1024 * 1024 // 5 MiB: a vendor having a bad day, or a hostile one
	r := &countingReader{remaining: bodySize}

	snippet := errorBodySnippet(r)

	assert.LessOrEqual(t, r.read, maxErrorBodyBytes+1,
		"the read must be bounded by maxErrorBodyBytes (+1 to detect truncation); reading %d bytes means an untrusted body sets the limit", r.read)
	assert.Less(t, r.read, bodySize,
		"an unbounded read would have pulled the whole body")
	assert.Contains(t, snippet, "[truncated]",
		"and the caller must be told the vendor's answer was cut")
}

// --- #288, second half: the Content-Type must come from the document ---

func patchSpecWithMedia(media string) string {
	return `openapi: 3.0.3
info: {title: t, version: 1.0.0}
servers: [{url: "https://api.example.com"}]
paths:
  /things:
    patch:
      requestBody:
        content:
          ` + media + `:
            schema:
              type: object
      responses:
        "200": {description: ok}
`
}

// TestContentTypeComesFromTheDocument asserts the header a SERVER receives, through the real Call method.
//
// The defect this closes was created by fixing half of a matched pair: 0.42.0 made the body SCHEMA come from
// the declared media type and left the header pinned to application/json, so RDC built a correct patch body
// and labelled it as a plain JSON object. Right body, wrong label -- and correct-looking at every layer
// inside this repo, which is why the assertion has to be on what leaves it.
func TestContentTypeComesFromTheDocument(t *testing.T) {
	cases := []struct {
		name            string
		media           string
		overrideHeaders map[string]string
		wantContentType string
	}{
		{
			// The motivating case: a JSON Patch document.
			name:            "a declared json-patch media type reaches the header",
			media:           "application/json-patch+json",
			wantContentType: "application/json-patch+json",
		},
		{
			name:            "a declared application/json is unchanged",
			media:           "application/json",
			wantContentType: "application/json",
		},
		{
			name:            "merge-patch is carried verbatim",
			media:           "application/merge-patch+json",
			wantContentType: "application/merge-patch+json",
		},
		{
			// An explicit verbsDescription[].headers entry is the author's override for a document that
			// declares the wrong thing, and must still win. It is applied after the derived value.
			name:            "an explicit header override still wins",
			media:           "application/json-patch+json",
			overrideHeaders: map[string]string{"Content-Type": "application/vnd.api+json"},
			wantContentType: "application/vnd.api+json",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got <- r.Header.Get("Content-Type")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			client := clientFromSpec(t, patchSpecWithMedia(tc.media))
			client.Server = srv.URL
			allowServer(t, client)

			_, err := client.Call(context.Background(), srv.Client(), "/things",
				&RequestConfiguration{
					Method:  http.MethodPatch,
					Body:    map[string]any{"a": "b"},
					Headers: tc.overrideHeaders,
				})
			require.NoError(t, err)

			assert.Equal(t, tc.wantContentType, <-got,
				"the label a server receives must match what the document declares, not what we assume")
		})
	}
}

// TestContentTypeFallsBackWhenUndiscoverable pins that an unreadable or body-less operation still sends a
// usable label rather than an empty one.
//
// An empty Content-Type on a bodied request is worse than a wrong guess: many servers reject it outright,
// and it would turn a document this code cannot fully read into an unsendable request.
func TestContentTypeFallsBackWhenUndiscoverable(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	// A document whose PATCH declares no requestBody at all: bodyMediaType returns "" and the caller must
	// fall back rather than send nothing.
	spec := `openapi: 3.0.3
info: {title: t, version: 1.0.0}
servers: [{url: "https://api.example.com"}]
paths:
  /things:
    patch:
      responses:
        "200": {description: ok}
`
	client := clientFromSpec(t, spec)
	client.Server = srv.URL
	allowServer(t, client)

	_, err := client.Call(context.Background(), srv.Client(), "/things",
		&RequestConfiguration{Method: http.MethodPatch, Body: map[string]any{"a": "b"}})
	require.NoError(t, err)

	assert.Equal(t, "application/json", <-got,
		"an undiscoverable media type must fall back to the previous unconditional default, not to empty")
}
