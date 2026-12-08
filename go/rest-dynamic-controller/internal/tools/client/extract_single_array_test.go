package restclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1223: a body that is an object with exactly one array property used to be unwrapped to that
// array whatever it held, so an object carrying a list of tags was read as a collection of strings, no
// identifier could match, and findby reported not-found (which the reconciler acts on by creating).
//
// These arms go through FindBy against an httptest vendor and assert on what FindBy RETURNS, not on an
// intermediate map.

func findByAgainst(t *testing.T, body, itemsPath string) (Response, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	client := pagedClient(t, srv.URL, "widget")
	return client.FindBy(context.Background(), srv.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, &getter.VerbsDescription{ItemsPath: itemsPath})
}

// SCALAR ARM: the object is the item. `name` is a field the object has and the array does not.
func TestFindByOneScalarArrayIsAFieldOfTheItem(t *testing.T) {
	resp, err := findByAgainst(t, `{"name":"widget","id":"7","topics":["a","b"]}`, "")
	require.NoError(t, err, "the object must be matchable on its own identifier")
	got, ok := resp.ResponseBody.(map[string]interface{})
	require.True(t, ok, "got %T", resp.ResponseBody)
	assert.Equal(t, "widget", got["name"])
	assert.Equal(t, "7", got["id"])
}

// OBJECT ARM: undecidable, so an explicit error naming the remedy -- never a silent not-found.
func TestFindByOneObjectArrayWithoutItemsPathIsRefused(t *testing.T) {
	_, err := findByAgainst(t, `{"items":[{"name":"widget"}],"total":1}`, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "itemsPath")
	var se *StatusError
	assert.False(t, errors.As(err, &se), "must not read as a vendor or synthesised not-found")
}

// The declared itemsPath still resolves the same shape.
func TestFindByOneObjectArrayWithItemsPathMatches(t *testing.T) {
	resp, err := findByAgainst(t, `{"items":[{"name":"widget"}],"total":1}`, "items")
	require.NoError(t, err)
	assert.Equal(t, "widget", resp.ResponseBody.(map[string]interface{})["name"])
}

// THE BODY-TYPE BRANCH STILL WINS: a response that IS a JSON array is unaffected, with no itemsPath.
func TestFindByBareArrayIsUnaffected(t *testing.T) {
	resp, err := findByAgainst(t, `[{"name":"other"},{"name":"widget"}]`, "")
	require.NoError(t, err)
	assert.Equal(t, "widget", resp.ResponseBody.(map[string]interface{})["name"])

	items, err := ExtractItemsFromResponse([]interface{}{"a", "b"}, "")
	require.NoError(t, err)
	assert.Equal(t, []interface{}{"a", "b"}, items, "a bare array of scalars is the collection itself")
}

func TestExtractItemsFromResponseSingleArrayRules(t *testing.T) {
	obj := map[string]interface{}{"name": "w", "topics": []interface{}{"a", "b"}}
	got, err := ExtractItemsFromResponse(obj, "")
	require.NoError(t, err)
	assert.Equal(t, []interface{}{obj}, got)

	// Numbers and booleans are scalars too.
	obj2 := map[string]interface{}{"name": "w", "ports": []interface{}{float64(80), true}}
	got, err = ExtractItemsFromResponse(obj2, "")
	require.NoError(t, err)
	assert.Equal(t, []interface{}{obj2}, got)

	// An EMPTY single array stays an empty collection: no element says scalar vs object.
	got, err = ExtractItemsFromResponse(map[string]interface{}{"items": []interface{}{}}, "")
	require.NoError(t, err)
	assert.Equal(t, []interface{}{}, got)

	// Mixed content is not provably scalar.
	_, err = ExtractItemsFromResponse(map[string]interface{}{"x": []interface{}{"a", map[string]interface{}{}}}, "")
	require.Error(t, err)

	// Two arrays still refuse, with the same itemsPath remedy.
	_, err = ExtractItemsFromResponse(map[string]interface{}{"a": []interface{}{"x"}, "b": []interface{}{"y"}}, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "itemsPath")
}
