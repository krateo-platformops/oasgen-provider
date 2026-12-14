package pagination

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// offsetLimitPaginator walks a collection by WINDOW rather than by page ordinal: ?offset=N&limit=M,
// ?$skip=N&$top=M, ?startAt=N&maxResults=M.
//
// THE WINDOW ADVANCES BY ITEMS RECEIVED. See OffsetLimitConfig for the reasoning; the short version is
// that advancing by the REQUESTED limit steps over everything a server's clamp withheld, and clamps are
// documented and common. Two consequences follow and both are load-bearing here:
//
//  1. An empty page can never be MorePages. The advance is the item count, so a window that returned
//     nothing cannot move, and a walk that called it "more" would request the same window forever. Every
//     branch of next resolves an empty page as Exhausted or Indeterminate.
//  2. Progress is measured in ITEMS, not pages, so the body signal compares a declared total against
//     items actually read -- the same comparison pageNumber's totalItemsPath makes, and for the same
//     reason: request.limit is what the client asked for and says nothing about what arrived.
type offsetLimitPaginator struct {
	config *getter.OffsetLimitConfig
	offset int
	items  int

	// suspect records a declared total that EQUALS the items read so far at the moment it would have
	// ended the walk. A per-page count and an honest total are the same response, so that equality is
	// probed with one more window rather than believed. Mirrors pageNumber's field of the same name;
	// the shape of the ambiguity is identical and so is the remedy.
	suspect *offsetLimitSuspect
}

type offsetLimitSuspect struct {
	total     int
	itemsRead int
}

// NewOffsetLimitPaginator builds a paginator for offset/limit pagination. The declaration is validated
// by NewPaginator, which refuses a block this cannot walk before any request is made.
func NewOffsetLimitPaginator(config *getter.OffsetLimitConfig) Paginator {
	return &offsetLimitPaginator{config: config}
}

func (p *offsetLimitPaginator) Init() {
	p.offset = p.config.Request.StartOffset
	p.items = 0
	p.suspect = nil
}

// UpdateRequest writes the window's start, and its size when one is declared, into the request's query.
//
// Query only, as pageNumber is. A window addressed through a path parameter would make every page a
// different URL path, and an API shaped that way is not offering a window into one collection.
func (p *offsetLimitPaginator) UpdateRequest(req *http.Request) error {
	r := p.config.Request
	if r.OffsetIn != "query" {
		return fmt.Errorf("unsupported offsetIn %q: only \"query\" is supported", r.OffsetIn)
	}
	q := req.URL.Query()
	q.Set(r.OffsetPath, strconv.Itoa(p.offset))
	if r.Limit > 0 {
		if r.LimitIn != "" && r.LimitIn != "query" {
			return fmt.Errorf("unsupported limitIn %q: only \"query\" is supported", r.LimitIn)
		}
		if r.LimitPath == "" {
			return fmt.Errorf("request.limit is set to %d but no limitPath names the parameter to send it in", r.Limit)
		}
		q.Set(r.LimitPath, strconv.Itoa(r.Limit))
	}
	req.URL.RawQuery = q.Encode()
	return nil
}

// Next judges the window just fetched and advances to the next one when the collection continues.
func (p *offsetLimitPaginator) Next(page Page) (PageResult, error) {
	received := len(page.Items)
	p.items += received

	verdict, err := p.hasMore(page, received)
	if err != nil || verdict != MorePages {
		return verdict, err
	}

	pagesFetched := page.Index + 1
	if pagesFetched >= p.config.MaxPages {
		if s := p.suspect; s != nil {
			p.suspect = nil
			return Indeterminate, fmt.Errorf(
				"offsetLimit: stopped after the configured maxPages=%d before the probe window could be read; the "+
					"declared total of %d equals the %d items read, which is also what a per-page count looks like, "+
					"so whether totalItemsPath is a collection size or a page count is unresolved -- raise maxPages, "+
					"and check that totalItemsPath holds the size of the whole collection; this is NOT a conclusion "+
					"that the resource is absent", p.config.MaxPages, s.total, s.itemsRead)
		}
		return Indeterminate, fmt.Errorf(
			"offsetLimit: stopped after the configured maxPages=%d; more items exist but were not scanned, so this "+
				"is NOT a conclusion that the resource is absent -- raise maxPages or narrow the search",
			p.config.MaxPages)
	}

	// The advance, and the whole point of the strategy's one deliberate difference from the vendor's own
	// documentation. received, never p.config.Request.Limit.
	p.offset += received
	return MorePages, nil
}

// hasMore applies whichever stop rule was declared. Exactly one is declarable, and NewPaginator refuses a
// block with neither, so the final branch is unreachable through the factory and is kept as the guard for
// a paginator constructed directly.
func (p *offsetLimitPaginator) hasMore(page Page, received int) (PageResult, error) {
	resp := p.config.Response
	switch {
	case resp != nil && resp.Body != nil:
		return p.hasMoreByTotal(page, received)
	case resp != nil && resp.EndsOnEmptyPage:
		if received == 0 {
			return Exhausted, nil
		}
		return MorePages, nil
	default:
		return Indeterminate, &DeclarationError{Err: fmt.Errorf(
			"offsetLimit: no stop rule is declared: declare response.body.totalItemsPath or " +
				"response.endsOnEmptyPage: true")}
	}
}

// hasMoreByTotal compares a declared total against the items read so far.
func (p *offsetLimitPaginator) hasMoreByTotal(page Page, received int) (PageResult, error) {
	total, verdict, err := p.readTotal(page)
	if err != nil || verdict != MorePages {
		return verdict, err
	}

	// THE PROBE RESOLVED. A previous window suspected the total of being a per-page count; this window
	// answers it. Items arrived past a total that claimed to be the whole collection, so the declaration
	// and the responses contradict each other -- reported as its own class, never as absence and never as
	// a declaration error, because a server clamping the page size can produce it while the declaration
	// is correct (issue 1266).
	if s := p.suspect; s != nil {
		p.suspect = nil
		if received > 0 {
			return Indeterminate, &ContradictedTotalError{Err: fmt.Errorf(
				"offsetLimit: totalItemsPath reported %d, which equalled the %d items read at the time, but the next "+
					"window returned %d more: the declared total is a per-page count or is otherwise not the size of "+
					"the collection, so the walk cannot tell where it ends -- point totalItemsPath at the collection's "+
					"own size, or declare response.endsOnEmptyPage: true instead",
				s.total, s.itemsRead, received)}
		}
		// The probe window came back empty: the total was honest and the collection really did end there.
		return Exhausted, nil
	}

	if p.items < total {
		if received == 0 {
			// The declared total says items remain and the window returned none. Advancing is impossible
			// (the advance is the item count) and concluding absence is wrong, so this is the same
			// contradiction seen from the other side.
			return Indeterminate, &ContradictedTotalError{Err: fmt.Errorf(
				"offsetLimit: totalItemsPath reported %d but the collection ran dry after %d items: a window returned "+
					"nothing while the declared total says more exist, so the walk cannot tell whether the remaining "+
					"items are unreachable (an offset the server caps) or the total is wrong -- this is NOT a "+
					"conclusion that the resource is absent", total, p.items)}
		}
		return MorePages, nil
	}

	// The total has been reached. Before concluding, ask whether it can be a collection size at all.
	//
	// A SINGLE WINDOW THAT MET THE WHOLE DECLARED TOTAL is the signature of a per-page count, and the test
	// is `total <= received` at ANY index -- not just the first. Keying it on the first window alone left
	// a hole: against a server that CLAMPS, a first window of 30 under a per-page count of 50 reads 30 <
	// 50 and continues, and the second window of 50 then reaches 80 >= 50 and would have been reported
	// Exhausted with the collection barely begun. The clamp is the case this whole strategy is built
	// around, so the probe has to survive it.
	if received > 0 && total <= received {
		p.suspect = &offsetLimitSuspect{total: total, itemsRead: p.items}
		return MorePages, nil
	}
	return Exhausted, nil
}

// readTotal resolves the declared total. A declared signal that cannot be read is Indeterminate, never an
// ending: the author said this is how the walk would know to stop, and if it is not there the honest
// answer is that we do not know.
func (p *offsetLimitPaginator) readTotal(page Page) (int, PageResult, error) {
	path := p.config.Response.Body.TotalItemsPath
	if path == "" {
		return 0, Indeterminate, &DeclarationError{Err: fmt.Errorf("offsetLimit: response.body declares no totalItemsPath")}
	}

	v := ResponseValue{In: "body", Path: path}
	raw, present, err := v.Resolve(page)
	if err != nil {
		return 0, Indeterminate, fmt.Errorf("offsetLimit: %w", err)
	}
	if !present {
		return 0, Indeterminate, fmt.Errorf(
			"offsetLimit: declared body path %q is absent from the response, so whether more items exist cannot be "+
				"determined; this is not a conclusion that the collection ended", path)
	}
	total, cerr := strconv.Atoi(strings.TrimSpace(raw))
	if cerr != nil {
		return 0, Indeterminate, fmt.Errorf("offsetLimit: body path %q holds %q, which is not a whole number", path, raw)
	}
	if total < 0 {
		return 0, Indeterminate, fmt.Errorf("offsetLimit: body path %q holds a negative total %d", path, total)
	}
	return total, MorePages, nil
}
