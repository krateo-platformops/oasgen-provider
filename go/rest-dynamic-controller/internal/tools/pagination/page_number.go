package pagination

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// pageNumberPaginator implements ?page=N&per_page=M pagination.
//
// This is the strategy the great majority of collection endpoints actually use -- 162 of the 219
// array-returning GETs in GitHub's own OpenAPI document, none of which use a continuation token. Until
// it existed, findby against any of them read page one and reported not-found for everything beyond it,
// and because the reconciler CREATES on not-found, that meant duplicating an external resource that was
// sitting on page two (#119).
//
// Nothing below knows a vendor's spelling. Every varying part -- 0- vs 1-based numbering, the parameter
// names, and above all how the last page is recognised -- comes from the declaration, because an engine
// that special-cased GitHub would just relocate the bug to the next API.
type pageNumberPaginator struct {
	config *getter.PageNumberConfig
	// page is the number to send on the NEXT request.
	page int
	// suspect is set when a first page declared a total ABOVE ONE equal to its own length. A total of one
	// is not suspected: both readings of it end the walk, so the probe could not change the outcome
	// (issue 1255).
	suspect *totalSuspicion
	// itemsRead is the number of items the pages of this walk have actually held, summed as they arrive.
	// It is what a declared total is compared against: the count of items received, never a count
	// derived from the page size that was REQUESTED, because a server may serve fewer than it was asked
	// for (issue 1252).
	itemsRead int
}

type totalSuspicion struct{ total, firstPage int }

// NewPageNumberPaginator creates a paginator for the pageNumber strategy.
func NewPageNumberPaginator(config *getter.PageNumberConfig) Paginator {
	return &pageNumberPaginator{config: config}
}

// Init resets the paginator to the first page of a new walk.
func (p *pageNumberPaginator) Init() {
	p.page = p.config.Request.StartPage
	p.suspect = nil
	p.itemsRead = 0
}

// UpdateRequest sets the page number, and the page size when one is declared.
//
// The page number is sent on the FIRST request too, unlike a continuation token, which by nature cannot
// exist before a first response. Sending it explicitly means the walk does not depend on the server's
// idea of which page "no page parameter" means -- with 0-based APIs that is exactly where an off-by-one
// silently skips or repeats the page a match was on.
func (p *pageNumberPaginator) UpdateRequest(req *http.Request) error {
	cfg := p.config.Request

	if cfg.PageIn != "query" {
		return fmt.Errorf("unsupported pageIn %q: only \"query\" is supported", cfg.PageIn)
	}

	q := req.URL.Query()
	q.Set(cfg.PagePath, strconv.Itoa(p.page))

	if cfg.PageSize > 0 {
		if cfg.SizeIn != "" && cfg.SizeIn != "query" {
			return fmt.Errorf("unsupported sizeIn %q: only \"query\" is supported", cfg.SizeIn)
		}
		if cfg.SizePath == "" {
			return fmt.Errorf("pageSize is set but sizePath is empty: there is no parameter to put it in")
		}
		q.Set(cfg.SizePath, strconv.Itoa(cfg.PageSize))
	}

	req.URL.RawQuery = q.Encode()
	return nil
}

// Next judges the page just fetched.
//
// Read the ordering carefully: maxPages is checked only AFTER a mechanism has said more pages exist, so
// a collection that genuinely ends on the last permitted page is Exhausted rather than truncated. And
// hitting the bound yields Indeterminate, never Exhausted -- "I was told to stop looking" is a different
// answer from "there is nothing there", and only the second one may reach the caller as a 404.
func (p *pageNumberPaginator) Next(page Page) (PageResult, error) {
	verdict, err := p.hasMore(page)
	if err != nil || verdict != MorePages {
		return verdict, err
	}

	// Another page exists. May we go and get it?
	pagesFetched := page.Index + 1
	if pagesFetched >= p.config.MaxPages {
		if s := p.suspect; s != nil {
			// The probe was what asked for another page, and the bound refuses it. Say both, so raising
			// maxPages is not the first of two debugging rounds for one defect.
			p.suspect = nil
			return Indeterminate, fmt.Errorf(
				"pageNumber: stopped after the configured maxPages=%d before the probe page could be read; the declared "+
					"total of %d equals the first page's %d items, which is also what a per-page count looks like, so "+
					"whether totalItemsPath is a collection size or a page count is unresolved -- raise maxPages, and "+
					"check that totalItemsPath holds the size of the whole collection; this is NOT a conclusion that "+
					"the resource is absent", p.config.MaxPages, s.total, s.firstPage)
		}
		return Indeterminate, fmt.Errorf(
			"pageNumber: stopped after the configured maxPages=%d; more pages exist but were not scanned, "+
				"so this is NOT a conclusion that the resource is absent -- raise maxPages or narrow the search",
			p.config.MaxPages)
	}

	p.page++
	return MorePages, nil
}

// hasMore applies whichever end-of-collection mechanism was declared.
//
// Each branch decides between MorePages and Exhausted, or gives up with Indeterminate. The one rule
// running through all three: a mechanism that was DECLARED but cannot be read yields Indeterminate. The
// author said "this is how you will know when to stop"; if that signal is not there, the honest answer
// is that we do not know -- not that the collection ended.
func (p *pageNumberPaginator) hasMore(page Page) (PageResult, error) {
	p.itemsRead += len(page.Items)
	if s := p.suspect; s != nil {
		p.suspect = nil
		if len(page.Items) > 0 {
			// A ContradictedTotalError and NOT a DeclarationError (issue 1266): the contradiction is proven
			// by the next page coming back non-empty, which is a fact about what the server returned. A
			// server that clamps the page size produces it with a correct declaration, so this may not be
			// reported as clearing only by a spec edit.
			return Indeterminate, &ContradictedTotalError{Err: fmt.Errorf(
				"pageNumber: totalItemsPath declared a total of %d and the first page held %d items, but the next page "+
					"was non-empty, so the declared total is a page count, not a collection size; it cannot be used to "+
					"end the walk -- declare a field that holds the size of the whole collection, or use a header signal",
				s.total, s.firstPage)}
		}
		return Exhausted, nil
	}
	resp := p.config.Response

	// No response block: there is no end signal, and none is invented. A page holding fewer items than
	// were requested is NOT evidence of the last page -- a server that clamps the page size below the
	// request returns short pages all the way through. NewPaginator refuses this configuration; the
	// case is still judged here so a paginator built directly can never turn a length into an ending.
	if resp == nil || (resp.Header == nil && resp.Body == nil) {
		return Indeterminate, &DeclarationError{Err: fmt.Errorf(
			"pageNumber: no response signal declared, so whether more pages exist cannot be determined; " +
				"declare response.header or response.body -- an item count is not an end signal")}
	}

	if resp.Header != nil {
		if page.Response == nil {
			return Indeterminate, fmt.Errorf("pageNumber: header signal %q declared but there is no response to read it from", resp.Header.Name)
		}
		raw := page.Response.Header.Values(resp.Header.Name)
		if len(raw) == 0 && resp.Header.AbsentMeans == getter.AbsentMeansLastPage {
			// The author declared that this server omits the header on the final (or only) page. The
			// verdict comes from the header NOT being sent, never from an item count.
			return Exhausted, nil
		}
		if len(raw) == 0 {
			// Header absent. Unlike a continuation token -- whose absence IS the end signal by design --
			// this header was declared as the way to recognise "more pages exist", and a declared source
			// that is not there means the declaration is wrong or the server changed. Deciding "ended"
			// from a signal we never saw is precisely the collapse this package exists to prevent.
			return Indeterminate, fmt.Errorf(
				"pageNumber: declared header %q is absent from the response, so whether more pages exist "+
					"cannot be determined; this is not a conclusion that the collection ended", resp.Header.Name)
		}
		for _, v := range raw {
			if strings.Contains(v, resp.Header.Matches) {
				return MorePages, nil
			}
		}
		// The header IS present and does not carry the marker. That is the mechanism working: GitHub's
		// Link header drops rel="next" on the last page.
		return Exhausted, nil
	}

	// Body signal: compare a total the API reports against how far we have walked.
	total, verdict, err := p.readTotal(page)
	if verdict != MorePages || err != nil {
		return verdict, err
	}

	pagesFetched := page.Index + 1
	if resp.Body.TotalPagesPath != "" {
		if pagesFetched >= total {
			return Exhausted, nil
		}
		return MorePages, nil
	}

	// totalItems: compare the declared total against the items actually read so far.
	//
	// The page size that was REQUESTED is deliberately not consulted anywhere in this branch. A server
	// may serve fewer items per page than it was asked for, and deriving pages from the requested size
	// then overestimates progress and ends the walk early with the collection unread (issue 1252: a
	// requested 100 against a served 50 stopped at 600 of 1175). Counting what arrived has no such
	// dependency, and a quantity that cannot be consulted cannot bring the inference back.
	//
	// One shape is ambiguous: a first page whose length equals the declared total. Read as a collection
	// size it means "complete"; read as a per-page count (a vendor whose `count` is the length of the
	// page it arrives in) it means nothing, and concluding Exhausted would end the walk after one page and
	// let the reconciler create a duplicate (issue 1248). The author's schema cannot tell the two apart,
	// so this is resolved by measurement: return MorePages and remember the suspicion; the NEXT call sees
	// page two. Non-empty page two contradicts the total (Indeterminate, naming the declaration); empty
	// confirms it (Exhausted).
	//
	// The page is NOT required to be full. Fullness is a comparison against the requested size, and a
	// short page is not evidence the server was unwilling to return more (issue 1242): on a server that
	// clamps the page size the page is never "full", so such a guard could not fire there at all. The cost
	// is one extra request whenever a single-page collection of two or more items declares a total equal
	// to its length, which is the common correct case. It is bounded: the walk only reaches the
	// end-of-collection question when nothing matched on page one, so the extra request falls on a walk
	// that was about to return not-found -- the walk whose wrong answer is a duplicate. An empty first
	// page is not probed: total and items agree on an empty collection, and there is nothing a per-page
	// count could be hiding. The page must be the FIRST because only there does "total equals this page"
	// imply "total equals the walk so far". The probe page counts against maxPages like any other page.
	//
	// A total of ONE is the one value where the probe cannot change its own outcome, so it is not spent
	// (issue 1255). Both readings of an ambiguous "1" end the walk right here: as a collection size, one
	// item has been read of one; as a page count, one page has been fetched of one. Page two is empty
	// under either reading, so the probe asks a question whose answer is already determined -- and since
	// the probe counts against maxPages, at maxPages=1 it could not even be asked, which turned a
	// single-item collection into a failed walk. Above one the two readings genuinely disagree (a total
	// of 6 is either six items, all read, or six pages, of which one has been fetched), so one is the
	// only skippable value and this is not a general licence to believe a total.
	//
	// What stays unverified at a total of one is a total wrong under BOTH readings -- a server that says
	// "1" and holds a second page. The 1248 guard does not detect that; it detects the AMBIGUITY, and no
	// total on this path is probed for simple untruth: ten items read against a declared ten is Exhausted
	// on the declaration alone, three lines below. Skipping at one makes the smallest collection cost
	// what every larger unambiguous one already costs.
	if page.Index == 0 && total > 1 && p.itemsRead > 0 && total == p.itemsRead {
		p.suspect = &totalSuspicion{total: total, firstPage: len(page.Items)}
		return MorePages, nil
	}
	if p.itemsRead >= total {
		return Exhausted, nil
	}
	return MorePages, nil
}

// readTotal resolves the declared total from the body. The MorePages verdict it returns on success
// means only "carry on with the comparison"; the caller decides the real outcome.
func (p *pageNumberPaginator) readTotal(page Page) (int, PageResult, error) {
	body := p.config.Response.Body

	path := body.TotalPagesPath
	if path == "" {
		path = body.TotalItemsPath
	}
	if path == "" {
		return 0, Indeterminate, &DeclarationError{Err: fmt.Errorf("pageNumber: response.body declares neither totalPagesPath nor totalItemsPath")}
	}

	v := ResponseValue{In: "body", Path: path}
	raw, present, err := v.Resolve(page)
	if err != nil {
		return 0, Indeterminate, fmt.Errorf("pageNumber: %w", err)
	}
	if !present {
		return 0, Indeterminate, fmt.Errorf(
			"pageNumber: declared body path %q is absent from the response, so whether more pages exist "+
				"cannot be determined; this is not a conclusion that the collection ended", path)
	}

	total, cerr := strconv.Atoi(strings.TrimSpace(raw))
	if cerr != nil {
		// A total that is not a number is a broken declaration, not an ending.
		return 0, Indeterminate, fmt.Errorf("pageNumber: body path %q holds %q, which is not a whole number", path, raw)
	}
	if total < 0 {
		return 0, Indeterminate, fmt.Errorf("pageNumber: body path %q holds a negative total %d", path, total)
	}
	return total, MorePages, nil
}
