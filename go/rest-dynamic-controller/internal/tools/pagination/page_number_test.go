//go:build unit || integration

package pagination

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"sigs.k8s.io/yaml"
)

func items(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{"id": i}
	}
	return out
}

func headerResp(kv ...string) *http.Response {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return &http.Response{Header: h}
}

func pageNumberCfg(maxPages int, size int, resp *getter.PageNumberResponse) *getter.PageNumberConfig {
	return &getter.PageNumberConfig{
		Request: getter.PageNumberRequest{
			PageIn:    "query",
			PagePath:  "page",
			StartPage: 1,
			SizeIn:    "query",
			SizePath:  "per_page",
			PageSize:  size,
		},
		Response: resp,
		MaxPages: maxPages,
	}
}

// linkSignal is the smallest valid end-signal: GitHub-style Link header.
func linkSignal() *getter.PageNumberResponse {
	return &getter.PageNumberResponse{Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`}}
}

// TestPageNumberNeverConcludesAbsenceFromAMissingSignal is the forbidding test for #119.
//
// Every row here is a case where the paginator has NO trustworthy basis to say the collection ended. The
// assertion is not that it returns some error -- it is specifically that it never returns Exhausted,
// because Exhausted is the only verdict the findby loop turns into a 404, and the reconciler CREATES on
// a 404. A row flipping to Exhausted does not mean "a test got stricter"; it means this code would
// duplicate an external resource it never finished searching for.
func TestPageNumberNeverConcludesAbsenceFromAMissingSignal(t *testing.T) {
	t.Attr("okf-feature", "pagination")
	cases := []struct {
		name string
		cfg  *getter.PageNumberConfig
		page Page
	}{
		{
			name: "declared header is absent from the response",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`},
			}),
			page: Page{Response: headerResp("Content-Type", "application/json"), Items: items(2)},
		},
		{
			name: "absentMeans indeterminate (explicit) keeps an absent header an error",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`, AbsentMeans: "indeterminate"},
			}),
			page: Page{Response: headerResp("Content-Type", "application/json"), Items: items(2)},
		},
		{
			name: "declared header signal but no response at all",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`},
			}),
			page: Page{Items: items(2)},
		},
		{
			name: "declared body total is absent from the body",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
			}),
			page: Page{Body: []byte(`{"values":[{"id":1}]}`), Items: items(2)},
		},
		{
			name: "declared body total is not a number",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalPagesPath: "total_pages"},
			}),
			page: Page{Body: []byte(`{"total_pages":"lots"}`), Items: items(2)},
		},
		{
			name: "body is not a JSON object so no path can be read",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalPagesPath: "total_pages"},
			}),
			page: Page{Body: []byte(`[{"id":1}]`), Items: items(2)},
		},
		{
			name: "no response block and no page size",
			cfg:  pageNumberCfg(10, 0, nil),
			page: Page{Items: items(2)},
		},
		{
			name: "empty response block is the same as none",
			cfg:  pageNumberCfg(10, 0, &getter.PageNumberResponse{}),
			page: Page{Items: items(2)},
		},
		// The rows below are what the removed short-page rule used to call Exhausted. A page shorter than
		// the requested size is what a server that CLAMPS the page size returns on page one of many.
		{
			name: "short page with no signal: a clamping server, not an ending",
			cfg:  pageNumberCfg(10, 5, nil),
			page: Page{Items: items(3)},
		},
		{
			name: "empty page with no signal",
			cfg:  pageNumberCfg(10, 5, nil),
			page: Page{Items: nil},
		},
		{
			name: "short page under an empty response block",
			cfg:  pageNumberCfg(10, 5, &getter.PageNumberResponse{}),
			page: Page{Items: items(3)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPageNumberPaginator(tc.cfg)
			p.Init()

			got, err := p.Next(tc.page)
			if got == Exhausted {
				t.Fatalf("returned Exhausted -- the findby loop turns that into a 404 and the reconciler "+
					"CREATES on 404, so this would duplicate an external resource. Want Indeterminate. err=%v", err)
			}
			if got != Indeterminate {
				t.Fatalf("got %v, want Indeterminate", got)
			}
			if err == nil {
				t.Fatal("Indeterminate with a nil error: the reason the walk could not conclude has to reach the user")
			}
		})
	}
}

// TestPageNumberMaxPagesIsNotAbsence pins the outcome of the bound the AUTHOR sets. Truncating a search
// at a configured limit is a decision about effort; it says nothing about whether the resource exists,
// and reporting it as absence would create a duplicate with the added insult of being deliberate.
func TestPageNumberMaxPagesIsNotAbsence(t *testing.T) {
	cfg := pageNumberCfg(3, 2, &getter.PageNumberResponse{
		Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`},
	})
	p := NewPageNumberPaginator(cfg)
	p.Init()

	// Pages 1 and 2 each advertise a next page and are allowed to proceed.
	for i := 0; i < 2; i++ {
		got, err := p.Next(Page{Response: headerResp("Link", `<https://x/?page=2>; rel="next"`), Items: items(2), Index: i})
		if err != nil || got != MorePages {
			t.Fatalf("page %d: got %v err %v, want MorePages", i, got, err)
		}
	}

	// The third page still advertises a next page, but maxPages=3 is reached.
	got, err := p.Next(Page{Response: headerResp("Link", `<https://x/?page=4>; rel="next"`), Items: items(2), Index: 2})
	if got == Exhausted {
		t.Fatal("maxPages reported as Exhausted: 'I was told to stop looking' became 'it is not there'")
	}
	if got != Indeterminate {
		t.Fatalf("got %v, want Indeterminate", got)
	}
	if err == nil || !strings.Contains(err.Error(), "maxPages") {
		t.Fatalf("the error must name maxPages so the author knows which knob to turn, got %v", err)
	}
}

// TestPageNumberExhaustedOnlyWhenTheMechanismSaysSo covers the other half: when a declared mechanism
// genuinely reports the end, the walk must conclude. Indeterminate everywhere would be safe and useless.
func TestPageNumberExhaustedOnlyWhenTheMechanismSaysSo(t *testing.T) {
	cases := []struct {
		name string
		cfg  *getter.PageNumberConfig
		// prior pages are fed to the same paginator first, for rows that judge a later page.
		prior []Page
		page  Page
		want  PageResult
	}{
		{
			name: "header present without the marker is the last page",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`},
			}),
			page: Page{Response: headerResp("Link", `<https://x/?page=1>; rel="prev"`), Items: items(2)},
			want: Exhausted,
		},
		{
			name: "header carrying the marker means another page",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`},
			}),
			page: Page{Response: headerResp("Link", `<https://x/?page=2>; rel="next"`), Items: items(2)},
			want: MorePages,
		},
		{
			name: "marker split across repeated headers is still found",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`},
			}),
			page: Page{Response: headerResp("Link", `<https://x/?page=1>; rel="prev"`, "Link", `<https://x/?page=2>; rel="next"`), Items: items(2)},
			want: MorePages,
		},
		{
			name: "totalPages reached",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalPagesPath: "total_pages"},
			}),
			page: Page{Body: []byte(`{"total_pages":1}`), Items: items(2)},
			want: Exhausted,
		},
		{
			name: "totalPages not reached",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalPagesPath: "total_pages"},
			}),
			page: Page{Body: []byte(`{"total_pages":4}`), Items: items(2)},
			want: MorePages,
		},
		{
			// The verdict now comes from the items READ, so page two is judged after page one has been fed
			// to the same paginator (prior). A lone Index-1 page would carry only its own 2 of 4 items.
			name: "totalItems consumed by the items read so far",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
			}),
			prior: []Page{{Body: []byte(`{"total_count":4}`), Items: items(2)}},
			page:  Page{Body: []byte(`{"total_count":4}`), Items: items(2), Index: 1},
			want:  Exhausted,
		},
		{
			name: "full first page whose length equals the declared total is ambiguous, so the walk probes",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
			}),
			page: Page{Body: []byte(`{"total_count":2}`), Items: items(2)},
			want: MorePages,
		},
		{
			// DELIBERATE behaviour change from the issue-1248 fix: fullness is no longer part of the
			// condition (it compared against the requested size, issue 1252), so a short first page whose
			// length equals the total is probed too. TestPageNumberShortFirstPageIsProbedThenExhausted
			// follows it to its end.
			name: "short first page whose length equals the declared total is probed",
			cfg: pageNumberCfg(10, 10, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
			}),
			page: Page{Body: []byte(`{"total_count":2}`), Items: items(2)},
			want: MorePages,
		},
		{
			name: "totalItems needs no page size: 2 read of 90 means more",
			cfg: pageNumberCfg(10, 0, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
			}),
			page: Page{Body: []byte(`{"total_count":90}`), Items: items(2)},
			want: MorePages,
		},
		{
			name: "totalItems with a remainder still to fetch",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
			}),
			page: Page{Body: []byte(`{"total_count":3}`), Items: items(2)},
			want: MorePages,
		},
		{
			// Page two after page one, for the same reason as the row above.
			name: "nested totalItems path, same dialect as async.poll.statusPath",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalItemsPath: "meta.pagination.total"},
			}),
			prior: []Page{{Body: []byte(`{"meta":{"pagination":{"total":4}}}`), Items: items(2)}},
			page:  Page{Body: []byte(`{"meta":{"pagination":{"total":4}}}`), Items: items(2), Index: 1},
			want:  Exhausted,
		},
		{
			name: "zero total is a genuine empty collection",
			cfg: pageNumberCfg(10, 2, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
			}),
			page: Page{Body: []byte(`{"total_count":0}`), Items: nil},
			want: Exhausted,
		},
		{
			// absentMeans: lastPage turns an absent header into the ending the author declared. The page is
			// FULL (5 of 5) so the verdict cannot be coming from a count.
			name: "absentMeans lastPage: absent header is the last page",
			cfg: pageNumberCfg(10, 5, &getter.PageNumberResponse{
				Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`, AbsentMeans: getter.AbsentMeansLastPage},
			}),
			page: Page{Response: headerResp("Content-Type", "application/json"), Items: items(5)},
			want: Exhausted,
		},
		{
			name: "absentMeans lastPage: a present header with rel=next still means more",
			cfg: pageNumberCfg(10, 5, &getter.PageNumberResponse{
				Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`, AbsentMeans: getter.AbsentMeansLastPage},
			}),
			page: Page{Response: headerResp("Link", `<x?page=2>; rel="next"`), Items: items(1)},
			want: MorePages,
		},
		{
			// Negative control for the removal of the short-page rule: a short page is still Exhausted
			// when the DECLARED signal says so, and still MorePages when it says so with a short page.
			name: "short page with a header signal that says more: the signal wins over the count",
			cfg:  pageNumberCfg(10, 5, linkSignal()),
			page: Page{Response: headerResp("Link", `<x?page=2>; rel="next"`), Items: items(3)},
			want: MorePages,
		},
		{
			name: "full page with a header signal that says last: the signal wins over the count",
			cfg:  pageNumberCfg(10, 5, linkSignal()),
			page: Page{Response: headerResp("Link", `<x?page=1>; rel="prev"`), Items: items(5)},
			want: Exhausted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPageNumberPaginator(tc.cfg)
			p.Init()
			for _, pr := range tc.prior {
				if got, err := p.Next(pr); err != nil || got != MorePages {
					t.Fatalf("prior page: got %v, %v; want MorePages", got, err)
				}
			}
			got, err := p.Next(tc.page)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPageNumberUpdateRequest pins what actually goes on the wire, including on the FIRST request --
// with a 0-based API, leaving the first page implicit is exactly where an off-by-one skips the page a
// match was sitting on.
func TestPageNumberUpdateRequest(t *testing.T) {
	cfg := pageNumberCfg(10, 25, linkSignal())
	cfg.Request.StartPage = 0

	p := NewPageNumberPaginator(cfg)
	p.Init()

	newReq := func() *http.Request {
		u, _ := url.Parse("https://api.example.com/things?filter=active")
		return &http.Request{URL: u, Header: http.Header{}}
	}

	req := newReq()
	if err := p.UpdateRequest(req); err != nil {
		t.Fatalf("first request: %v", err)
	}
	q := req.URL.Query()
	if q.Get("page") != "0" {
		t.Fatalf("first request page = %q, want %q -- the start page must be sent explicitly", q.Get("page"), "0")
	}
	if q.Get("per_page") != "25" {
		t.Fatalf("per_page = %q, want 25", q.Get("per_page"))
	}
	if q.Get("filter") != "active" {
		t.Fatalf("pagination clobbered an existing query parameter: filter = %q", q.Get("filter"))
	}

	// Advance once and confirm the number moves.
	if _, err := p.Next(Page{Response: headerResp("Link", `<x?page=1>; rel="next"`), Items: items(25)}); err != nil {
		t.Fatalf("Next: %v", err)
	}
	req = newReq()
	if err := p.UpdateRequest(req); err != nil {
		t.Fatalf("second request: %v", err)
	}
	if got := req.URL.Query().Get("page"); got != "1" {
		t.Fatalf("second request page = %q, want 1", got)
	}
}

func TestPageNumberUpdateRequestRejectsUnsupportedLocations(t *testing.T) {
	cfg := pageNumberCfg(10, 25, nil)
	cfg.Request.PageIn = "header"
	p := NewPageNumberPaginator(cfg)
	p.Init()
	u, _ := url.Parse("https://api.example.com/things")
	if err := p.UpdateRequest(&http.Request{URL: u, Header: http.Header{}}); err == nil {
		t.Fatal("pageIn=header was accepted: unsupported surface must fail loudly, not paginate wrongly")
	}

	cfg = pageNumberCfg(10, 25, nil)
	cfg.Request.SizePath = ""
	p = NewPageNumberPaginator(cfg)
	p.Init()
	u, _ = url.Parse("https://api.example.com/things")
	if err := p.UpdateRequest(&http.Request{URL: u, Header: http.Header{}}); err == nil {
		t.Fatal("pageSize with no sizePath was accepted: there is no parameter to put it in")
	}
}

// TestNewPaginatorPageNumber covers the factory's refusals. maxPages having NO default is the point: a
// zero must be rejected, never quietly replaced with a bound nobody chose.
func TestNewPaginatorPageNumber(t *testing.T) {
	ok := pageNumberCfg(10, 25, linkSignal())

	cases := []struct {
		name    string
		cfg     *getter.Pagination
		wantErr string
	}{
		{
			name: "valid",
			cfg:  &getter.Pagination{Type: "pageNumber", PageNumber: ok},
		},
		{
			name:    "missing config block",
			cfg:     &getter.Pagination{Type: "pageNumber"},
			wantErr: "config block is missing",
		},
		{
			name:    "both strategies declared",
			cfg:     &getter.Pagination{Type: "pageNumber", PageNumber: ok, ContinuationToken: &getter.ContinuationTokenConfig{}},
			wantErr: "also set",
		},
		{
			name:    "continuationToken with a stray pageNumber block",
			cfg:     &getter.Pagination{Type: "continuationToken", ContinuationToken: &getter.ContinuationTokenConfig{}, PageNumber: ok},
			wantErr: "also set",
		},
		{
			name:    "maxPages unset",
			cfg:     &getter.Pagination{Type: "pageNumber", PageNumber: pageNumberCfg(0, 25, linkSignal())},
			wantErr: "no default",
		},
		{
			name:    "maxPages above the hard ceiling",
			cfg:     &getter.Pagination{Type: "pageNumber", PageNumber: pageNumberCfg(MaxFindByPages+1, 25, linkSignal())},
			wantErr: "ceiling",
		},
		{
			name:    "no response block: no end signal",
			cfg:     &getter.Pagination{Type: "pageNumber", PageNumber: pageNumberCfg(10, 25, nil)},
			wantErr: "no response end-signal",
		},
		{
			name:    "empty response block: no end signal",
			cfg:     &getter.Pagination{Type: "pageNumber", PageNumber: pageNumberCfg(10, 25, &getter.PageNumberResponse{})},
			wantErr: "no response end-signal",
		},
		{
			name: "body signal is a signal",
			cfg: &getter.Pagination{Type: "pageNumber", PageNumber: pageNumberCfg(10, 25, &getter.PageNumberResponse{
				Body: &getter.PageNumberBodySignal{TotalPagesPath: "total_pages"},
			})},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewPaginator(tc.cfg)
			if tc.wantErr == "" {
				if err != nil || p == nil {
					t.Fatalf("got p=%v err=%v, want a paginator", p, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want an error containing %q, got none", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not mention %q", err, tc.wantErr)
			}
		})
	}
}

// TestPageNumberWalksAServerOfMorePagesThanOne is the end-to-end shape of the actual bug: a match that
// lives on a later page. Before pageNumber existed, this returned not-found from page one.
func TestPageNumberWalksAServerOfMorePagesThanOne(t *testing.T) {
	const pageSize = 2
	// 5 items over 3 pages; the target is on the last one.
	all := []string{"a", "b", "c", "d", "target"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		start := 0
		switch page {
		case "1":
			start = 0
		case "2":
			start = 2
		case "3":
			start = 4
		default:
			t.Errorf("unexpected page %q", page)
		}
		end := start + pageSize
		if end > len(all) {
			end = len(all)
		}
		if start < len(all) && end > start+0 && len(all) > start+pageSize {
			w.Header().Set("Link", `<`+r.URL.String()+`>; rel="next"`)
		}
		body := `{"values":[`
		for i, v := range all[start:end] {
			if i > 0 {
				body += ","
			}
			body += `{"name":"` + v + `"}`
		}
		body += `]}`
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	cfg := pageNumberCfg(10, pageSize, &getter.PageNumberResponse{
		Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`},
	})
	p := NewPageNumberPaginator(cfg)
	p.Init()

	found := false
	for i := 0; i < 5 && !found; i++ {
		u, _ := url.Parse(srv.URL + "/things")
		req, _ := http.NewRequest(http.MethodGet, u.String(), nil)
		if err := p.UpdateRequest(req); err != nil {
			t.Fatalf("UpdateRequest: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		buf := make([]byte, 4096)
		n, _ := resp.Body.Read(buf)
		_ = resp.Body.Close()
		body := buf[:n]

		if strings.Contains(string(body), `"target"`) {
			found = true
			break
		}

		// The item count is carried on Page for the real loop, which gets it from
		// ExtractItemsFromResponse.
		count := strings.Count(string(body), `{"name":`)
		verdict, err := p.Next(Page{Response: resp, Body: body, Items: items(count), Index: i})
		if err != nil {
			t.Fatalf("page %d: %v", i, err)
		}
		if verdict == Exhausted {
			t.Fatalf("declared the collection exhausted on page %d, but the match is on page 3 -- "+
				"the findby loop would 404 here and the reconciler would create a duplicate", i+1)
		}
		if verdict != MorePages {
			t.Fatalf("page %d: got %v", i, verdict)
		}
	}

	if !found {
		t.Fatal("never reached the item on page 3")
	}
}

// TestMaxFindByPagesMatchesTheShippedCRD ties this package's hard ceiling to the number the CRD admits.
//
// These are two halves of one limit: the CRD caps what an author may WRITE in maxPages, and this
// constant caps what the findby loop will WALK. If they drift, a RestDefinition passes admission and is
// then cut short by a different, invisible bound -- and a search that stops early is the thing this
// whole package exists to keep from looking like absence.
//
// The fixture read here is rest-dynamic-controller's copy of the CRD oasgen-provider generates. CI's
// crd_drift guard keeps that copy honest, so asserting against it is equivalent to asserting against
// the shipped CRD without reaching across modules.
func TestMaxFindByPagesMatchesTheShippedCRD(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/crds/ogen.krateo.io_restdefinitions.yaml")
	if err != nil {
		t.Fatalf("reading the CRD fixture: %v", err)
	}

	var crd map[string]any
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatalf("parsing the CRD fixture: %v", err)
	}

	node := crd["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
	for _, step := range []string{"properties", "spec", "properties", "resource", "properties", "verbsDescription"} {
		next, ok := node[step].(map[string]any)
		if !ok {
			t.Fatalf("walking the CRD stopped at %q", step)
		}
		node = next
	}
	maxPages, ok := node["items"].(map[string]any)["properties"].(map[string]any)["pagination"].(map[string]any)["properties"].(map[string]any)["pageNumber"].(map[string]any)["properties"].(map[string]any)["maxPages"].(map[string]any)
	if !ok {
		t.Fatal("the CRD has no pageNumber.maxPages: this module and oasgen-provider have drifted apart")
	}

	got, ok := maxPages["maximum"].(float64)
	if !ok {
		t.Fatalf("maxPages has no numeric maximum: %#v", maxPages["maximum"])
	}
	if int(got) != MaxFindByPages {
		t.Fatalf("CRD admits maxPages up to %d but this loop walks at most %d: an author could configure "+
			"a bound that a different, invisible one cuts short", int(got), MaxFindByPages)
	}
}

// TestPageNumberAmbiguousTotalIsResolvedByTheNextPage covers the two-call resolution of issue 1248: a full
// first page whose length equals the declared total is probed, and page two decides.
func TestPageNumberAmbiguousTotalIsResolvedByTheNextPage(t *testing.T) {
	cfg := func(maxPages int) *getter.PageNumberConfig {
		return pageNumberCfg(maxPages, 2, &getter.PageNumberResponse{
			Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
		})
	}
	first := Page{Body: []byte(`{"total_count":2}`), Items: items(2)}

	t.Run("non-empty page two means the total is a page count", func(t *testing.T) {
		p := NewPageNumberPaginator(cfg(10))
		p.Init()
		if got, err := p.Next(first); err != nil || got != MorePages {
			t.Fatalf("first page: got %v, %v; want MorePages", got, err)
		}
		got, err := p.Next(Page{Body: []byte(`{"total_count":2}`), Items: items(2), Index: 1})
		if got != Indeterminate || err == nil {
			t.Fatalf("got %v, %v; want Indeterminate with an error", got, err)
		}
		for _, want := range []string{"total of 2", "first page held 2 items", "next page was non-empty", "page count"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must contain %q", err.Error(), want)
			}
		}
	})

	t.Run("empty page two confirms the total", func(t *testing.T) {
		p := NewPageNumberPaginator(cfg(10))
		p.Init()
		if got, err := p.Next(first); err != nil || got != MorePages {
			t.Fatalf("first page: got %v, %v; want MorePages", got, err)
		}
		got, err := p.Next(Page{Body: []byte(`{"total_count":2}`), Items: nil, Index: 1})
		if err != nil || got != Exhausted {
			t.Fatalf("got %v, %v; want Exhausted with no error", got, err)
		}
	})

	t.Run("suspicion does not survive Init", func(t *testing.T) {
		p := NewPageNumberPaginator(cfg(10))
		p.Init()
		if got, _ := p.Next(first); got != MorePages {
			t.Fatalf("first page: got %v, want MorePages", got)
		}
		// A new walk begins without page two ever being judged. Its first page is not ambiguous (1 item of
		// 5, so more pages); stale suspicion would misjudge it as a non-empty probe page and refuse it.
		// (This row used to use total 1 and expect Exhausted; since issue 1252 that shape is itself a probe.)
		p.Init()
		got, err := p.Next(Page{Body: []byte(`{"total_count":5}`), Items: items(1)})
		if err != nil || got != MorePages {
			t.Fatalf("got %v, %v; want MorePages with no error", got, err)
		}
	})

	t.Run("maxPages ending the probe names the suspected declaration", func(t *testing.T) {
		p := NewPageNumberPaginator(cfg(1))
		p.Init()
		got, err := p.Next(first)
		if got != Indeterminate || err == nil {
			t.Fatalf("got %v, %v; want Indeterminate with an error", got, err)
		}
		for _, want := range []string{"maxPages=1", "total of 2", "page count"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must contain %q", err.Error(), want)
			}
		}
	})
}

// walkServed drives one paginator over a collection of `total` items served `served` at a time, however
// many were requested, and reports how many items were read and on which page the walk concluded. The
// declared total is the honest collection size.
func walkServed(t *testing.T, declared, served, total int) (read, lastPage int, verdict PageResult) {
	t.Helper()
	p := NewPageNumberPaginator(pageNumberCfg(1000, declared, &getter.PageNumberResponse{
		Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
	}))
	p.Init()
	body := []byte(`{"total_count":` + strconv.Itoa(total) + `}`)
	for idx := 0; idx < 1000; idx++ {
		n := served
		if total-read < n {
			n = total - read
		}
		read += n
		v, err := p.Next(Page{Body: body, Items: items(n), Index: idx})
		if err != nil {
			t.Fatalf("page %d: %v", idx+1, err)
		}
		if v != MorePages {
			return read, idx + 1, v
		}
	}
	t.Fatal("walk never concluded")
	return
}

// TestPageNumberTotalItemsIsComparedAgainstItemsRead is issue 1252: the end of a totalItems walk is judged
// from the items that arrived, never from the page size that was requested.
func TestPageNumberTotalItemsIsComparedAgainstItemsRead(t *testing.T) {
	t.Run("declared 100, served 50: reads the whole collection", func(t *testing.T) {
		read, last, v := walkServed(t, 100, 50, 1175)
		if v != Exhausted || read != 1175 {
			t.Fatalf("concluded %v having read %d of 1175 items (page %d); want Exhausted after all 1175", v, read, last)
		}
		if last != 24 {
			t.Fatalf("concluded on page %d, want 24 (1175 items at 50 per page)", last)
		}
	})
	t.Run("control: declared 50, served 50 reads 1175 and stops on page 24", func(t *testing.T) {
		read, last, v := walkServed(t, 50, 50, 1175)
		if v != Exhausted || read != 1175 || last != 24 {
			t.Fatalf("got %v, read %d, page %d; want Exhausted, 1175, 24", v, read, last)
		}
	})
	t.Run("no page size declared walks the same", func(t *testing.T) {
		read, last, v := walkServed(t, 0, 50, 1175)
		if v != Exhausted || read != 1175 || last != 24 {
			t.Fatalf("got %v, read %d, page %d; want Exhausted, 1175, 24", v, read, last)
		}
	})
	t.Run("Init resets the count", func(t *testing.T) {
		p := NewPageNumberPaginator(pageNumberCfg(10, 2, &getter.PageNumberResponse{
			Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
		}))
		p.Init()
		if got, _ := p.Next(Page{Body: []byte(`{"total_count":9}`), Items: items(2)}); got != MorePages {
			t.Fatalf("got %v, want MorePages", got)
		}
		p.Init()
		// Stale count 2 would make this 2+7 >= 9 look exhausted.
		if got, _ := p.Next(Page{Body: []byte(`{"total_count":9}`), Items: items(7)}); got != MorePages {
			t.Fatalf("got %v, want MorePages", got)
		}
	})
}

// TestPageNumberClampedFirstPageWhoseTotalEqualsItsLengthIsProbed is the case the issue-1248 fullness term
// could not see: declared 100, served 50, total 50.
func TestPageNumberClampedFirstPageWhoseTotalEqualsItsLengthIsProbed(t *testing.T) {
	cfg := func() *getter.PageNumberConfig {
		return pageNumberCfg(10, 100, &getter.PageNumberResponse{
			Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
		})
	}
	body := []byte(`{"total_count":50}`)
	t.Run("empty page two confirms the total", func(t *testing.T) {
		p := NewPageNumberPaginator(cfg())
		p.Init()
		if got, err := p.Next(Page{Body: body, Items: items(50)}); err != nil || got != MorePages {
			t.Fatalf("first page: got %v, %v; want MorePages (probe)", got, err)
		}
		if got, err := p.Next(Page{Body: body, Index: 1}); err != nil || got != Exhausted {
			t.Fatalf("got %v, %v; want Exhausted", got, err)
		}
	})
	t.Run("non-empty page two means a page count", func(t *testing.T) {
		p := NewPageNumberPaginator(cfg())
		p.Init()
		if got, _ := p.Next(Page{Body: body, Items: items(50)}); got != MorePages {
			t.Fatalf("first page: got %v, want MorePages", got)
		}
		got, err := p.Next(Page{Body: body, Items: items(50), Index: 1})
		if got != Indeterminate || err == nil || !strings.Contains(err.Error(), "next page was non-empty") {
			t.Fatalf("got %v, %v; want Indeterminate naming the non-empty next page", got, err)
		}
	})
}

// TestPageNumberShortFirstPageIsProbedThenExhausted pins a DELIBERATE change from the issue-1248 fix: a
// short first page (2 items, declared size 10) whose total equals its length used to conclude at once and
// is now probed, ending Exhausted on an empty page two.
func TestPageNumberShortFirstPageIsProbedThenExhausted(t *testing.T) {
	p := NewPageNumberPaginator(pageNumberCfg(10, 10, &getter.PageNumberResponse{
		Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
	}))
	p.Init()
	body := []byte(`{"total_count":2}`)
	if got, err := p.Next(Page{Body: body, Items: items(2)}); err != nil || got != MorePages {
		t.Fatalf("first page: got %v, %v; want MorePages (probe)", got, err)
	}
	if got, err := p.Next(Page{Body: body, Index: 1}); err != nil || got != Exhausted {
		t.Fatalf("got %v, %v; want Exhausted", got, err)
	}
}

// TestPageNumberASingleItemTotalIsNotProbed is issue 1255: the issue-1248 probe is NOT spent at a
// declared total of one, because one is the single value at which it cannot change its own verdict.
//
// Read as a collection size, "1" over one item read means the walk is complete. Read as a per-page count,
// "1" means one page exists and one has been fetched -- also complete. Page two is empty under either
// reading, so the request asks a question whose answer is already determined, and every findby over a
// one-item collection paid for it on every Observe.
//
// The control is the next value up. At a total of two the readings genuinely disagree (two items, all
// read, versus two pages of which one has been fetched), so the probe must still be spent there. Without
// that control this test would pass just as well against a deleted probe, which is the opposite change.
func TestPageNumberASingleItemTotalIsNotProbed(t *testing.T) {
	cfg := func(maxPages int) *getter.PageNumberConfig {
		return pageNumberCfg(maxPages, 2, &getter.PageNumberResponse{
			Body: &getter.PageNumberBodySignal{TotalItemsPath: "total_count"},
		})
	}

	t.Run("SUBJECT: a total of 1 over one item concludes on the first page", func(t *testing.T) {
		p := NewPageNumberPaginator(cfg(10))
		p.Init()
		got, err := p.Next(Page{Body: []byte(`{"total_count":1}`), Items: items(1)})
		if err != nil || got != Exhausted {
			t.Fatalf("got %v, %v; want Exhausted with no error -- no probe page is worth fetching at a total of 1", got, err)
		}
	})

	t.Run("CONTROL: a total of 2 over two items is still probed", func(t *testing.T) {
		p := NewPageNumberPaginator(cfg(10))
		p.Init()
		got, err := p.Next(Page{Body: []byte(`{"total_count":2}`), Items: items(2)})
		if err != nil || got != MorePages {
			t.Fatalf("got %v, %v; want MorePages: at a total of 2 a page count and a collection size disagree", got, err)
		}
	})

	t.Run("newly reachable: maxPages=1 no longer refuses a one-item collection", func(t *testing.T) {
		// The probe page counts against maxPages, so at the smallest legal bound it could never be
		// fetched: a single-item collection ended the walk Indeterminate, naming a probe nobody could run.
		p := NewPageNumberPaginator(cfg(1))
		p.Init()
		got, err := p.Next(Page{Body: []byte(`{"total_count":1}`), Items: items(1)})
		if err != nil || got != Exhausted {
			t.Fatalf("got %v, %v; want Exhausted at maxPages=1", got, err)
		}

		// CONTROL: the same bound with an ambiguous total still refuses and still names the unread probe.
		q := NewPageNumberPaginator(cfg(1))
		q.Init()
		got, err = q.Next(Page{Body: []byte(`{"total_count":2}`), Items: items(2)})
		if got != Indeterminate || err == nil || !strings.Contains(err.Error(), "maxPages=1") {
			t.Fatalf("CONTROL: got %v, %v; want Indeterminate naming maxPages=1", got, err)
		}
	})

	t.Run("CONTROL: a total of 1 against two items read is a different comparison", func(t *testing.T) {
		// total != itemsRead, so this was never the ambiguous shape and the new term must not be what
		// decides it: 2 items read against a declared 1 is Exhausted on the ordinary comparison.
		p := NewPageNumberPaginator(cfg(10))
		p.Init()
		got, err := p.Next(Page{Body: []byte(`{"total_count":1}`), Items: items(2)})
		if err != nil || got != Exhausted {
			t.Fatalf("got %v, %v; want Exhausted", got, err)
		}
	})
}
