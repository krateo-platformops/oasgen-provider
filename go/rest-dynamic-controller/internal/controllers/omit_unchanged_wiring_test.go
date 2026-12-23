//go:build unit

package restResources

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// THE CALL SITE, ASKED OF THE VENDOR (issue 1314).
//
// omit_unchanged_test.go tests the DECISION in isolation, which cannot tell a decision that is made from
// one that is acted on: a correct fieldsToOmit whose result is never applied to the request body would pass
// every arm there, and so would a build, a vet and a gofmt. So these arms drive the real handler.Update and
// assert on the body the SERVER received -- the one channel that distinguishes "decided to omit" from
// "omitted".
const omitUnchangedDoc = `openapi: 3.0.0
info: {title: t, version: "1"}
paths:
  /things:
    patch:
      operationId: updateThing
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
                size: {type: string}
      responses: {"200": {description: ok}}
`

// omitRun is what the vendor received.
type omitRun struct {
	body map[string]interface{}
	sent bool
	err  error
}

// runOmitUpdate drives handler.Update for a CR whose spec is {name, size}, with `name` declared in
// omitUnchanged. `agreed` is written to the agreement annotation; nil writes none. The applied-spec digests
// are always recorded from the spec itself, so nothing reads as edited since it was applied.
func runOmitUpdate(t *testing.T, agreed []string, editName string) omitRun {
	t.Helper()

	var (
		mu   sync.Mutex
		got  map[string]interface{}
		seen bool
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/spec.yaml"):
			_, _ = io.WriteString(w, strings.Replace(omitUnchangedDoc, "paths:", "servers:\n  - url: "+srv.URL+"\npaths:", 1))
		case r.Method == http.MethodPatch && r.URL.Path == "/things":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			seen = true
			got = map[string]interface{}{}
			_ = json.Unmarshal(raw, &got)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"thing-1","name":"alpha","size":"small"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mg := pruneMG(map[string]interface{}{"name": "alpha", "size": "small"})
	require.NoError(t, unstructured.SetNestedField(mg.Object, "thing-1", "status", "id"))

	// The baseline is taken from the spec AS IT IS NOW, before any edit the arm then makes, so that an
	// edited field genuinely reads as changed-since-applied rather than by construction.
	ann := map[string]string{annotationAppliedSpecDigest: encodeSpecDigests(specFieldDigests(mg))}
	if agreed != nil {
		raw, err := json.Marshal(agreed)
		require.NoError(t, err)
		ann[annotationUpdateAgreedFields] = string(raw)
	}
	mg.SetAnnotations(ann)

	if editName != "" {
		require.NoError(t, unstructured.SetNestedField(mg.Object, editName, "spec", "name"))
	}

	h, _ := latchedHandler(t, mg)
	h.logger = logging.NewNopLogger()
	h.swaggerInfoGetter = stubGetter{info: &getter.Info{
		URL:       srv.URL + "/spec.yaml",
		ServerURL: srv.URL,
		Resource: getter.Resource{
			Kind:        "Widget",
			Identifiers: []string{"id"},
			VerbsDescription: []getter.VerbsDescription{
				{Action: string(apiaction.Update), Method: "PATCH", Path: "/things", OmitUnchanged: []string{"name"}},
			},
		},
	}}

	err := h.Update(context.Background(), mg)
	mu.Lock()
	defer mu.Unlock()
	return omitRun{body: got, sent: seen, err: err}
}

// SUBJECT: an agreed, unchanged, declared field does not reach the vendor.
func TestAnAgreedUnchangedFieldIsLeftOutOfTheUpdateBody(t *testing.T) {
	run := runOmitUpdate(t, []string{"name"}, "")
	require.NoError(t, run.err)
	require.True(t, run.sent, "SETUP: the update was actually sent, so an absent key means omitted and not unsent")

	require.NotContains(t, run.body, "name",
		"the declared field agreed with the vendor and was unchanged, so it must not be in the body")
	require.Contains(t, run.body, "size",
		"CONTROL: the field that was NOT declared still travels -- the omission is scoped to the declaration")
}

// THE DISCRIMINATING CONTROL, one variable away from the subject: with no agreement recorded the SAME
// declaration sends the field. This arm is what makes the one above evidence of the guard rather than of a
// body that never carried `name`.
func TestWithoutARecordedAgreementTheFieldIsStillSent(t *testing.T) {
	run := runOmitUpdate(t, nil, "")
	require.NoError(t, run.err)
	require.True(t, run.sent)

	require.Contains(t, run.body, "name",
		"no Observe has established agreement, so the field must be carried -- unknown means send")
	require.Equal(t, "alpha", run.body["name"])
}

// AN EDITED FIELD IS ALWAYS CARRIED, even while the stale agreement still names it. This is the spec-edit
// path that reaches Update without an Observe, so the agreement record genuinely predates the edit.
func TestAnEditedFieldIsCarriedDespiteAStaleAgreement(t *testing.T) {
	run := runOmitUpdate(t, []string{"name"}, "renamed")
	require.NoError(t, run.err)
	require.True(t, run.sent)

	require.Contains(t, run.body, "name",
		"the edit is the reason this update exists; omitting it would drop the change silently")
	require.Equal(t, "renamed", run.body["name"])
}
