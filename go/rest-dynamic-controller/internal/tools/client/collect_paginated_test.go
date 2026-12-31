package restclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// Tests for the COLLECTING walk (issue 1379), written to the standard this package's
// walkpaginated_arms_test.go sets out: each one must be able to FAIL on the thing it covers. Two mutation
// controls on the extracted WalkPaginated once passed because no test reached the arms at all.
//
// THE DISTINGUISHING ITEM SITS ON THE LAST PAGE in every fixture here, deliberately. A fixture whose
// interesting item is on page one lets a truncating walk pass every assertion.

// collectVerb declares a continuationToken get with an explicit itemsPath and a bound.
func collectVerb(maxPages int) *getter.VerbsDescription {
	return &getter.VerbsDescription{
		Action:    "get",
		Method:    http.MethodGet,
		ItemsPath: ".items",
		Pagination: &getter.Pagination{
			Type: "continuationToken",
			ContinuationToken: &getter.ContinuationTokenConfig{
				Request:  getter.ContinuationTokenRequest{TokenIn: "query", TokenPath: "token"},
				Response: getter.ContinuationTokenResponse{TokenIn: "header", TokenPath: "X-Next-Token"},
				MaxPages: maxPages,
			},
		},
	}
}

// alwaysMorePagesServer emits a next-token on EVERY page, including the last, so the walk only ever stops
// because the author's bound stopped it. That is the difference between "the collection ended" and "I was
// told to stop looking", and it must never collapse.
func alwaysMorePagesServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := 0
		if tok := r.URL.Query().Get("token"); tok != "" {
			fmt.Sscanf(tok, "p%d", &idx)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Next-Token", fmt.Sprintf("p%d", idx+1))
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"items": [{"id": "%d"}], "total": 99}`, idx)
	}))
}

// failOnPageServer serves pages normally until failPage (1-based), which answers the given status.
func failOnPageServer(t *testing.T, pages int, failPage, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := 0
		if tok := r.URL.Query().Get("token"); tok != "" {
			fmt.Sscanf(tok, "p%d", &idx)
		}
		if idx+1 == failPage {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if idx < pages-1 {
			w.Header().Set("X-Next-Token", fmt.Sprintf("p%d", idx+1))
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"items": [{"id": "%d"}], "page": %d}`, idx, idx)
	}))
}

func collectItems(t *testing.T, body interface{}) []interface{} {
	t.Helper()
	m, ok := body.(map[string]interface{})
	if !ok {
		t.Fatalf("joined body is %T, want an envelope map", body)
	}
	raw, found := m["items"]
	if !found {
		t.Fatalf("joined body has no items property: %v", m)
	}
	list, ok := raw.([]interface{})
	if !ok {
		t.Fatalf("items is %T, want an array", raw)
	}
	return list
}

// TestCollectPaginatedJoinsEveryPage is the acceptance case: nothing may be dropped, and the order is the
// vendor's. A walk that stopped at page one would return 1 item and pass any test that only checked for
// "some items".
func TestCollectPaginatedJoinsEveryPage(t *testing.T) {
	t.Attr("okf-feature", "pagination")
	server := failOnPageServer(t, 3, 0, 0) // 3 pages, nothing fails
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	resp, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, collectVerb(10))
	if err != nil {
		t.Fatalf("a collection that ends must succeed, got %v", err)
	}
	items := collectItems(t, resp.ResponseBody)
	if len(items) != 3 {
		t.Fatalf("collected %d items, want all 3 pages joined", len(items))
	}
	for i, it := range items {
		m := it.(map[string]interface{})
		if m["id"] != fmt.Sprint(i) {
			t.Errorf("item %d has id %v: page order is the vendor's and must be preserved", i, m["id"])
		}
	}
}

// TestCollectPaginatedEmptyCollectionIsSuccess: Exhausted at zero items is an EMPTY ARRAY, never the
// synthesised 404 a findby returns. This is the inversion the separate walk exists for, and a shared
// terminal arm would fail here.
func TestCollectPaginatedEmptyCollectionIsSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"items": []}`)
	}))
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	resp, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, collectVerb(10))
	if err != nil {
		t.Fatalf("an empty collection that ended is success, got %v", err)
	}
	if items := collectItems(t, resp.ResponseBody); len(items) != 0 {
		t.Fatalf("want an empty array, got %d items", len(items))
	}
	if IsNotFoundError(err) {
		t.Error("an empty collection must not read as not-found: the reconciler creates on not-found")
	}
}

// TestCollectPaginatedLaterPage404IsNotNotFound is the regression that matters most.
//
// The cause really IS a 404, and IsNotFoundError is errors.As-based, so an Unwrap on IncompleteWalkError
// would make this read as "the resource does not exist" -- and the reconciler answers not-found by
// CREATING, duplicating a collection that demonstrably existed a page earlier. Restoring Unwrap must fail
// this test.
func TestCollectPaginatedLaterPage404IsNotNotFound(t *testing.T) {
	server := failOnPageServer(t, 3, 2, http.StatusNotFound)
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	_, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, collectVerb(10))
	if err == nil {
		t.Fatal("a walk that could not finish must not report success")
	}
	if IsNotFoundError(err) {
		t.Fatal("a 404 on a LATER page must NOT classify as not-found, or the reconciler creates a duplicate")
	}
	var incomplete *IncompleteWalkError
	if !errors.As(err, &incomplete) {
		t.Fatalf("want *IncompleteWalkError, got %T: %v", err, err)
	}
	if incomplete.Reason != ReasonPaginationPageUnreadable {
		t.Errorf("Reason = %q, want %q", incomplete.Reason, ReasonPaginationPageUnreadable)
	}
	if incomplete.PagesRead != 2 {
		t.Errorf("PagesRead = %d, want 2: an operator needs to know which page broke", incomplete.PagesRead)
	}
}

// TestCollectPaginatedFirstPage404StaysNotFound is the control for the test above: the SAME 404, on the
// FIRST page, must keep a get's existing meaning -- the collection is not there. Without this control the
// test above would also pass if every 404 were swallowed.
func TestCollectPaginatedFirstPage404StaysNotFound(t *testing.T) {
	server := failOnPageServer(t, 3, 1, http.StatusNotFound)
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	_, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, collectVerb(10))
	if err == nil {
		t.Fatal("want the vendor's 404")
	}
	if !IsNotFoundError(err) {
		t.Fatalf("a 404 on the FIRST page must still mean the collection is absent, got %T: %v", err, err)
	}
	var incomplete *IncompleteWalkError
	if errors.As(err, &incomplete) {
		t.Error("the first page's 404 must pass through unchanged, not become an incomplete walk")
	}
}

// TestCollectPaginatedStopsAtDeclaredMaxPages: the vendor still says there is more and the author said
// stop. That is the bound, and it must never read as the end of the collection.
func TestCollectPaginatedStopsAtDeclaredMaxPages(t *testing.T) {
	server := alwaysMorePagesServer(t)
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	_, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, collectVerb(2))
	if err == nil {
		t.Fatal("a walk stopped by its own bound has not read the collection and must not succeed")
	}
	var incomplete *IncompleteWalkError
	if !errors.As(err, &incomplete) {
		t.Fatalf("want *IncompleteWalkError, got %T: %v", err, err)
	}
	if incomplete.Reason != ReasonPaginationIncompleteAtMaxPages {
		t.Errorf("Reason = %q, want %q: the bound and an unreadable page leave the same status behind, so the reason is the only thing that tells them apart",
			incomplete.Reason, ReasonPaginationIncompleteAtMaxPages)
	}
	if incomplete.PagesRead != 2 {
		t.Errorf("PagesRead = %d, want exactly the declared bound", incomplete.PagesRead)
	}
}

// TestCollectPaginatedKeepsTheLastPagesEnvelope: the join is the vendor's envelope with the items
// replaced, so a definition reading a count or a cursor off the envelope still finds it.
func TestCollectPaginatedKeepsTheLastPagesEnvelope(t *testing.T) {
	server := failOnPageServer(t, 3, 0, 0)
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	resp, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, collectVerb(10))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m := resp.ResponseBody.(map[string]interface{})
	if got := fmt.Sprint(m["page"]); got != "2" {
		t.Errorf("envelope field page = %v, want the LAST page's value (2)", m["page"])
	}
}

// TestCollectPaginatedRefusesAVerbWithoutItemsPath: the CRD does not carry this rule (it would spend CEL
// cost budget the schema has not got), so the runtime refusal is the guard. Inferring the collection's
// location would make the PUBLISHED envelope a guess about the vendor's shape.
func TestCollectPaginatedRefusesAVerbWithoutItemsPath(t *testing.T) {
	server := failOnPageServer(t, 1, 0, 0)
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	verb := collectVerb(10)
	verb.ItemsPath = ""
	_, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, verb)
	if err == nil {
		t.Fatal("a collecting walk with no itemsPath must be refused, not inferred")
	}
}

// numericItemServer returns pages whose ITEMS carry integers, not only the envelope.
//
// That distinction is the whole point of these two tests. Every other fixture in this file writes
// `{"id": "%d"}` -- a QUOTED %d, so the items hold strings -- and puts its integers in the envelope
// ("total": 99, "page": %d). The envelope is copied field by field and never deep-copied, so those
// integers could not reach the panic. The fixtures therefore exercised the real decode path, with real
// integers, in the one place where an integer is harmless.
func numericItemServer(t *testing.T, pages int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Paging driven exactly as failOnPageServer does it: the next-page token travels in the
		// X-Next-Token HEADER, which is what collectVerb declares, and the page index is read back out of
		// the request's own token query parameter. The first version of this fixture invented a "next"
		// field in the BODY and counted pages in a closure, so the walk saw no token, ended after page one
		// and collected a single item -- the test then failed on its own item count while the defect it
		// exists for went unexercised.
		idx := 0
		if tok := r.URL.Query().Get("token"); tok != "" {
			fmt.Sscanf(tok, "p%d", &idx)
		}
		w.Header().Set("Content-Type", "application/json")
		if idx < pages-1 {
			w.Header().Set("X-Next-Token", fmt.Sprintf("p%d", idx+1))
		}
		w.WriteHeader(http.StatusOK)
		// The integers are UNQUOTED and inside the ITEM, which is the whole point of this fixture.
		fmt.Fprintf(w, `{"items": [{"id": %d, "score": 7, "nested": {"deep": 3}}], "total": 99}`, idx)
	}))
}

// TestCollectPaginatedSurvivesIntegersInsideItems is the regression test for the panic a consumer measured
// on 1.25.0: "panic: cannot deep copy int", on the first observe of a paginated get, which took the
// controller into BackOff for every object of that kind.
//
// The cause is not jq and not the transform. handleResponse decodes every body as JSON and then round-trips
// it through gopkg.in/yaml.v3, and yaml.v3 renders an integral number as a Go `int` where encoding/json
// gives float64. unstructured.SetNestedSlice deep-copies through runtime.DeepCopyJSONValue, which PANICS on
// an int rather than returning the error joinedBody used to discard.
//
// WITHOUT THE FIX THIS TEST PANICS rather than failing an assertion, so the panic is caught and reported
// here: a panicking test aborts the whole package run and reads as infrastructure trouble rather than as
// this defect.
func TestCollectPaginatedSurvivesIntegersInsideItems(t *testing.T) {
	t.Attr("okf-feature", "pagination")
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a vendor integer inside an item must not panic the controller, got panic: %v", r)
		}
	}()

	server := numericItemServer(t, 3)
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	resp, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, collectVerb(10))
	if err != nil {
		t.Fatalf("a collection that ends must succeed, got %v", err)
	}
	items := collectItems(t, resp.ResponseBody)
	if len(items) != 3 {
		t.Fatalf("collected %d items, want all 3 pages joined", len(items))
	}
}

// TestCollectPaginatedJoinedBodyIsJSONCanonical states the property the fix actually establishes, so that
// a later change which stops the panic by some other means (dropping the items, swallowing the error,
// returning the pages unjoined) cannot pass.
//
// It asserts the TYPES, at three depths and in both halves of the body: an item's own field, a field nested
// inside an item, and an envelope field. json.Unmarshal yields float64 for every JSON number, and that is
// what the rest of the controller and the apiserver both expect.
func TestCollectPaginatedJoinedBodyIsJSONCanonical(t *testing.T) {
	server := numericItemServer(t, 2)
	defer server.Close()
	client := pagedClient(t, server.URL, "irrelevant")

	resp, err := client.CollectPaginated(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, collectVerb(10))
	if err != nil {
		t.Fatalf("a collection that ends must succeed, got %v", err)
	}

	items := collectItems(t, resp.ResponseBody)
	// Two pages, so this also states that the canonicalisation survives JOINING rather than holding only
	// for a single page: a one-page walk would pass every type assertion below and prove much less.
	if len(items) != 2 {
		t.Fatalf("collected %d items, want 2 pages joined; the type assertions below need a real join", len(items))
	}
	first, ok := items[0].(map[string]interface{})
	if !ok {
		t.Fatalf("item 0 is %T, want a map", items[0])
	}
	if _, isFloat := first["score"].(float64); !isFloat {
		t.Errorf("an item's integer is %T, want float64: a non-JSON type panics DeepCopyJSONValue", first["score"])
	}
	nested, ok := first["nested"].(map[string]interface{})
	if !ok {
		t.Fatalf("item 0's nested field is %T, want a map", first["nested"])
	}
	if _, isFloat := nested["deep"].(float64); !isFloat {
		t.Errorf("an integer nested inside an item is %T, want float64", nested["deep"])
	}

	envelope, ok := resp.ResponseBody.(map[string]interface{})
	if !ok {
		t.Fatalf("joined body is %T, want an envelope map", resp.ResponseBody)
	}
	if _, isFloat := envelope["total"].(float64); !isFloat {
		t.Errorf("an envelope integer is %T, want float64: the joined body must be canonical in both halves", envelope["total"])
	}
}
