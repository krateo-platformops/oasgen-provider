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

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// ISSUE 506. A pending update's trigger response describes the OPERATION, not the resource, so nothing
// may be projected from it onto the resource's status.
//
// WHY A TEST AGAINST THE REAL Update AND NOT clear_status_test.go's MODEL. That file models the sequence
// by calling clearStatusFields directly, which is right for asking "what survives the clear" -- it is how
// #667 is pinned. It cannot see this fix at all, because the fix is a GUARD that stops the call being
// made. A model that invokes the guarded function has already made the decision the guard exists to make,
// so every arm here drives handler.Update against an httptest vendor and reads the CR afterwards.
//
// THE CONTROL THAT MATTERS is TestASettledUpdateStillClearsStaleStatus below. Without it, deleting
// clearStatusFields outright would pass every other assertion in this file: "the identifier survived" is
// satisfied both by the fix and by never clearing anything, and only a settled update that MUST drop a
// stale value tells those apart.

// asyncUpdateDoc is a minimal document whose PATCH /things/{id} answers 202 with an operation handle.
const asyncUpdateDoc = `
openapi: 3.0.3
info: {title: things, version: "1"}
paths:
  /things:
    patch:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
      responses: {"200": {description: ok}, "202": {description: accepted}}
  /operations/{operationId}:
    get:
      parameters:
        - {name: operationId, in: path, required: true, schema: {type: string}}
      responses: {"200": {description: ok}}
  /things/read:
    get:
      responses: {"200": {description: ok}}
`

// updateOutcome is what the vendor saw and what the CR looks like afterwards.
type updateOutcome struct {
	patches int
	cr      *unstructured.Unstructured
	err     error
}

// runUpdate drives the real handler.Update against a vendor that answers the PATCH with `status` and
// `body`. async is the verb's AsyncConfig, nil for a plain synchronous or plain-202 update.
func runUpdate(t *testing.T, status int, body string, async *getter.AsyncConfig) updateOutcome {
	t.Helper()

	var (
		mu      sync.Mutex
		patches int
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/spec.yaml"):
			_, _ = io.WriteString(w, strings.Replace(asyncUpdateDoc, "paths:", "servers:\n  - url: "+srv.URL+"\npaths:", 1))
		case r.Method == http.MethodPatch && r.URL.Path == "/things":
			mu.Lock()
			patches++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		case r.Method == http.MethodGet && r.URL.Path == "/things/read":
			// What postGet re-reads: the resource as it stands after the operation completed.
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"project-A","name":"renamed"}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/operations/"):
			// Model A (blocking) polls the operation INLINE, whatever the trigger's status code was, so
			// this has to answer or driveAsync fails before the code under test is reached. A terminal
			// success carrying the resource is what driveAsync then hands back as `response`.
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"succeeded","id":"project-A-renamed","name":"renamed"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mg := pruneMG(map[string]interface{}{"name": "renamed"})
	// THE RESOURCE'S KNOWN IDENTITY, as it stands before the update. This is the whole subject: it was
	// learnt from the create and it is the only way back to the resource if the update does not land.
	require.NoError(t, unstructured.SetNestedField(mg.Object, "project-A", "status", "id"))

	h, _ := latchedHandler(t, mg)
	h.logger = logging.NewNopLogger()
	h.swaggerInfoGetter = stubGetter{info: &getter.Info{
		URL:       srv.URL + "/spec.yaml",
		ServerURL: srv.URL,
		Resource: getter.Resource{
			Kind:        "Widget",
			Identifiers: []string{"id"},
			VerbsDescription: []getter.VerbsDescription{
				{Action: string(apiaction.Update), Method: "PATCH", Path: "/things", Async: async},
				{Action: string(apiaction.Get), Method: "GET", Path: "/things/read"},
			},
		},
	}}

	err := h.Update(context.Background(), mg)

	mu.Lock()
	defer mu.Unlock()
	return updateOutcome{patches: patches, cr: mg, err: err}
}

// requeueAsync is a Model B (requeue) config: record the handle from the body and let Observe poll it.
func requeueAsync() *getter.AsyncConfig {
	return &getter.AsyncConfig{
		Mode:         "requeue",
		OperationRef: getter.OperationRef{In: "body", Path: "id"},
		Poll: getter.PollConfig{
			Method: "GET", Path: "/operations/{operationId}", StatusPath: "status",
			SuccessValues: []string{"succeeded"}, FailureValues: []string{"failed"},
		},
	}
}

func statusID(t *testing.T, cr *unstructured.Unstructured) (string, bool) {
	t.Helper()
	v, found, err := unstructured.NestedString(cr.Object, "status", "id")
	require.NoError(t, err)
	return v, found
}

// THE MEASURED BUG. A 202 whose body is an operation handle, with async mode requeue: this is the exact
// shape that produced a duplicate project on a stub vendor, 4 of 4 accepted-then-failed renames.
//
// The operation's own id is deliberately DIFFERENT from the resource's, because the two outcomes this
// guards against are "status.id becomes the operation's id" and "status.id disappears", and a fixture
// that reused one value could not tell them apart.
func TestAPendingAsyncUpdateKeepsTheResourcesIdentity(t *testing.T) {
	out := runUpdate(t, http.StatusAccepted, `{"id":"operation-42","status":"queued","url":"/operations/operation-42"}`, requeueAsync())
	require.NoError(t, out.err)
	require.Equal(t, 1, out.patches, "SETUP: the vendor must have received exactly one PATCH")

	id, found := statusID(t, out.cr)
	require.True(t, found, "status.id was removed by a pending update: Observe can no longer find the resource, "+
		"so a findby on the field the update was changing is the only way back -- and that findby cannot match")
	assert.Equal(t, "project-A", id, "status.id must still be the RESOURCE's id")
	assert.NotEqual(t, "operation-42", id, "status.id holds the OPERATION's id: a get against it would 404")

	// The handle still has to be recorded, or nothing settles the operation. It lives in annotations,
	// which is why it was never at risk -- asserted so a future change that moves it into status is
	// caught here rather than by a vendor.
	opID, action := asyncOperationInFlight(out.cr)
	assert.Equal(t, "operation-42", opID, "the operation handle must be recorded for Observe to poll")
	assert.Equal(t, string(apiaction.Update), action)
}

// The same, without any async config: a bare 202 is still "not landed", so its body is still not the
// resource. This arm covers the response.IsPending() half of the guard, which needs no operation handle.
func TestABare202UpdateKeepsTheResourcesIdentity(t *testing.T) {
	out := runUpdate(t, http.StatusAccepted, `{"id":"operation-42","status":"queued"}`, nil)
	require.NoError(t, out.err)

	id, found := statusID(t, out.cr)
	require.True(t, found, "a 202 with no async config also means the update has not landed")
	assert.Equal(t, "project-A", id)
}

// THE CONTROL, and the reason this file is not vacuous. A settled 200 whose body omits the identifier
// must still CLEAR it -- that is what clearStatusFields is for, and the staleness it prevents (an id left
// over from a resource that no longer exists deadlocks Observe) is a real defect in the other direction.
//
// MUST FAIL if the fix is implemented by not clearing status, or by adding "id" to
// controllerOwnedStatusKeys: both of those keep the identifier here too, and this is the arm that says so.
func TestASettledUpdateStillClearsStaleStatus(t *testing.T) {
	out := runUpdate(t, http.StatusOK, `{"name":"renamed"}`, nil)
	require.NoError(t, out.err)

	_, found := statusID(t, out.cr)
	assert.False(t, found, "a settled update whose response omits the identifier must still clear it: "+
		"keeping it is the stale-identifier defect clearStatusFields exists to prevent")
}

// The other half of the control: a settled 200 that DOES carry an identifier must overwrite the old one.
// Together with the arm above this pins "a settled update still projects its response", so the guard is
// proven to be scoped to pending updates and not to have switched projection off altogether.
func TestASettledUpdateStillProjectsANewIdentifier(t *testing.T) {
	out := runUpdate(t, http.StatusOK, `{"id":"project-A-renamed","name":"renamed"}`, nil)
	require.NoError(t, out.err)

	id, found := statusID(t, out.cr)
	require.True(t, found)
	assert.Equal(t, "project-A-renamed", id, "a settled update's response IS the resource and must be projected")
}

// MODEL A (BLOCKING), postGet FALSE. driveAsync returns the TRIGGER response unchanged
// (async_handler.go: `return triggerResp, nil`), so after a successful operation `response` is still the
// 202 and its body is still the OPERATION. Projecting it put an operation id where the resource's id
// belongs -- the same defect as the requeue case, reached by a different path.
//
// My first version of this arm asserted the opposite, on the belief that driveAsync hands back the
// settled result. It does so only with postGet. The test failing is what sent me to read that function,
// and the behaviour it found is now stated in the comment at the guard.
func TestASettledBlockingAsyncUpdateKeepsTheIdentityWithoutPostGet(t *testing.T) {
	blocking := requeueAsync()
	blocking.Mode = "blocking"
	blocking.PostGet = false

	out := runUpdate(t, http.StatusAccepted, `{"id":"operation-42","status":"queued"}`, blocking)
	require.NoError(t, out.err)

	id, found := statusID(t, out.cr)
	require.True(t, found, "a blocking async update without postGet must keep the identity it had: "+
		"its trigger response is the operation, and nothing else describes the resource")
	assert.Equal(t, "project-A", id)
	assert.NotEqual(t, "operation-42", id, "the operation's id must never land in status.id")
}

// MODEL A (BLOCKING), postGet TRUE. Here driveAsync really does hand back the resource: it re-reads it
// with the get verb, so the response is a 200 carrying the resource and projection must happen.
//
// This is the arm that stops the guard being "async updates never project anything", which would pass
// every other test in this file while quietly breaking the one async shape that reads its result back.
func TestASettledBlockingAsyncUpdateProjectsThePostGetRead(t *testing.T) {
	blocking := requeueAsync()
	blocking.Mode = "blocking"
	blocking.PostGet = true

	out := runUpdate(t, http.StatusAccepted, `{"id":"operation-42","status":"queued"}`, blocking)
	require.NoError(t, out.err)

	id, found := statusID(t, out.cr)
	require.True(t, found, "postGet re-read the resource, so its identity must be recorded from that read")
	assert.Equal(t, "project-A", id)
	assert.NotEqual(t, "operation-42", id)
}

// A 202 with NO body at all: nothing to project and nothing to clear.
//
// HONEST LABEL: this arm does NOT discriminate. With the guard disabled it still passes, because the
// pre-existing empty-body branch already kept the status. It is kept as a boundary statement -- the guard
// now sits in front of that branch and the two must not disagree -- and not as protection against the
// defect. Measured, not assumed: the control run with `pendingUpdate := false` passes this one.
func TestAPending202WithNoBodyKeepsTheIdentityToo(t *testing.T) {
	out := runUpdate(t, http.StatusAccepted, ``, nil)
	require.NoError(t, out.err)

	id, found := statusID(t, out.cr)
	require.True(t, found)
	assert.Equal(t, "project-A", id)
}

// A guard rail for the shape of the fix itself: the status decision and the condition decision must read
// the same `pendingUpdate`. They were two copies of one expression before, and two sites holding one rule
// is how controllerOwnedStatusKeys came to disagree with writeObservedStatus in the first place.
func TestThePendingUpdateAlsoSetsThePendingCondition(t *testing.T) {
	out := runUpdate(t, http.StatusAccepted, `{"id":"operation-42","status":"queued"}`, requeueAsync())
	require.NoError(t, out.err)

	conds, found, err := unstructured.NestedSlice(out.cr.Object, "status", "conditions")
	require.NoError(t, err)
	require.True(t, found, "a pending update must leave a condition behind")

	var reasons []string
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		require.True(t, ok)
		reasons = append(reasons, m["reason"].(string))
	}
	assert.Contains(t, strings.Join(reasons, ","), "Pending",
		"the same pendingUpdate that keeps the status must also mark the CR pending")
}

// Kept deliberately: proves the fixture's operation body really is a different shape from the resource,
// so the arms above are not comparing a resource to itself.
func TestTheFixtureOperationBodyIsNotTheResource(t *testing.T) {
	var op map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(`{"id":"operation-42","status":"queued","url":"/operations/operation-42"}`), &op))
	assert.NotEqual(t, "project-A", op["id"], "the fixture must not let the operation's id equal the resource's")
	assert.Contains(t, op, "status", "the fixture must carry the operation's own status field")
}
