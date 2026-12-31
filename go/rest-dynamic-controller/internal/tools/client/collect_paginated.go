package restclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/jqengine"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pagination"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pathparsing"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Reasons for a collecting walk that did not finish. They are WALK OUTCOMES, not facts about the
// RestDefinition: the evidence is a response, and a later pass may well succeed with nothing edited. That
// is why neither reuses PaginationNotWalkable, whose own comment excludes outcomes like these, and why
// both stay OFF plumbing's terminal table -- a wait over one of them is slower to fail and never wrong.
//
// The word "Exhausted" is deliberately absent from both. The walker uses it for the collection genuinely
// ending, which is this feature's SUCCESS case, so spending it on a failure would invert the vocabulary at
// the one point where the distinction decides what an operator does next.
const (
	// ReasonPaginationIncompleteAtMaxPages: the collection is longer than the declared page bound.
	ReasonPaginationIncompleteAtMaxPages = "PaginationIncompleteAtMaxPages"
	// ReasonPaginationPageUnreadable: a page could not be read -- an error, or a missing or unreadable
	// end signal.
	ReasonPaginationPageUnreadable = "PaginationPageUnreadable"
)

// IncompleteWalkError reports a collecting walk that did not reach the end of the collection.
//
// IT EXISTS SO THE CALLER CANNOT MISTAKE A PARTIAL READ FOR A RESULT. A collecting get's whole purpose is
// to mirror a complete collection, so there is no partial answer worth returning: the items read so far are
// deliberately NOT carried on this error. A caller holding them would eventually write them, and a list
// that looks complete and is short is worse than no list at all.
type IncompleteWalkError struct {
	// Reason is one of the two constants above, as written to the condition.
	Reason string
	// PagesRead is how many pages were read before stopping -- the number an operator needs to tell
	// "the bound is too low" from "page 3 is broken".
	PagesRead int
	Inner     error
}

func (e *IncompleteWalkError) Error() string {
	return fmt.Sprintf("collecting walk stopped after %d page(s) without reaching the end of the collection (%s): %v",
		e.PagesRead, e.Reason, e.Inner)
}

// NO Unwrap, DELIBERATELY, and this is load-bearing rather than an omission.
//
// IsNotFoundError is errors.As-based, so an Unwrap here would let a 404 served on page 7 be classified as
// "the resource does not exist" by every caller that asks that question -- and the reconciler answers
// not-found by CREATING. A collection that demonstrably existed a page ago would be duplicated at the
// vendor. Keeping the cause unreachable to errors.As makes that impossible by construction, instead of
// relying on each call site checking for this type first. The cause is still in Error() for an operator,
// and in the condition message.
//
// Anything that genuinely needs the cause reads the Inner field directly, which is an explicit act rather
// than a classification that happens to match.

// CollectPaginated reads EVERY page of a collection and returns the pages joined into one body.
//
// It is a separate walk from WalkPaginated rather than a mode of it, because the two disagree at every
// terminal point and agree only on how a page is fetched. A findby stops at the first match, discards the
// other items it saw, and turns the end of the collection into a synthesised 404 -- all three correct for
// "is my resource in here", all three wrong for "show me everything". Threading a boolean through one loop
// would put those opposite meanings on the same lines and invite a later edit to fix one and break the
// other.
//
// THE JOINED BODY keeps the vendor's item shape: the items are NOT passed through normalizeItems, which
// reshapes each one into the CR's shape for comparison and is meaningless when the items ARE the payload.
// The envelope is the LAST page's, with itemsPath replaced by every item in page order, so a definition
// that reads a count or a timestamp off the envelope still finds it. responseTransform is not applied here:
// it runs ONCE on this joined body, at the caller.
//
// A 404 ON THE FIRST PAGE is returned unchanged, keeping today's meaning for a get -- the resource is
// absent. A 404 on a LATER page is an unfinished walk, because the collection demonstrably existed a page
// ago.
func (u *UnstructuredClient) CollectPaginated(
	ctx context.Context,
	cli *http.Client,
	path string,
	opts *RequestConfiguration,
	getAction *getter.VerbsDescription,
) (Response, error) {
	if opts == nil {
		return Response{}, errNilRequestConfiguration
	}
	if getAction == nil || getAction.Pagination == nil {
		// Not reachable through APICallBuilder, which only routes here when both are set. Defended anyway:
		// a nil here would otherwise read as "no pages to collect" and return an empty list as a result.
		return Response{}, fmt.Errorf("collecting walk requires a verb declaring pagination")
	}
	itemsPath := getAction.ItemsPath
	if itemsPath == "" {
		// The CRD refuses this (a paginated get must declare itemsPath), so reaching it means the
		// definition predates the rule or validation was bypassed. Inferring the collection's location
		// here would make the joined envelope a guess.
		return Response{}, fmt.Errorf("collecting walk requires itemsPath: without it the joined envelope has nowhere to put the items")
	}
	segs, perr := pathparsing.ParsePath(itemsPath)
	if perr != nil || len(segs) == 0 {
		return Response{}, fmt.Errorf("itemsPath %q is not a valid path: %v", itemsPath, perr)
	}

	// Same marking as FindBy: this is a collection read, and do() needs to know before the first request.
	opts.CollectionRead = true

	paginator, err := pagination.NewPaginator(getAction.Pagination)
	if err != nil {
		return Response{}, fmt.Errorf("failed to create paginator: %w", err)
	}
	if paginator == nil {
		return Response{}, fmt.Errorf("pagination is declared on this get but produced no paginator")
	}
	paginator.Init()

	declaredMax := declaredMaxPages(getAction.Pagination)

	collected := []interface{}{}
	var lastEnvelope map[string]interface{}
	pagesRead := 0

	for {
		if pagesRead >= pagination.MaxFindByPages {
			// The runaway backstop. Reported as the bound outcome rather than as a transport fault: the
			// collection really is longer than we are willing to read.
			return Response{}, &IncompleteWalkError{
				Reason:    ReasonPaginationIncompleteAtMaxPages,
				PagesRead: pagesRead,
				Inner: fmt.Errorf("reached the hard ceiling of %d pages; declare a smaller collection or a narrower read",
					pagination.MaxFindByPages),
			}
		}
		pagesRead++

		response, httpResp, cerr := u.CallForPagination(ctx, cli, path, opts, paginator)
		if cerr != nil {
			if pagesRead == 1 {
				// First page: a 404 here still means "this collection is not there", which is what a get
				// has always meant. Returned unchanged so IsNotFoundError keeps working at the caller.
				return Response{}, cerr
			}
			return Response{}, &IncompleteWalkError{
				Reason:    ReasonPaginationPageUnreadable,
				PagesRead: pagesRead,
				Inner:     fmt.Errorf("reading page %d: %w", pagesRead, cerr),
			}
		}

		itemList, xerr := ExtractItemsFromResponseFor(response.ResponseBody, itemsPath, u.IdentifierFields)
		if xerr != nil {
			return Response{}, &IncompleteWalkError{
				Reason:    ReasonPaginationPageUnreadable,
				PagesRead: pagesRead,
				Inner:     fmt.Errorf("extracting items from page %d: %w", pagesRead, xerr),
			}
		}
		// Page order is the vendor's order, and it is preserved: a consumer comparing two reads of a
		// collection reads a reordering as a change.
		collected = append(collected, itemList...)
		if m, ok := response.ResponseBody.(map[string]interface{}); ok {
			lastEnvelope = m
		}

		bodyBytes, _ := json.Marshal(response.ResponseBody)
		verdict, verr := paginator.Next(pagination.Page{
			Response: httpResp,
			Body:     bodyBytes,
			Items:    itemList,
			Index:    pagesRead - 1,
		})
		if verr != nil {
			// NOT every error here is an unreadable page. The paginator reports its own declared bound as
			// Indeterminate WITH an error -- "I was told to stop looking" -- and this block used to answer
			// all of them with PaginationPageUnreadable, which is what
			// TestCollectPaginatedStopsAtDeclaredMaxPages caught on its first ever execution. The two leave
			// the same status behind, so the reason is the only thing that separates them.
			//
			// It is told apart HERE, not in the verdict switch below, because this return fires first: an
			// error from Next never reaches that switch at all. Putting the check there instead looks right,
			// compiles, and is unreachable -- which is how it was first written.
			reason := ReasonPaginationPageUnreadable
			if errors.Is(verr, pagination.ErrMaxPagesReached) {
				reason = ReasonPaginationIncompleteAtMaxPages
			}
			return Response{}, &IncompleteWalkError{
				Reason:    reason,
				PagesRead: pagesRead,
				Inner:     fmt.Errorf("determining whether more pages exist after page %d: %w", pagesRead, verr),
			}
		}

		switch verdict {
		case pagination.MorePages:
			if declaredMax > 0 && pagesRead >= declaredMax {
				// The vendor says there is more and the author said stop. That is the bound, not a fault,
				// and it must not read as the end of the collection.
				return Response{}, &IncompleteWalkError{
					Reason:    ReasonPaginationIncompleteAtMaxPages,
					PagesRead: pagesRead,
					Inner:     fmt.Errorf("the collection continues past the declared maxPages of %d", declaredMax),
				}
			}
			continue
		case pagination.Exhausted:
			// SUCCESS, including at zero items: an empty collection that ended is an empty array, never a
			// synthesised 404. That inversion is the whole point of a separate walk.
			body, jerr := joinedBody(lastEnvelope, segs, collected)
			if jerr != nil {
				// The pages were all read; assembling them failed. Reported as unreadable rather than as a
				// bound outcome, because nothing here is about how many pages there were.
				return Response{}, &IncompleteWalkError{
					Reason:    ReasonPaginationPageUnreadable,
					PagesRead: pagesRead,
					Inner:     fmt.Errorf("joining %d pages: %w", pagesRead, jerr),
				}
			}
			return Response{
				ResponseBody: body,
				Normalized:   false,
				statusCode:   response.statusCode,
			}, nil
		default: // pagination.Indeterminate
			// The paginator could not tell. Two causes, and they are told apart BY THE ERROR IT RETURNED,
			// not by a page count of our own: the paginator counts page.Index+1 and this loop counts pages
			// fetched, and the two are off by one at exactly the moment the distinction is needed. That
			// off-by-one is why TestCollectPaginatedStopsAtDeclaredMaxPages read PaginationPageUnreadable
			// for a walk stopped by its own bound -- a second derivation of a fact the paginator already
			// had. Neither cause may become "the collection ended".
			if errors.Is(verr, pagination.ErrMaxPagesReached) {
				return Response{}, &IncompleteWalkError{
					Reason:    ReasonPaginationIncompleteAtMaxPages,
					PagesRead: pagesRead,
					Inner:     fmt.Errorf("stopped at the declared maxPages of %d without reaching the end of the collection", declaredMax),
				}
			}
			return Response{}, &IncompleteWalkError{
				Reason:    ReasonPaginationPageUnreadable,
				PagesRead: pagesRead,
				Inner:     fmt.Errorf("the declared end signal was missing or unreadable on page %d", pagesRead),
			}
		}
	}
}

// joinedBody rebuilds the envelope: the last page's fields, with itemsPath holding every item.
//
// The last page's envelope rather than the first page's because its non-item fields describe the state at
// the end of the walk, which is when the read concluded. A vendor whose envelope carries a total reports
// the same total on every page; one whose envelope carries a cursor reports the final one, which is the
// honest thing to mirror.
func joinedBody(lastEnvelope map[string]interface{}, segs []string, collected []interface{}) (map[string]interface{}, error) {
	// EVERY value here must be made JSON-canonical before it is written into an unstructured body, and the
	// reason is not obvious from this file.
	//
	// handleResponse decodes every response body as JSON and then round-trips it through gopkg.in/yaml.v3,
	// and yaml.v3 renders an integral number as a Go `int` where encoding/json gives a float64. So every
	// item this walk collected carries plain ints for the vendor's integers. unstructured.SetNestedSlice
	// deep-copies what it is handed through runtime.DeepCopyJSONValue, which does not ERROR on an int --
	// it PANICS ("cannot deep copy int"), taking down the whole controller for every object of that kind.
	//
	// The previous comment here said errors "cannot come from the data" and discarded the error. Both halves
	// were wrong in the same way: the failure is not an error at all, so discarding the error could not have
	// revealed it, and the data is exactly where it comes from. A consumer hit this on the first observe of
	// a paginated get -- the controller panicked and went into BackOff, never becoming ready.
	//
	// Nothing else in the controller deep-copied a vendor body into an unstructured map, which is why a
	// collecting walk is the first caller to meet it. jqengine.Canonical's own doc comment already asked
	// callers that "write arbitrary values into an unstructured map" to route them through it first; this
	// one did not.
	//
	// The envelope is canonicalised too, not only the items: its own integers reach the same places by the
	// same route, and a joined body that is canonical in one half and not the other is a trap for the next
	// reader. The two calls cover disjoint data, so neither pays for the other.
	items, err := jqengine.Canonical(collected)
	if err != nil {
		return nil, fmt.Errorf("normalising the collected items: %w", err)
	}
	itemList, ok := items.([]interface{})
	if !ok {
		// Canonical round-trips through JSON, which maps a slice to a slice. Defended rather than asserted
		// because the alternative is handing SetNestedSlice something it panics on.
		return nil, fmt.Errorf("normalising the collected items produced %T, not an array", items)
	}

	out := map[string]interface{}{}
	for k, v := range lastEnvelope {
		cv, cerr := jqengine.Canonical(v)
		if cerr != nil {
			return nil, fmt.Errorf("normalising envelope field %q: %w", k, cerr)
		}
		out[k] = cv
	}

	if err := unstructured.SetNestedSlice(out, itemList, segs...); err != nil {
		// Reachable only if a canonicalised envelope value sits on the itemsPath and is not a map, which is
		// the vendor contradicting the author's declared path rather than anything this walk did.
		return nil, fmt.Errorf("placing the collected items at the declared itemsPath: %w", err)
	}
	return out, nil
}

// declaredMaxPages reads the author's bound, whichever strategy is declared. 0 means none was set, which
// only continuationToken permits -- and the CRD refuses even that on a get, because a collecting walk has
// no early exit on a match.
func declaredMaxPages(p *getter.Pagination) int {
	switch {
	case p == nil:
		return 0
	case p.ContinuationToken != nil:
		return p.ContinuationToken.MaxPages
	case p.PageNumber != nil:
		return p.PageNumber.MaxPages
	case p.OffsetLimit != nil:
		return p.OffsetLimit.MaxPages
	}
	return 0
}
