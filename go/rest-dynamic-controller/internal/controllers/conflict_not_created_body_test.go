//go:build unit || integration

package restResources

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

// A REAL VENDOR SHAPE, used only as a fixture (issue 1317): OpenStack Ironic answers a transient node-lock
// conflict with 409 and nests its fault as JSON ENCODED INSIDE A STRING, with the node UUID and conductor
// host embedded in the message. No exact matcher can name it; a predicate can. Nothing in the controller
// knows this shape -- the predicate below is what an operator would write.
func ironicFault(faultstring string) string {
	return fmt.Sprintf(`{"error_message": "{\"faultcode\": \"Client\", \"faultstring\": \"%s\", \"debuginfo\": null}"}`, faultstring)
}

const nodeLocked = "Node 7f5fd2d8-bdb0-4b4b-9633-d86d8d502f24 is locked by host conductor-1, please retry after the current operation is completed."

func lockedPredicate() *getter.JQProgram {
	return &getter.JQProgram{Inline: `.error_message | fromjson? | .faultstring // "" | test("^Node \\S+ is locked by host \\S+, please retry after the current operation is completed\\.$")`}
}

func evalConflict(prog *getter.JQProgram, code int, body string) bool {
	return conflictPredicateShowsNotCreated(context.Background(), prog, code, conflictErr(code, body), logging.NewNopLogger())
}

// The positive control and, beside it, the arm that matters more: the SAME vendor, the SAME status, the
// SAME faultcode and envelope, but answers that mean the request did something or the resource exists. A
// predicate that could only confirm would be worth less than none; each of these must stay unclassified.
func TestConflictNotCreatedBodyClassifiesOnlyWhatThePredicateAccepts(t *testing.T) {
	t.Attr("okf-feature", "refused-create-retry")
	require.True(t, evalConflict(lockedPredicate(), http.StatusConflict, ironicFault(nodeLocked)),
		"control: the documented 'locked, please retry' answer is classified")

	for name, fault := range map[string]string{
		"already exists":       "A node with name blade-1 already exists.",
		"port exists":          "A port with MAC address 52:54:00:12:34:56 already exists.",
		"wrong state":          "The requested action \"deploy\" can not be performed on node 7f5fd2d8 while it is in state \"active\".",
		"lock text, not start": "Retry later: Node 7f5fd2d8 is locked by host conductor-1, please retry after the current operation is completed.",
		"lock text, trailing":  nodeLocked + " Also something else happened.",
	} {
		t.Run(name, func(t *testing.T) {
			assert.False(t, evalConflict(lockedPredicate(), http.StatusConflict, ironicFault(fault)))
		})
	}
}

// THE 409 GATE IS SHARED. The body the predicate accepts on a 409 must not classify under any other status,
// above all a 5xx, where the vendor may have committed and lost the acknowledgement.
func TestConflictNotCreatedBodyIsConsultedOnlyOnA409(t *testing.T) {
	body := ironicFault(nodeLocked)
	require.True(t, evalConflict(lockedPredicate(), 409, body), "control: the same body classifies on a 409")
	for _, code := range []int{0, 200, 201, 400, 404, 422, 500, 502, 503, 504} {
		assert.False(t, evalConflict(lockedPredicate(), code, body), "status %d", code)
	}
}

// Unreadable means NO MATCH, and the program is not even run: a predicate that accepts EVERYTHING is
// used, so any of these returning true would mean an unreadable body reached the program.
func TestConflictNotCreatedBodyUnreadableBodiesNeverMatch(t *testing.T) {
	always := &getter.JQProgram{Inline: `true`}
	good := ironicFault(nodeLocked)
	require.True(t, evalConflict(always, 409, good), "control: the accept-all predicate does accept a readable body")

	for name, body := range map[string]string{
		"truncated":        good + " [truncated]",
		"not json":         nodeLocked,
		"html":             "<html>" + nodeLocked + "</html>",
		"empty":            "",
		"two documents":    good + good,
		"trailing garbage": good + " x",
	} {
		t.Run(name, func(t *testing.T) {
			assert.False(t, evalConflict(always, 409, body))
		})
	}
	assert.False(t, conflictPredicateShowsNotCreated(context.Background(), always, 409, fmt.Errorf("plain"), logging.NewNopLogger()), "not a status error")
	assert.False(t, conflictPredicateShowsNotCreated(context.Background(), always, 409, nil, logging.NewNopLogger()), "nil error")
}

// A BROKEN PREDICATE IS NO MATCH, never a classification: an error at compile or run time, a non-boolean
// result, and an unresolved module reference all leave the 409 to the existence check.
func TestConflictNotCreatedBodyBrokenPredicatesNeverMatch(t *testing.T) {
	t.Attr("okf-feature", "refused-create-retry")
	body := ironicFault(nodeLocked)
	for name, prog := range map[string]*getter.JQProgram{
		"does not compile":  {Inline: `.error_message | (`},
		"runtime error":     {Inline: `.error_message | fromjson | .faultstring | test("(")`},
		"returns a string":  {Inline: `.error_message`},
		"returns null":      {Inline: `.missing`},
		"returns a number":  {Inline: `1`},
		"unresolved ref":    {Ref: "configmap://ns/name/key"},
		"empty program":     {},
		"fromjson on prose": {Inline: `.error_message | fromjson | fromjson | . == "x"`},
	} {
		t.Run(name, func(t *testing.T) {
			assert.False(t, evalConflict(prog, 409, body))
		})
	}
	assert.False(t, evalConflict(nil, 409, body), "absent field = nil = today's behaviour")
}

// createNotCommitted is what both create paths call. The predicate is read from the verb of the ACTION
// asked for, either form of declaration is enough, and the unconfigured world is unchanged.
func TestCreateNotCommittedConsultsTheBodyPredicate(t *testing.T) {
	mg := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "NodeProvision", "metadata": map[string]interface{}{"name": "n"}}}
	locked := conflictErr(409, ironicFault(nodeLocked))
	exists := conflictErr(409, ironicFault("A node with name blade-1 already exists."))
	ctx := context.Background()
	log := logging.NewNopLogger()

	verbs := []getter.VerbsDescription{
		{Action: "create", ConflictNotCreatedBody: lockedPredicate()},
		{Action: "dispatch"},
	}
	assert.True(t, createNotCommitted(ctx, verbs, "create", 409, locked, mg, log), "declared on create")
	assert.False(t, createNotCommitted(ctx, verbs, "create", 409, exists, mg, log),
		"THE FALSE ARM: the predicate returns false and the outcome does not flip")
	assert.False(t, createNotCommitted(ctx, verbs, "dispatch", 409, locked, mg, log), "dispatch declares nothing")
	assert.False(t, createNotCommitted(ctx, []getter.VerbsDescription{{Action: "create"}}, "create", 409, locked, mg, log),
		"a 409 is never classified by default")

	// Either declaration is enough: an exact matcher that misses does not veto a predicate that matches,
	// and the other way round.
	both := []getter.VerbsDescription{{
		Action:                 "create",
		ConflictNotCreated:     []getter.ConflictNotCreatedMatcher{{Path: ".typeKey", Equals: []string{"Nope"}}},
		ConflictNotCreatedBody: lockedPredicate(),
	}}
	assert.True(t, createNotCommitted(ctx, both, "create", 409, locked, mg, log), "the predicate matches, the matcher does not")
	assert.True(t, createNotCommitted(ctx, both, "create", 409, conflictErr(409, `{"typeKey": "Nope"}`), mg, log),
		"the matcher matches, the predicate does not")

	// The pre-existing set is untouched with a predicate declared, and nothing else becomes true.
	for code := 100; code < 600; code++ {
		if code == http.StatusConflict {
			continue
		}
		assert.Equal(t, createRefusedWithoutCreating(code), createNotCommitted(ctx, verbs, "create", code, locked, mg, log), "status %d", code)
	}
}
