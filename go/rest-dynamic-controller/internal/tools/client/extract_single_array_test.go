package restclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1223: a body that is an object with exactly one array property used to be unwrapped to that
// array whatever it held. An object carrying a list of tags, or a resource carrying a child collection,
// was read as the collection, no identifier could match, and findby reported not-found (which the
// reconciler acts on by creating).
//
// The rule: scalar items -> the object is the item; object items -> the object is the item only when it
// carries EVERY declared identifier itself, otherwise the array is unwrapped as before.
//
// The FindBy arms assert on what FindBy RETURNS from an httptest vendor, not on an intermediate map.

func findByAgainst(t *testing.T, body string) (Response, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	client := pagedClient(t, srv.URL, "widget") // identifier: name, wanted value "widget"
	return client.FindBy(context.Background(), srv.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, &getter.VerbsDescription{})
}

// ARM 1, wrapper envelope: the envelope has no `name`, so the array is the collection.
func TestFindByWrapperEnvelopeIsUnwrapped(t *testing.T) {
	t.Attr("okf-feature", "findby-search")
	resp, err := findByAgainst(t, `{"total":2,"values":[{"id":"1","name":"other"},{"id":"2","name":"widget"}]}`)
	require.NoError(t, err)
	assert.Equal(t, "2", resp.ResponseBody.(map[string]interface{})["id"])
}

// ARM 2, the envelope IS the item: it carries the identifier itself and its array is a child collection.
// Before the fix this unwrapped to subnets[0], which has no `name`, and findby reported not-found.
func TestFindByEnvelopeThatCarriesTheIdentifierIsTheItem(t *testing.T) {
	resp, err := findByAgainst(t, `{"id":"vpc-7","name":"widget","subnets":[{"id":"s1","cidr":"10.0.0.0/24"}]}`)
	require.NoError(t, err, "the VPC must match on its own name")
	got := resp.ResponseBody.(map[string]interface{})
	assert.Equal(t, "vpc-7", got["id"], "the item is the envelope, not subnets[0]")
	assert.Equal(t, "widget", got["name"])
}

// ARM 3, scalar items: the array is a field, whatever the identifiers say.
func TestFindByScalarArrayIsAFieldOfTheItem(t *testing.T) {
	resp, err := findByAgainst(t, `{"name":"widget","id":"7","topics":["a","b"]}`)
	require.NoError(t, err)
	assert.Equal(t, "7", resp.ResponseBody.(map[string]interface{})["id"])

	// The brief's shape: no identifier on the envelope, still never unwrapped to a list of strings.
	items, err := ExtractItemsFromResponseFor(map[string]interface{}{"total": float64(1), "values": []interface{}{"allow-ssh"}}, "", []string{"name"})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "allow-ssh", items[0].(map[string]interface{})["values"].([]interface{})[0])
}

// ARM 4, no identifiers: "every identifier present" is vacuously true over nothing, so the guard must
// unwrap, not claim the envelope.
func TestNoIdentifiersNeverClaimsTheEnvelope(t *testing.T) {
	a := map[string]interface{}{"id": "1", "name": "x"}
	b := map[string]interface{}{"id": "2", "name": "y"}
	body := map[string]interface{}{"total": float64(2), "values": []interface{}{a, b}}
	for _, ids := range [][]string{nil, {}} {
		items, err := ExtractItemsFromResponseFor(body, "", ids)
		require.NoError(t, err)
		assert.Equal(t, []interface{}{a, b}, items)
	}
}

func TestExtractItemsFromResponseForSingleArrayRules(t *testing.T) {
	child := map[string]interface{}{"id": "s1"}
	vpc := map[string]interface{}{"id": "vpc-7", "name": "prod", "subnets": []interface{}{child}}

	// Partial overlap is not evidence of identity.
	items, err := ExtractItemsFromResponseFor(vpc, "", []string{"name", "arn"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{child}, items)

	// Every identifier present -> the envelope, including a dotted one.
	nested := map[string]interface{}{"metadata": map[string]interface{}{"name": "prod"}, "xs": []interface{}{child}}
	items, err = ExtractItemsFromResponseFor(nested, "", []string{"metadata.name"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{nested}, items)

	// An EMPTY array: a resource with no children is still the item; a wrapper with no items is empty.
	empty := map[string]interface{}{"name": "prod", "subnets": []interface{}{}}
	items, err = ExtractItemsFromResponseFor(empty, "", []string{"name"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{empty}, items)
	items, err = ExtractItemsFromResponseFor(map[string]interface{}{"total": float64(0), "values": []interface{}{}}, "", []string{"name"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{}, items)

	// A declared itemsPath is authoritative over the identifiers.
	items, err = ExtractItemsFromResponseFor(vpc, "subnets", []string{"name"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{child}, items)

	// Two arrays still refuse, naming itemsPath.
	_, err = ExtractItemsFromResponseFor(map[string]interface{}{"a": []interface{}{"x"}, "b": []interface{}{"y"}}, "", []string{"name"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "itemsPath")
}

// THE BODY-TYPE BRANCH STILL WINS: a response that IS a JSON array is unaffected.
func TestFindByBareArrayIsUnaffected(t *testing.T) {
	t.Attr("okf-feature", "findby-search")
	resp, err := findByAgainst(t, `[{"name":"other"},{"name":"widget","id":"9"}]`)
	require.NoError(t, err)
	assert.Equal(t, "9", resp.ResponseBody.(map[string]interface{})["id"])

	items, err := ExtractItemsFromResponseFor([]interface{}{"a", "b"}, "", []string{"name"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{"a", "b"}, items)
}
