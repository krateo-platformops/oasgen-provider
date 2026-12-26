package pagination

import (
	"errors"
	"fmt"
	"net/http"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// MaxFindByPages is the hard ceiling on a paginated findby walk -- a runaway backstop, deliberately far
// above any real search. It is NOT the per-resource bound an author configures: that is pageNumber's
// `maxPages`, which must sit at or below this.
//
// It lives here rather than in the client package because both ends need it and it must be ONE number:
// the factory validates a declaration against it, and the findby loop enforces it for strategies that
// carry no bound of their own. Two copies would let a declaration pass validation and then be cut short
// by a different limit.
const MaxFindByPages = 1000

// Paginator defines the interface for a pagination strategy.
type Paginator interface {
	// Init initializes the paginator for a new sequence of calls.
	Init()

	// UpdateRequest modifies an http.Request with the correct parameters for the current page/token.
	UpdateRequest(req *http.Request) error

	// Next judges the page just fetched and, when another exists, advances internal state to fetch it.
	//
	// It returns a THREE-valued PageResult rather than a bool. The bool it replaced meant both "the
	// collection ended" and "I cannot tell", and the caller turned either into a 404 -- which the
	// reconciler acts on by creating. See PageResult for why that had to become unrepresentable.
	Next(p Page) (PageResult, error)
}

// DeclarationError marks a paginator failure that comes from what the RestDefinition DECLARES, as opposed
// to what one response happened to contain. It is the line between two classes of Indeterminate:
//
//   - declaration errors (this type): the same declaration refuses identically on every pass, whatever
//     the server returns, because nothing but the declaration was read. Only an edit to the
//     RestDefinition clears it (clearsBy: spec). These are NewPaginator refusing a block, a pageNumber
//     block with no declared end signal, and a response.body declaring neither total path.
//   - walk outcomes (NOT this type): a declared header absent from one response, a body path that does
//     not parse on one page, maxPages exhausted. The next pass may see a different response or a larger
//     collection, so calling the declaration wrong would be a guess.
//
// THE PAGE-COUNT CONTRADICTION USED TO BE IN THIS TYPE AND IS NOT ANY MORE (issue 1266). It is a
// ContradictedTotalError now. The reason is not taxonomy: a reason carried by this type is reported as
// clearsBy spec and, downstream, as terminal -- and that contradiction is READ OFF VENDOR RESPONSES (a
// next page that came back non-empty), so a server that clamps a page size can produce it while the
// declaration is correct. A terminal row that is sometimes wrong fails an install that would have
// worked; see ContradictedTotalError.
//
// Both classes yield the Indeterminate verdict, so a consumer must key on this type and never on the
// verdict. It is carried in the error chain, so errors.As finds it through any %w wrapping.
type DeclarationError struct {
	Err error
}

func (e *DeclarationError) Error() string { return e.Err.Error() }
func (e *DeclarationError) Unwrap() error { return e.Err }

// IsDeclarationError reports whether err is, or wraps, a DeclarationError.
func IsDeclarationError(err error) bool {
	var de *DeclarationError
	return errors.As(err, &de)
}

// ContradictedTotalError marks the one paginator failure that is proven by what the VENDOR RETURNED
// rather than by what the RestDefinition declares: a declared total that equals the first page's item
// count, where the next page then came back non-empty, so the "total" is a per-page count and cannot
// end the walk (issue 1248).
//
// IT IS NOT A DeclarationError, and that is the whole point of the split (issue 1266). The declaration
// may be perfectly correct and still produce this: a server that CLAMPS the page size below the
// requested one returns a total and a first page that agree by arithmetic, not by misdeclaration. So
// the honest routes are controller, outside and spec -- a wrong total served once clears on the next
// observe with no change at all -- which is exactly what a terminal row may not say.
//
// WHY A SEPARATE REASON RATHER THAN A COUNTER. Writing it only after two consecutive observations was
// the alternative considered in issue 1266. It keeps one string meaning two causes, which a consumer
// keying on the string cannot see through, and it needs the count to live in status across passes. A
// distinct reason says what happened and gets its own clearsBy.
//
// Carried in the error chain, so errors.As finds it through any %w wrapping.
type ContradictedTotalError struct {
	Err error
}

func (e *ContradictedTotalError) Error() string { return e.Err.Error() }
func (e *ContradictedTotalError) Unwrap() error { return e.Err }

// IsContradictedTotal reports whether err is, or wraps, a ContradictedTotalError.
//
// A caller classifying a refusal must test this BEFORE IsDeclarationError if the two ever come to
// overlap. Today they cannot: the types are siblings and neither wraps the other, which is deliberate --
// a consumer that tested only IsDeclarationError would otherwise silently keep reporting the old reason.
func IsContradictedTotal(err error) bool {
	var ce *ContradictedTotalError
	return errors.As(err, &ce)
}

// NewPaginator is a factory that returns the correct paginator based on config.
//
// Every error it returns is a DeclarationError: it inspects nothing but the declaration.
func NewPaginator(config *getter.Pagination) (Paginator, error) {
	pg, err := newPaginator(config)
	if err != nil {
		return nil, &DeclarationError{Err: err}
	}
	return pg, nil
}

func newPaginator(config *getter.Pagination) (Paginator, error) {
	if config == nil {
		return nil, nil // No pagination configured
	}

	switch config.Type {
	case "continuationToken":
		// Ensure that the ContinuationToken config is not nil to avoid panics.
		if config.ContinuationToken == nil {
			return nil, fmt.Errorf("pagination type is 'continuationToken' but the continuationToken config block is missing")
		}
		// Two strategies declared at once has no defensible reading: the type field picks one, so the
		// other block is either a leftover or a misunderstanding, and silently honouring the type would
		// hide whichever one the author actually meant. CRDs reject this at admission; this is the guard
		// for RestDefinitions that predate those rules.
		if config.PageNumber != nil {
			return nil, fmt.Errorf("pagination type is 'continuationToken' but a 'pageNumber' config block is also set")
		}
		if config.OffsetLimit != nil {
			return nil, fmt.Errorf("pagination type is 'continuationToken' but an 'offsetLimit' config block is also set")
		}
		// maxPages is OPTIONAL here, unlike pageNumber's, because this strategy's default end signal is
		// token absence and that terminates a walk on its own. Zero means "no author bound", which is
		// valid and is what every pre-0.73.0 continuationToken RestDefinition carries.
		//
		// The ceiling still applies when one IS set, for the same reason pageNumber's does: a bound above
		// the hard findby backstop is a number that can never be reached, and a knob that silently does
		// nothing is worse than no knob.
		if config.ContinuationToken.MaxPages > MaxFindByPages {
			return nil, fmt.Errorf("continuationToken maxPages=%d exceeds the hard findby ceiling of %d", config.ContinuationToken.MaxPages, MaxFindByPages)
		}
		return NewContinuationTokenPaginator(config.ContinuationToken), nil
	case "pageNumber":
		if config.PageNumber == nil {
			return nil, fmt.Errorf("pagination type is 'pageNumber' but the pageNumber config block is missing")
		}
		if config.ContinuationToken != nil {
			return nil, fmt.Errorf("pagination type is 'pageNumber' but a 'continuationToken' config block is also set")
		}
		if config.OffsetLimit != nil {
			return nil, fmt.Errorf("pagination type is 'pageNumber' but an 'offsetLimit' config block is also set")
		}
		// maxPages has no default on purpose -- the author states how far the search may go. Zero means
		// the field was never set (an old RestDefinition, or hand-written JSON), and defaulting it here
		// would silently pick a bound nobody chose. Refuse instead: a walk that cannot start is visible,
		// whereas one that stops at an invented limit looks like absence.
		if config.PageNumber.MaxPages <= 0 {
			return nil, fmt.Errorf("pagination type is 'pageNumber' but maxPages is not set (got %d): it is required and has no default", config.PageNumber.MaxPages)
		}
		if config.PageNumber.MaxPages > MaxFindByPages {
			return nil, fmt.Errorf("pageNumber maxPages=%d exceeds the hard findby ceiling of %d", config.PageNumber.MaxPages, MaxFindByPages)
		}
		// A response end-signal is REQUIRED. There used to be a fallback -- a page shorter than
		// request.pageSize was the last -- but that compares against what the CLIENT asked for, and a
		// server that clamps page size below the request (documented maxima such as 100 are common)
		// would end the walk on page one and report the collection complete. A short page is
		// undecidable from one response, so the rule was removed rather than repaired. This is the guard
		// for RestDefinitions that predate the admission rule; refusing here is visible, whereas
		// guessing looks like absence and the reconciler creates on absence.
		if resp := config.PageNumber.Response; resp == nil || (resp.Header == nil && resp.Body == nil) {
			return nil, fmt.Errorf("pagination type is 'pageNumber' but no response end-signal is declared: " +
				"declare pageNumber.response.header (e.g. Link containing rel=\"next\") or pageNumber.response.body " +
				"(totalPagesPath or totalItemsPath); a page shorter than the requested size is not evidence of the last page")
		}
		return NewPageNumberPaginator(config.PageNumber), nil
	case "offsetLimit":
		if config.OffsetLimit == nil {
			return nil, fmt.Errorf("pagination type is 'offsetLimit' but the offsetLimit config block is missing")
		}
		if config.PageNumber != nil {
			return nil, fmt.Errorf("pagination type is 'offsetLimit' but a 'pageNumber' config block is also set")
		}
		if config.ContinuationToken != nil {
			return nil, fmt.Errorf("pagination type is 'offsetLimit' but a 'continuationToken' config block is also set")
		}
		// maxPages is REQUIRED, as pageNumber's is and unlike continuationToken's. A token walk ends when
		// the vendor stops issuing tokens, which terminates on its own; a window walk ends only when the
		// author's stop rule says so, and both stop rules available here can be defeated by a vendor (a
		// capped offset window makes an empty page a lie, a per-page count posing as a total makes the
		// comparison one). A bound the author chose is the backstop for both.
		if config.OffsetLimit.MaxPages <= 0 {
			return nil, fmt.Errorf("pagination type is 'offsetLimit' but maxPages is not set (got %d): it is required and has no default", config.OffsetLimit.MaxPages)
		}
		if config.OffsetLimit.MaxPages > MaxFindByPages {
			return nil, fmt.Errorf("offsetLimit maxPages=%d exceeds the hard findby ceiling of %d", config.OffsetLimit.MaxPages, MaxFindByPages)
		}
		// EXACTLY ONE stop rule. Neither is refused for the reason pageNumber's missing end signal is: a
		// window walk advances by what it received, so with no rule at all an empty page is undecidable
		// and the walk would reread one window forever. BOTH is refused because they can disagree -- a
		// total reached while pages keep arriving, or an empty page before the total -- and a walk cannot
		// honour two authorities on the same question. The author says which one the vendor supports.
		ol := config.OffsetLimit.Response
		hasBody := ol != nil && ol.Body != nil
		endsEmpty := ol != nil && ol.EndsOnEmptyPage
		if !hasBody && !endsEmpty {
			return nil, fmt.Errorf("pagination type is 'offsetLimit' but no stop rule is declared: " +
				"declare offsetLimit.response.body.totalItemsPath, or offsetLimit.response.endsOnEmptyPage: true " +
				"if the vendor reports no total and a window returning zero items is the end of the collection")
		}
		if hasBody && endsEmpty {
			return nil, fmt.Errorf("pagination type is 'offsetLimit' declares BOTH response.body and " +
				"response.endsOnEmptyPage: exactly one stop rule may be declared, because the two can disagree on " +
				"the same response and neither is then authoritative")
		}
		if hasBody && ol.Body.TotalItemsPath == "" {
			return nil, fmt.Errorf("pagination type is 'offsetLimit' declares response.body but no totalItemsPath: " +
				"there is no totalPagesPath counterpart, because a page count cannot be turned into an offset " +
				"without assuming the page size a server's clamp breaks")
		}
		if config.OffsetLimit.Request.OffsetPath == "" {
			return nil, fmt.Errorf("pagination type is 'offsetLimit' but request.offsetPath is empty: name the " +
				"parameter carrying the window start, e.g. offset, $skip or startAt")
		}
		if config.OffsetLimit.Request.StartOffset < 0 {
			return nil, fmt.Errorf("offsetLimit request.startOffset is %d: a window cannot start before the "+
				"collection does", config.OffsetLimit.Request.StartOffset)
		}
		return NewOffsetLimitPaginator(config.OffsetLimit), nil
	// other pagination types can be added here
	default:
		return nil, fmt.Errorf("unsupported pagination type: %s", config.Type)
	}
}

// ErrMaxPagesReached reports that a walk stopped because it reached the bound its author declared, and
// NOT because the collection ended.
//
// It exists so that a caller does not have to re-derive that fact from a page counter of its own. Both
// outcomes arrive as Indeterminate -- "I was told to stop looking" and "I could not read the page" -- and
// they leave the same status behind, so the only thing that separates them is which error came with the
// verdict. A caller counting its own pages to tell them apart is a SECOND derivation of something this
// package already knows, and two derivations of one fact disagree silently: this package counts
// page.Index+1 while a caller naturally counts pages it has fetched, and the two are off by one at exactly
// the moment the distinction is needed.
//
// Wrap it, never return it bare, so the message still says which strategy stopped and at what bound.
var ErrMaxPagesReached = errors.New("the declared maxPages bound was reached, so the collection was not read to its end")
