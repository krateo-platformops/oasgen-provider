package restclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pagination"
)

// THE pageNumber STRATEGY, THROUGH THE SHARED WALK.
//
// The two existing arm tests both use continuationToken, so they share a blind spot that
// github-provider-kog pointed out: every live regression suite named for #710's refactor is
// continuationToken, because azuredevops-provider-kog has 0 pageNumber kinds. github has 3 live
// pageNumber findby kinds (PullRequest, Collaborator, UserRepository) and PullRequest findby past page
// one was measured live on 2026-11-06.
//
// So the pageNumber arms of WalkPaginated had no coverage at all -- not in a suite, and not here. A
// live re-run needs their user's approval in their session, which is not mine to grant or ask for;
// this is the part that can be done without anyone's cluster, and it runs on every pull request.
//
// It drives the header end-signal rather than a token, so the end-of-collection
// decision comes from a different mechanism than the continuationToken tests exercise.

func pageNumberServer(t *testing.T, pages [][]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			page = n
		}
		idx := page - 1
		items := []string{}
		if idx >= 0 && idx < len(pages) {
			items = pages[idx]
		}
		// The declared end signal: a Link header carrying rel="next" while a later page exists. Page size
		// is deliberately NOT what ends the walk -- see pageNumberVerb.
		if idx+1 < len(pages) {
			w.Header().Add("Link", fmt.Sprintf(`</items?page=%d>; rel="next"`, page+1))
		} else {
			// The header stays present on the last page and simply lacks rel="next": a declared header
			// that is ABSENT is Indeterminate, not an ending.
			w.Header().Add("Link", `</items?page=1>; rel="first"`)
		}
		body := `{"items": [`
		for i, name := range items {
			if i > 0 {
				body += ","
			}
			body += fmt.Sprintf(`{"id": "%s", "name": "%s"}`, name, name)
		}
		body += `]}`
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, body)
	}))
}

// The end of the collection is recognised by the Link header the server sends, not by item counts:
// there is no short-page rule, so a clamping server cannot end the walk early.
func pageNumberVerb(maxPages int) *getter.VerbsDescription {
	return &getter.VerbsDescription{
		Action: "findby",
		Pagination: &getter.Pagination{
			Type: "pageNumber",
			PageNumber: &getter.PageNumberConfig{
				Request: getter.PageNumberRequest{
					PageIn: "query", PagePath: "page", StartPage: 1,
					SizeIn: "query", SizePath: "size", PageSize: 2,
				},
				Response: &getter.PageNumberResponse{
					Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`},
				},
				MaxPages: maxPages,
			},
		},
	}
}

// TestWalkPaginatedPageNumberFindsOnALaterPage is the case github measured live: the match is not on
// page one, so a walk that stopped there would report absence on a resource that exists -- and absence
// is what the reconciler acts on by CREATING.
func TestWalkPaginatedPageNumberFindsOnALaterPage(t *testing.T) {
	t.Attr("okf-feature", "pagination")
	server := pageNumberServer(t, [][]string{{"one", "two"}, {"three"}})
	defer server.Close()

	client := pagedClient(t, server.URL, "three")

	resp, err := client.FindBy(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, pageNumberVerb(10))
	if err != nil {
		t.Fatalf("the match is on page 2 and should have been found: %v", err)
	}
	body, ok := resp.ResponseBody.(map[string]interface{})
	if !ok {
		t.Fatalf("want an object body, got %T", resp.ResponseBody)
	}
	if body["name"] != "three" {
		t.Errorf("matched %v, want \"three\" -- the item on page 2", body["name"])
	}
}

// TestWalkPaginatedPageNumberExhaustedIsASynthesisedNotFound is the pageNumber twin of the
// continuationToken arm test. The absence of rel="next" ends the collection; a complete scan with no match
// must be a Synthesised 404 so the existence checker can tell OUR 404 from the vendor's (#371).
func TestWalkPaginatedPageNumberExhaustedIsASynthesisedNotFound(t *testing.T) {
	server := pageNumberServer(t, [][]string{{"one", "two"}, {"three"}})
	defer server.Close()

	client := pagedClient(t, server.URL, "absent")

	_, err := client.FindBy(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, pageNumberVerb(10))
	if err == nil {
		t.Fatal("a complete pageNumber scan with no match must report not-found, got nil")
	}
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("want a *StatusError the existence checker can read, got %T: %v", err, err)
	}
	if se.StatusCode != http.StatusNotFound || !se.Synthesised {
		t.Errorf("StatusCode=%d Synthesised=%v; want 404 and Synthesised", se.StatusCode, se.Synthesised)
	}
}

// TestWalkPaginatedPageNumberBoundIsNotAbsence pins the rule that matters most on this strategy: the
// author's maxPages is a bound on LOOKING, not a conclusion about existence. Reaching it must not
// produce a 404, because the reconciler creates on 404 -- so collapsing the two duplicates a resource
// the walk never finished searching for.
func TestWalkPaginatedPageNumberBoundIsNotAbsence(t *testing.T) {
	t.Attr("okf-feature", "pagination")
	// Every page announces a next one, so only the bound can stop the walk.
	full := [][]string{{"a", "b"}, {"c", "d"}, {"e", "f"}, {"g", "h"}}
	server := pageNumberServer(t, full)
	defer server.Close()

	client := pagedClient(t, server.URL, "absent")

	_, err := client.FindBy(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, pageNumberVerb(2))
	if err == nil {
		t.Fatal("reaching maxPages must be reported, got nil")
	}
	var se *StatusError
	if errors.As(err, &se) && se.StatusCode == http.StatusNotFound {
		t.Fatalf(`reaching maxPages produced a 404: %v

That is the collapse this package exists to prevent. "I was told to stop looking" is not "it is not
there", and the reconciler CREATES on 404 -- so a bounded walk reporting absence duplicates a resource
it never finished searching for.`, err)
	}
	if !strings.Contains(err.Error(), "maxPages") {
		t.Errorf("the error should name the bound so an operator knows which knob to turn, got %v", err)
	}
}

// TestWalkPaginatedHardBackstopIsNotAbsence covers pagination.MaxFindByPages, the 1000-page runaway
// backstop -- which NOTHING covered until now.
//
// Found by mutation: making the backstop return a Synthesised 404 broke no test. The pageNumber bound
// test above exercises the PER-STRATEGY maxPages in page_number.go, a different bound in a different
// file, so it passed while the backstop was collapsed.
//
// AND THE FIRST VERSION OF THIS TEST COULD NOT REACH IT EITHER, which is a finding in itself. Driving
// it with pageNumber and maxPages=1000 trips the strategy bound instead: the loop checks the backstop
// BEFORE fetching and the strategy bound AFTER, so at equal values the strategy one fires first -- and
// NewPaginator refuses a pageNumber maxPages ABOVE MaxFindByPages. So for pageNumber the backstop is
// unreachable by construction; the strategy bound always gets there first or together.
//
// It is reachable exactly where the code says it is: a continuationToken walk with NO author maxPages,
// where 0 means unbounded and this constant is the only cap. That is also the live shape --
// azuredevops-provider-kog has four continuationToken findby kinds that set no bound -- so this is the
// one combination in which a 404 from the backstop would duplicate a real resource.
func TestWalkPaginatedHardBackstopIsNotAbsence(t *testing.T) {
	// A server that NEVER stops sending a next-token: the absence rule can never fire, and with no
	// author bound the backstop is the only thing that can end this walk.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Next-Token", "always-another-page")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `{"items": [{"id": "x", "name": "x"}]}`)
	}))
	defer server.Close()

	client := pagedClient(t, server.URL, "absent")

	verb := &getter.VerbsDescription{
		Action: "findby",
		Pagination: &getter.Pagination{
			Type: "continuationToken",
			ContinuationToken: &getter.ContinuationTokenConfig{
				Request:  getter.ContinuationTokenRequest{TokenIn: "query", TokenPath: "token"},
				Response: getter.ContinuationTokenResponse{TokenIn: "header", TokenPath: "X-Next-Token"},
				// MaxPages deliberately unset: 0 means no author bound, which is what every
				// pre-0.73.0 continuationToken RestDefinition carries.
			},
		},
	}

	_, err := client.FindBy(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, verb)
	if err == nil {
		t.Fatal("a never-terminating cursor must be stopped by the backstop, got nil")
	}

	var se *StatusError
	if errors.As(err, &se) && se.StatusCode == http.StatusNotFound {
		t.Fatalf(`the 1000-page backstop produced a 404: %v

IsNotFoundError keys on a 404 StatusError and the reconciler acts on not-found by CREATING, so this
would say "the resource does not exist" when the truth is "I stopped looking". A continuationToken
walk with no author maxPages is bounded HERE AND NOWHERE ELSE, and four live kinds are that shape.`, err)
	}
	if !strings.Contains(err.Error(), "safety limit") {
		t.Errorf("the error should say it is a safety limit rather than a conclusion, got %v", err)
	}
}

// TestWalkPaginatedPageNumberAbsentHeaderLastPage is the single-page shape of a server that sends the
// Link header only while another page exists. With absentMeans lastPage a complete scan is a
// Synthesised 404; with the default, the same response is "could not determine", never absence.
func TestWalkPaginatedPageNumberAbsentHeaderLastPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"items": [{"id": "a", "name": "a"}]}`)
	}))
	defer server.Close()

	for _, tc := range []struct {
		absentMeans string
		wantSynth   bool
	}{{"lastPage", true}, {"", false}, {"indeterminate", false}} {
		client := pagedClient(t, server.URL, "absent")
		verb := pageNumberVerb(10)
		verb.Pagination.PageNumber.Response.Header.AbsentMeans = tc.absentMeans

		_, err := client.FindBy(context.Background(), server.Client(), "/items",
			&RequestConfiguration{Method: http.MethodGet}, verb)
		var se *StatusError
		got := errors.As(err, &se) && se.StatusCode == http.StatusNotFound && se.Synthesised
		if got != tc.wantSynth {
			t.Errorf("absentMeans=%q: synthesised not-found=%v want %v (err=%v)", tc.absentMeans, got, tc.wantSynth, err)
		}
	}
}

// TestWalkPaginatedPageNumberServerClampsPageSize is issue 1242. The author asks for 100 per page, the
// server caps at 2, so EVERY page is "short" against the request. Under the removed short-page rule the
// walk ended on page one and reported the collection complete; the declared Link header sees the next
// page and the match on page 2 is found.
func TestWalkPaginatedPageNumberServerClampsPageSize(t *testing.T) {
	server := pageNumberServer(t, [][]string{{"one", "two"}, {"three"}})
	defer server.Close()

	client := pagedClient(t, server.URL, "three")
	verb := pageNumberVerb(10)
	verb.Pagination.PageNumber.Request.PageSize = 100

	resp, err := client.FindBy(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, verb)
	if err != nil {
		t.Fatalf("a clamped first page must not end the walk: %v", err)
	}
	if body, _ := resp.ResponseBody.(map[string]interface{}); body["name"] != "three" {
		t.Errorf("matched %v, want \"three\" -- the item on page 2", resp.ResponseBody)
	}
}

// totalItemsServer serves fixed pages whose body carries a declared total, counting every request. It is
// the walk-level view of issue 1248: the declared total is the only end signal, and the request count
// shows whether the probe was spent.
func totalItemsServer(t *testing.T, declaredTotal int, pages [][]string, requests *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		items := []string{}
		if page >= 1 && page <= len(pages) {
			items = pages[page-1]
		}
		body := `{"total_count": ` + strconv.Itoa(declaredTotal) + `, "items": [`
		for i, name := range items {
			if i > 0 {
				body += ","
			}
			body += fmt.Sprintf(`{"id": "%s", "name": "%s"}`, name, name)
		}
		body += `]}`
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, body)
	}))
}

func totalItemsVerb(pageSize, maxPages int) *getter.VerbsDescription {
	v := pageNumberVerb(maxPages)
	v.Pagination.PageNumber.Request.PageSize = pageSize
	v.Pagination.PageNumber.Response = &getter.PageNumberResponse{
		Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
	}
	return v
}

// TestWalkPaginatedPageNumberPerPageTotalIsNotACompleteCollection: a per-page count equal to the first
// page's length must not end the walk as not-found (issue 1248).
func TestWalkPaginatedPageNumberPerPageTotalIsNotACompleteCollection(t *testing.T) {
	requests := 0
	server := totalItemsServer(t, 2, [][]string{{"one", "two"}, {"three"}}, &requests)
	defer server.Close()
	client := pagedClient(t, server.URL, "three")

	_, err := client.FindBy(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, totalItemsVerb(2, 10))
	if err != nil {
		t.Fatalf("the match is on page 2 and should have been found: %v", err)
	}

	requests = 0
	client = pagedClient(t, server.URL, "absent")
	_, err = client.FindBy(context.Background(), server.Client(), "/items",
		&RequestConfiguration{Method: http.MethodGet}, totalItemsVerb(2, 10))
	var se *StatusError
	if err == nil || errors.As(err, &se) {
		t.Fatalf("want a non-404 error naming the contradiction, got %v", err)
	}
	if !strings.Contains(err.Error(), "page count") || requests != 2 {
		t.Errorf("want the page-count error after exactly 2 requests, got %d requests: %v", requests, err)
	}
}

// TestWalkPaginatedPageNumberHonestTotalCostsOneProbeOnlyWhenAmbiguous: a first page whose length equals
// the declared total spends one probe, short or full. A short page used to conclude with NO second request;
// fullness compared against the requested size and was dropped from the condition (issue 1252).
func TestWalkPaginatedPageNumberHonestTotalCostsOneProbeOnlyWhenAmbiguous(t *testing.T) {
	cases := []struct {
		name         string
		pageSize     int
		wantRequests int
	}{
		{"short first page, one probe that comes back empty (changed by issue 1252)", 10, 2},
		{"full first page, one probe that comes back empty", 2, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			server := totalItemsServer(t, 2, [][]string{{"one", "two"}}, &requests)
			defer server.Close()
			client := pagedClient(t, server.URL, "absent")

			_, err := client.FindBy(context.Background(), server.Client(), "/items",
				&RequestConfiguration{Method: http.MethodGet}, totalItemsVerb(tc.pageSize, 10))
			var se *StatusError
			if !errors.As(err, &se) || se.StatusCode != http.StatusNotFound || !se.Synthesised {
				t.Fatalf("an honest total must end in a synthesised 404, got %v", err)
			}
			if requests != tc.wantRequests {
				t.Errorf("requests = %d, want %d", requests, tc.wantRequests)
			}
		})
	}
}

// nextCountingPaginator wraps a real paginator and counts calls to Next. "No warning / no error" can pass
// for the wrong reason, so the short-circuit is asserted on the mechanism: was the end signal read at all.
type nextCountingPaginator struct {
	pagination.Paginator
	nextCalls int
}

func (c *nextCountingPaginator) Next(p pagination.Page) (pagination.PageResult, error) {
	c.nextCalls++
	return c.Paginator.Next(p)
}

// TestWalkPaginatedMatchOnCurrentPageShortCircuitsBeforeTheEndSignal pins an ORDERING: WalkPaginated runs
// the match on the page it just fetched BEFORE it calls paginator.Next, so a target found on the current
// page never consults the declared end signal -- and therefore never consults absentMeans.
//
// Why it needs its own test: a control for `absentMeans: indeterminate` written as a single page WITH the
// target present passes and measures nothing, because the match returns first. If the match ever moved
// after Next, an indeterminate kind whose target is on page one would start refusing.
//
// The server sends one page and NO Link header, which under absentMeans indeterminate is the
// Indeterminate verdict -- the signal that must stay unread for the subject and be read for the control.
func TestWalkPaginatedMatchOnCurrentPageShortCircuitsBeforeTheEndSignal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"items": [{"id": "a", "name": "a"}]}`)
	}))
	defer server.Close()

	walk := func(t *testing.T, target string) (*nextCountingPaginator, Response, error) {
		t.Helper()
		client := pagedClient(t, server.URL, target)
		verb := pageNumberVerb(10)
		verb.Pagination.PageNumber.Response.Header.AbsentMeans = "indeterminate"
		real, err := pagination.NewPaginator(verb.Pagination)
		if err != nil {
			t.Fatalf("SETUP: building the paginator: %v", err)
		}
		real.Init()
		cp := &nextCountingPaginator{Paginator: real}
		resp, err := client.WalkPaginated(context.Background(), server.Client(), "/items",
			&RequestConfiguration{Method: http.MethodGet, CollectionRead: true}, cp, verb.ItemsPath, verb,
			"findby", client.findItemInList)
		return cp, resp, err
	}

	// SUBJECT: the target is on the only page.
	cp, resp, err := walk(t, "a")
	if err != nil {
		t.Fatalf("SUBJECT: the target is on the current page and must be adopted despite absentMeans indeterminate: %v", err)
	}
	if body, ok := resp.ResponseBody.(map[string]interface{}); !ok || body["name"] != "a" {
		t.Errorf("SUBJECT: matched %v, want the item named \"a\"", resp.ResponseBody)
	}
	if cp.nextCalls != 0 {
		t.Errorf("SUBJECT: paginator.Next was called %d time(s); a match on the current page must return before the end signal is read", cp.nextCalls)
	}

	// CONTROL: same declaration, target absent. If this behaved like the subject the instrument would not
	// be measuring the ordering.
	cp, _, err = walk(t, "absent")
	if cp.nextCalls != 1 {
		t.Errorf("CONTROL: paginator.Next was called %d time(s), want 1 -- with no match the end signal must be consulted", cp.nextCalls)
	}
	var se *StatusError
	if err == nil || errors.As(err, &se) {
		t.Fatalf("CONTROL: want the indeterminate refusal (not nil, not a StatusError 404), got %v", err)
	}
	if !strings.Contains(err.Error(), "cannot be determined") {
		t.Errorf("CONTROL: want the indeterminate outcome (\"cannot be determined\"), got %v", err)
	}
}

// TestWalkPaginatedPageNumberSingleItemCollectionCostsNoProbe measures issue 1255 where the cost is
// actually paid: in requests against a server. Every row runs the same declaration against the same
// handler, counting requests; the rows differ only in how large the collection is and how high the bound
// sits.
//
//	one item, total 1   -> 1 request  (the probe is skipped: both readings of "1" end the walk)
//	two items, total 2  -> 2 requests (the probe is spent: the two readings disagree)
//
// The first row cost 2 requests before this change and 1 after, and the second row costs 2 either way --
// so what the pair pins is a SKIP at the one value where the verdict is already determined, not a probe
// that was removed. Both rows end in the same synthesised 404, which is the other half of the claim: the
// saved request does not buy a different answer.
//
// The two bound rows are the case the skip makes newly reachable. The probe page counts against maxPages,
// so at maxPages=1 it could not be fetched at all and a ONE-ITEM collection ended the walk with an error
// about a probe nobody could run. An ambiguous total at that bound still refuses, and must.
func TestWalkPaginatedPageNumberSingleItemCollectionCostsNoProbe(t *testing.T) {
	cases := []struct {
		name         string
		total        int
		page         []string
		maxPages     int
		wantRequests int
		wantErr      string // "" means the synthesised 404 of an honest, complete walk
	}{
		{"SUBJECT: one item, declared total 1, no probe", 1, []string{"one"}, 10, 1, ""},
		{"CONTROL: two items, declared total 2, one probe", 2, []string{"one", "two"}, 10, 2, ""},
		{"SUBJECT at maxPages=1: one item now concludes", 1, []string{"one"}, 1, 1, ""},
		{"CONTROL at maxPages=1: an ambiguous total still refuses", 2, []string{"one", "two"}, 1, 1, "maxPages=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			server := totalItemsServer(t, tc.total, [][]string{tc.page}, &requests)
			defer server.Close()
			client := pagedClient(t, server.URL, "absent")

			_, err := client.FindBy(context.Background(), server.Client(), "/items",
				&RequestConfiguration{Method: http.MethodGet}, totalItemsVerb(10, tc.maxPages))

			var se *StatusError
			if tc.wantErr == "" {
				if !errors.As(err, &se) || se.StatusCode != http.StatusNotFound || !se.Synthesised {
					t.Fatalf("a complete walk with no match must end in a synthesised 404, got %v", err)
				}
			} else {
				if err == nil || errors.As(err, &se) {
					t.Fatalf("want a refusal naming %q (not nil, not a StatusError 404), got %v", tc.wantErr, err)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error %q must contain %q", err.Error(), tc.wantErr)
				}
			}
			if requests != tc.wantRequests {
				t.Errorf("requests = %d, want %d", requests, tc.wantRequests)
			}
		})
	}
}
