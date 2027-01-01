//go:build unit || integration

package restResources

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

func conflictErr(code int, body string) error {
	return fmt.Errorf("creating: %w", &restclient.StatusError{StatusCode: code, BodySnippet: body})
}

func notReleasedOnly() []getter.ConflictNotCreatedMatcher {
	return []getter.ConflictNotCreatedMatcher{{Path: ".typeKey", Equals: []string{"FeedNotReleasedException"}}}
}

// THE THREE REAL SIBLINGS, measured on an Azure DevOps organization. All three arrive as 409 with the same
// top-level `typeKey`; only the first means nothing was created. A matcher configured for it must classify
// it and must NOT classify the other two, because classifying "it exists" as "nothing created" retries
// the create and duplicates (the risk #676 measured with six 409s).
func TestConflictNotCreatedClassifiesOnlyTheNamedSibling(t *testing.T) {
	t.Attr("okf-feature", "refused-create-retry")
	body := func(typeKey string) string {
		return `{"typeKey": "` + typeKey + `", "message": "The feed name 'x' is currently reserved because a feed with that name was either recently renamed or is in the recycle bin."}`
	}
	cases := []struct {
		typeKey string
		want    bool
	}{
		{"FeedNotReleasedException", true},
		{"FeedNameAlreadyExistsException", false},
		{"EnvironmentExistsException", false},
	}
	for _, c := range cases {
		t.Run(c.typeKey, func(t *testing.T) {
			got := conflictBodyShowsNotCreated(notReleasedOnly(), http.StatusConflict, conflictErr(409, body(c.typeKey)), logging.NewNopLogger())
			assert.Equal(t, c.want, got)
		})
	}
}

// EXACTNESS: every near-miss of the configured value is a miss. These are the shapes a prefix, substring,
// case-insensitive or trimmed comparison would wrongly accept.
func TestConflictNotCreatedIsExactEquality(t *testing.T) {
	for _, v := range []string{
		"FeedNotReleased",                  // prefix of the value
		"FeedNotReleasedException2",        // value is a prefix of it
		"XFeedNotReleasedException",        // value is a suffix of it
		"feednotreleasedexception",         // case
		"FeedNotReleasedException ",        // trailing space
		"FeedNotReleasedException|Another", // alternation
		"Feed.*Exception",                  // regex-looking
		"",
	} {
		body := fmt.Sprintf(`{"typeKey": %q}`, v)
		assert.False(t, conflictBodyShowsNotCreated(notReleasedOnly(), 409, conflictErr(409, body), logging.NewNopLogger()), "value %q", v)
	}
	// A configured value that merely looks like a pattern is compared literally.
	pat := []getter.ConflictNotCreatedMatcher{{Path: ".typeKey", Equals: []string{"Feed.*"}}}
	assert.False(t, conflictBodyShowsNotCreated(pat, 409, conflictErr(409, `{"typeKey":"FeedNotReleasedException"}`), logging.NewNopLogger()))
	assert.True(t, conflictBodyShowsNotCreated(pat, 409, conflictErr(409, `{"typeKey":"Feed.*"}`), logging.NewNopLogger()))
}

// THE 409 GATE LIVES IN CODE. The very body that matches on a 409 must not classify under any other status,
// above all a 5xx, where the vendor may have committed and lost the acknowledgement.
func TestConflictNotCreatedIsConsultedOnlyOnA409(t *testing.T) {
	t.Attr("okf-feature", "refused-create-retry")
	body := `{"typeKey": "FeedNotReleasedException"}`
	require.True(t, conflictBodyShowsNotCreated(notReleasedOnly(), 409, conflictErr(409, body), logging.NewNopLogger()),
		"control: the same body classifies on a 409")
	for _, code := range []int{0, 200, 201, 400, 404, 422, 500, 502, 503, 504} {
		assert.False(t, conflictBodyShowsNotCreated(notReleasedOnly(), code, conflictErr(code, body), logging.NewNopLogger()), "status %d", code)
	}
}

// Unreadable means NO MATCH, the direction that costs an existence check rather than a duplicate.
func TestConflictNotCreatedUnreadableBodiesNeverMatch(t *testing.T) {
	good := `{"typeKey": "FeedNotReleasedException"}`
	cases := map[string]error{
		"truncated":        conflictErr(409, good+" [truncated]"),
		"truncated json":   conflictErr(409, `{"typeKey": "FeedNotReleasedException", "message": "aaaa [truncated]`),
		"not json":         conflictErr(409, "FeedNotReleasedException"),
		"html":             conflictErr(409, "<html>FeedNotReleasedException</html>"),
		"empty":            conflictErr(409, ""),
		"two documents":    conflictErr(409, good+good),
		"trailing garbage": conflictErr(409, good+" x"),
		"not a status err": fmt.Errorf("plain"),
		"nil":              nil,
		"array":            conflictErr(409, `["FeedNotReleasedException"]`),
		"value not string": conflictErr(409, `{"typeKey": 5}`),
		"value is object":  conflictErr(409, `{"typeKey": {"a": "FeedNotReleasedException"}}`),
		"path missing":     conflictErr(409, `{"other": "FeedNotReleasedException"}`),
		"nested not top":   conflictErr(409, `{"a": {"typeKey": "FeedNotReleasedException"}}`),
	}
	for name, err := range cases {
		t.Run(name, func(t *testing.T) {
			assert.False(t, conflictBodyShowsNotCreated(notReleasedOnly(), 409, err, logging.NewNopLogger()))
		})
	}
}

func TestConflictNotCreatedPathsAndAnyEntryMatches(t *testing.T) {
	m := []getter.ConflictNotCreatedMatcher{
		{Path: ".typeKey", Equals: []string{"A"}},
		{Path: ".error.code", Equals: []string{"X", "Reserved"}},
	}
	assert.True(t, conflictBodyShowsNotCreated(m, 409, conflictErr(409, `{"error": {"code": "Reserved"}}`), logging.NewNopLogger()), "nested path, second value")
	assert.True(t, conflictBodyShowsNotCreated(m, 409, conflictErr(409, `{"typeKey": "A", "error": {"code": "no"}}`), logging.NewNopLogger()), "any entry is enough")
	assert.False(t, conflictBodyShowsNotCreated(m, 409, conflictErr(409, `{"typeKey": "B", "error": {"code": "no"}}`), logging.NewNopLogger()))
	// "Absent field = nil = today's behaviour": no matchers, no classification, whatever the body says.
	assert.False(t, conflictBodyShowsNotCreated(nil, 409, conflictErr(409, `{"typeKey": "A"}`), logging.NewNopLogger()))
	assert.False(t, conflictBodyShowsNotCreated([]getter.ConflictNotCreatedMatcher{}, 409, conflictErr(409, `{"typeKey": "A"}`), logging.NewNopLogger()))
}

// createNotCommitted is what both create paths call. It must leave the unconfigured world exactly as it
// was, and the matcher must be read from the verb of the ACTION asked for.
func TestCreateNotCommittedDefaultsAndVerbSelection(t *testing.T) {
	mg := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "Feed", "metadata": map[string]interface{}{"name": "f"}}}
	body := conflictErr(409, `{"typeKey": "FeedNotReleasedException"}`)
	verbs := []getter.VerbsDescription{
		{Action: "create", ConflictNotCreated: notReleasedOnly()},
		{Action: "dispatch"},
	}
	log := logging.NewNopLogger()

	assert.True(t, createNotCommitted(context.Background(), verbs, "create", 409, body, mg, log), "declared on create")
	assert.False(t, createNotCommitted(context.Background(), verbs, "dispatch", 409, body, mg, log), "dispatch declares nothing")
	assert.False(t, createNotCommitted(context.Background(), []getter.VerbsDescription{{Action: "create"}}, "create", 409, body, mg, log),
		"a 409 is never classified by default")
	assert.False(t, createNotCommitted(context.Background(), nil, "create", 409, body, mg, log), "no verbs at all")

	// The pre-existing set is untouched, with or without a declaration, and nothing else becomes true.
	for code := 100; code < 600; code++ {
		if code == http.StatusConflict {
			continue // the one status a declaration may narrow; asserted above
		}
		want := createRefusedWithoutCreating(code)
		assert.Equal(t, want, createNotCommitted(context.Background(), verbs, "create", code, body, mg, log), "status %d", code)
	}
}

// The unclassified-409 line points at the knob and never echoes vendor text.
func TestUnclassified409LogLineIsOursAlone(t *testing.T) {
	b, err := os.ReadFile("conflict_not_created.go")
	require.NoError(t, err)
	src := string(b)
	i := strings.Index(src, `log.Info("The create was answered 409`)
	require.NotEqual(t, -1, i, "the INFO line is gone")
	line := src[i : i+strings.Index(src[i:], "return false")]
	assert.Contains(t, line, "conflictNotCreated")
	assert.NotContains(t, line, "BodySnippet")
	assert.NotContains(t, line, "VendorBodySnippet")
}

// A SOURCE-LEVEL SEAM ASSERTION, because a behavioural test cannot reach the two create paths without the
// HTTP machinery, and an uncalled classifier passes every other check. Each seam must go through
// createNotCommitted with ITS OWN action, and the old status-only call must not come back.
func TestBothCreateSeamsConsultTheDeclaredMatchers(t *testing.T) {
	b, err := os.ReadFile("restResources.go")
	require.NoError(t, err)
	src := string(b)
	require.Contains(t, src, "func NewHandler(", "control: this is restResources.go")
	assert.Equal(t, 1, strings.Count(src, `createNotCommitted(ctx, clientInfo.Resource.VerbsDescription, string(apiaction.Create), code, err, mg, log)`))
	assert.Equal(t, 1, strings.Count(src, `createNotCommitted(ctx, clientInfo.Resource.VerbsDescription, string(apiaction.Dispatch), code, derr, mg, log)`))
	assert.NotContains(t, src, "; createRefusedWithoutCreating(code)", "a seam went back to classifying by status alone")
}
