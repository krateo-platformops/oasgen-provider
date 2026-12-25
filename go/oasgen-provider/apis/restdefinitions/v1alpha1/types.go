package v1alpha1

import (
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Pagination defines the pagination strategy for a "findby" action.
//
// WHY THIS MATTERS MORE THAN IT LOOKS: a findby that stops before the end returns not-found, and the
// reconciler CREATES on not-found. So a collection whose match sits beyond the first page does not
// merely fail to be found -- the controller creates a duplicate of it. Declaring pagination correctly
// is therefore a correctness requirement, not a performance one (#119).
// +kubebuilder:validation:XValidation:rule="self.type == 'continuationToken' ? has(self.continuationToken) : true",message="continuationToken configuration must be provided when type is 'continuationToken'"
// +kubebuilder:validation:XValidation:rule="self.type == 'pageNumber' ? has(self.pageNumber) : true",message="pageNumber configuration must be provided when type is 'pageNumber'"
// +kubebuilder:validation:XValidation:rule="self.type == 'continuationToken' ? !has(self.pageNumber) : true",message="pageNumber must not be set when type is 'continuationToken'"
// +kubebuilder:validation:XValidation:rule="self.type == 'pageNumber' ? !has(self.continuationToken) : true",message="continuationToken must not be set when type is 'pageNumber'"
// ONE rule covers offsetLimit in both directions, where the four above take two rules per strategy.
// Every XValidation at this level is costed once per entry of verbsDescription, which is unbounded, so
// a new strategy adds the fewest rules that say the same thing rather than matching the shape above.
// +kubebuilder:validation:XValidation:rule="self.type == 'offsetLimit' ? (has(self.offsetLimit) && !has(self.pageNumber) && !has(self.continuationToken)) : !has(self.offsetLimit)",message="when type is 'offsetLimit' the offsetLimit block is required and no other strategy block may be set; when it is not, offsetLimit must not be set"
type Pagination struct {
	// Type specifies the pagination strategy.
	// +kubebuilder:validation:Enum=continuationToken;pageNumber;offsetLimit
	// +required
	Type string `json:"type"`
	// Configuration for 'continuationToken' pagination. Required if type is 'continuationToken'.
	// +optional
	ContinuationToken *ContinuationTokenConfig `json:"continuationToken,omitempty"`
	// Configuration for 'pageNumber' pagination. Required if type is 'pageNumber'.
	// +optional
	PageNumber *PageNumberConfig `json:"pageNumber,omitempty"`

	// Configuration for 'offsetLimit' pagination. Required if type is 'offsetLimit'.
	//
	// THE NOTE THAT USED TO STAND HERE WAS WRONG ON ITS ONE LOAD-BEARING DETAIL. It recorded this
	// strategy as "pageNumber with offsetPath/limitPath and an advance of limit rather than 1", which is
	// the obvious reading of any vendor's own documentation and silently skips items: a server is free to
	// clamp a requested limit, and advancing by the limit the CLIENT asked for steps over everything the
	// clamp withheld. The walk advances by the items actually RECEIVED. See OffsetLimitConfig.
	// +optional
	OffsetLimit *OffsetLimitConfig `json:"offsetLimit,omitempty"`
}

// OffsetLimitConfig configures offset pagination -- ?offset=N&limit=M, ?$skip=N&$top=M,
// ?startAt=N&maxResults=M. It addresses a WINDOW into the collection where pageNumber addresses a page
// ordinal.
//
// THE WINDOW ADVANCES BY THE ITEMS RECEIVED, not by the declared limit, and that is the one place this
// strategy deliberately departs from how vendors document their own paging. A server may clamp a
// requested limit -- documented maxima such as 100 are common -- and advancing by the requested limit
// after a clamped page steps straight over every item the clamp withheld. The collection is then
// reported complete having read a fraction of it: the same silent miss that got the short-page rule
// deleted in 1.14.0 rather than repaired.
//
// The cost of advancing by what arrived is a vendor that filters server-side AFTER windowing, which can
// return an empty window with items still beyond it. That terminates early, where the clamp reads the
// wrong answer silently, and it is rare where the clamp is common.
//
// Nothing here names a vendor. The parameter names, the base offset and above all how the END is
// recognised are all declared, because they vary in every part.
type OffsetLimitConfig struct {
	// Request: how the window's start, and optionally its size, are sent.
	// +required
	Request OffsetLimitRequest `json:"request"`
	// Response: how the end of the collection is recognised. Exactly one stop rule.
	//
	// REQUIRED, unlike pageNumber's, and the difference is not an inconsistency. That one is optional in
	// the schema only so a RestDefinition stored before its rule existed keeps validating on update. No
	// stored definition can declare this strategy -- the type enum did not accept 'offsetLimit' until
	// this release -- so there is nothing to grandfather and the rule can be enforced where it belongs.
	// +required
	Response *OffsetLimitResponse `json:"response"`
	// MaxPages bounds the walk. REQUIRED with no default, as pageNumber's is and unlike
	// continuationToken's: a token walk ends when the vendor stops issuing tokens, which terminates on
	// its own, while both stop rules available here can be defeated by a vendor -- a capped offset window
	// makes an empty page a lie, and a per-page count posing as a total makes the comparison one.
	//
	// Exhausting it is reported as its own outcome, NEVER as not-found.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +required
	MaxPages int `json:"maxPages"`
}

// OffsetLimitRequest declares how the window is addressed.
type OffsetLimitRequest struct {
	// Where the offset goes. Only "query" is supported: a window addressed through the path would make
	// every page a different URL, and an API shaped that way is not offering one collection.
	// +kubebuilder:validation:Enum=query
	// +required
	OffsetIn string `json:"offsetIn"`
	// OffsetPath is the parameter name carrying the window start, e.g. "offset", "$skip", "startAt".
	// +required
	OffsetPath string `json:"offsetPath"`
	// StartOffset is the offset of the FIRST window. 0 for most APIs; 1-based ones say 1. Required
	// rather than defaulted: a wrong guess here silently skips or repeats the first item.
	// +kubebuilder:validation:Minimum=0
	// +required
	StartOffset int `json:"startOffset"`
	// LimitIn / LimitPath / Limit optionally request a window size. Omit them to accept the API's
	// default. Limit is never required and is never used to judge the end -- a totalItemsPath is
	// compared against the items actually read, and the advance is the items actually received.
	// +kubebuilder:validation:Enum=query
	// +optional
	LimitIn string `json:"limitIn,omitempty"`
	// +optional
	LimitPath string `json:"limitPath,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	Limit int `json:"limit,omitempty"`
}

// OffsetLimitResponse declares how the end of the collection is recognised. Exactly one stop rule, and
// one is needed: the advance is the item count, so with no rule an empty window is undecidable and the
// walk would reread one window until its bound.
//
// There is no header signal, unlike pageNumber. A next-link header addresses the next page for you, and
// an API that returns one is describing a cursor rather than a window -- continuationToken is the
// strategy for that. Offering both would invite a declaration that walks by offset while reading an end
// signal belonging to a different traversal.
//
// Declaring neither, or both, is refused before any request is made: it is reported as a generation
// warning when the RestDefinition is processed, and again by the controller, which will not build a
// paginator it cannot terminate.
type OffsetLimitResponse struct {
	// Body recognises the end by comparing a total the API reports against the items actually read.
	// +optional
	Body *OffsetLimitBodySignal `json:"body,omitempty"`
	// EndsOnEmptyPage declares that a window returning zero items is the end of the collection.
	//
	// It exists because endpoints with no total, no hasMore, no next link and no token header are real:
	// one was measured, with a positive control against a sibling endpoint in the same API that does
	// carry a continuation header. Requiring a body signal would strand such an endpoint entirely.
	//
	// It is a DECLARATION rather than a default because it is an assumption about the vendor. It is sound
	// against a limit clamp, which returns fewer items but never zero while items remain. It is UNSOUND
	// against a vendor that caps the offset window, where a window past the cap comes back empty with
	// items still beyond it and the walk reads that as the end. Declaring it puts that assumption on the
	// record, as absentMeans: lastPage does for a missing header.
	// +optional
	EndsOnEmptyPage bool `json:"endsOnEmptyPage,omitempty"`
}

// OffsetLimitBodySignal reads a total from the body and compares it against the items actually read.
type OffsetLimitBodySignal struct {
	// TotalItemsPath is a path to the total number of items in the collection.
	//
	// There is no totalPagesPath counterpart, deliberately: a window has no page ordinal, so a page count
	// could only be turned into an offset by assuming the very page size a server's clamp breaks.
	//
	// A total EQUAL to the items read when it would end the walk is probed with one more window rather
	// than believed, because a per-page count and an honest total are the same response. If that window
	// brings items back, the walk reports a contradicted total and never absence.
	// +required
	TotalItemsPath string `json:"totalItemsPath"`
}

// PageNumberConfig configures page-number pagination -- the strategy behind ?page=N&per_page=M, which
// covers the large majority of collection endpoints in practice (162 of 219 array-returning GETs in
// GitHub's own OpenAPI document, none of which use a continuation token).
//
// Nothing here names a vendor. Page numbering varies in every part -- 0- vs 1-based, the parameter
// names, and above all how the LAST page is recognised -- so those are all declared rather than
// inferred. An engine that knew GitHub's spelling would simply move the problem to the next API.
type PageNumberConfig struct {
	// Request: how the page number (and optionally the page size) are sent.
	// +required
	Request PageNumberRequest `json:"request"`
	// Response: how "is there another page" is recognised. It must declare a header or a body signal.
	// There is no item-count fallback: a page shorter than the requested size cannot be told apart from a
	// server that clamps the page size, so it is never read as the last page.
	//
	// Optional in the schema ONLY so that a RestDefinition stored before this rule keeps validating on
	// update (a required field inside this list fails every update of an existing object, and a
	// transition rule cannot be written here: verbsDescription is not a map list, so this block is not
	// correlatable). Omitting it is nevertheless refused: generation warns, and the controller refuses to
	// start the findby walk.
	// +optional
	Response *PageNumberResponse `json:"response,omitempty"`
	// MaxPages bounds the walk. REQUIRED, with no default, deliberately: the author must state how far
	// this search may go rather than inheriting a number they never considered.
	//
	// Exhausting it is reported as its own outcome, NEVER as not-found. "I scanned N pages and did not
	// conclude" is not "it does not exist", and collapsing the two would recreate the very bug this
	// strategy exists to fix -- with the added insult that the bound was deliberate.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +required
	MaxPages int `json:"maxPages"`
}

// PageNumberRequest declares how the page cursor is sent.
type PageNumberRequest struct {
	// Where the page number goes. Only "query" is supported: no API in practice paginates by header
	// page number, and allowing it would be untested surface.
	// +kubebuilder:validation:Enum=query
	// +required
	PageIn string `json:"pageIn"`
	// PagePath is the parameter name carrying the page number, e.g. "page".
	// +required
	PagePath string `json:"pagePath"`
	// StartPage is the number of the FIRST page. 1 for GitHub and most APIs; 0-based ones say 0.
	// Required rather than defaulted: a wrong guess here silently skips or repeats a page.
	// +kubebuilder:validation:Minimum=0
	// +required
	StartPage int `json:"startPage"`
	// SizeIn / SizePath / PageSize optionally request a page size. Omit them to accept the API's
	// default. PageSize is never required: a totalItemsPath is compared against the items actually
	// read, not against a page count derived from the requested size.
	// +kubebuilder:validation:Enum=query
	// +optional
	SizeIn string `json:"sizeIn,omitempty"`
	// +optional
	SizePath string `json:"sizePath,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	PageSize int `json:"pageSize,omitempty"`
}

// PageNumberResponse declares how the last page is recognised. Exactly one mechanism, and one is
// needed (see PageNumberConfig.Response for why the block itself is optional in the schema): there is no item-count fallback, because a page shorter than the requested size is
// undecidable from one response (a short collection and a server that clamps the page size look the
// same), so the walk refuses rather than guesses.
// +kubebuilder:validation:XValidation:rule="has(self.header) != has(self.body)",message="declare exactly one of header or body: a pageNumber walk needs an end signal, and two ways to recognise the last page cannot both be authoritative"
type PageNumberResponse struct {
	// Header recognises "more pages exist" by matching a response header, e.g. Link containing
	// rel="next". Covers GitHub, GitLab and Jira without the engine knowing any of their names.
	// +optional
	Header *PageNumberHeaderSignal `json:"header,omitempty"`
	// Body recognises the end by comparing against a total the API reports.
	// +optional
	Body *PageNumberBodySignal `json:"body,omitempty"`
}

// PageNumberHeaderSignal matches a header to decide whether another page exists.
type PageNumberHeaderSignal struct {
	// Name of the header, e.g. "Link".
	// +required
	Name string `json:"name"`
	// Matches is a substring whose PRESENCE means another page exists, e.g. `rel="next"`.
	// +required
	Matches string `json:"matches"`
	// AbsentMeans declares what a response WITHOUT this header means. Some servers send the header only
	// while another page exists, or omit it entirely on a single-page result, so the author has three
	// states to tell apart: no header means exactly one page, a header carrying Matches means more, a
	// header without it means the end.
	//
	// "indeterminate" (the default): an absent header is an error, never an ending; the walk reports that
	// it could not tell. "lastPage": an absent header is the last page.
	//
	// "lastPage" has a failure mode that is yours to weigh: if an intermediary (a proxy, a gateway)
	// strips the header from page one of a multi-page collection, the walk reports the collection
	// complete -- a silent truncation reachable by declaration. It is narrower than a rule that needs no
	// declaration at all, but it is the same class, which is why the default is "indeterminate".
	// +kubebuilder:validation:Enum=lastPage;indeterminate
	// +kubebuilder:default=indeterminate
	// +optional
	AbsentMeans string `json:"absentMeans,omitempty"`
}

// PageNumberBodySignal reads a total from the body and compares it against progress so far.
// +kubebuilder:validation:XValidation:rule="has(self.totalPagesPath) != has(self.totalItemsPath)",message="declare exactly one of totalPagesPath or totalItemsPath"
type PageNumberBodySignal struct {
	// TotalPagesPath is a path to the total NUMBER OF PAGES, e.g. ".total_pages".
	// +optional
	TotalPagesPath string `json:"totalPagesPath,omitempty"`
	// TotalItemsPath is a path to the total NUMBER OF ITEMS, e.g. ".total_count". It is compared
	// against the items actually read, so request.pageSize is not needed and is never used to judge the end.
	// +optional
	TotalItemsPath string `json:"totalItemsPath,omitempty"`
}

// ContinuationTokenConfig holds the specific settings for token-based pagination.
type ContinuationTokenConfig struct {
	// Request: defines how to include the pagination token in the API request.
	// +required
	Request ContinuationTokenRequest `json:"request"`
	// Response: defines how to extract the pagination token from the API response.
	// +required
	Response ContinuationTokenResponse `json:"response"`
	// MaxPages bounds the walk. OPTIONAL, and absent means UNBOUNDED -- deliberately unlike
	// pageNumber's, which is required.
	//
	// The asymmetry is not an oversight, and it is not consistency for its own sake being sacrificed.
	// The two strategies have different end signals. This one's default rule is token ABSENCE: the
	// server stops sending a cursor and the walk ends, which terminates correctly with no bound at all.
	// A header-token API is the common case and four live findby kinds rely on exactly that today.
	//
	// A bound is needed only where absence is NOT the terminator -- Zendesk returns a cursor on the last
	// page and signals the end solely through meta.has_more, so without hasMorePath the absence rule
	// never fires. Those kinds declare both.
	//
	// Making it required was tried and reverted before release: it rejects an unchanged chart's apply,
	// and a default instead would cap walks that work unbounded today -- turning an admission failure
	// into a silent runtime one that appears only on large tenants.
	//
	// When set, exhausting it is reported as its own outcome, NEVER as not-found, exactly as in
	// pageNumber: "I scanned N pages and did not conclude" is not "it does not exist". For a dispatch
	// kind the difference is a re-run, because the remedy for not-found is to invoke again.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +optional
	MaxPages int `json:"maxPages,omitempty"`
}

// ContinuationTokenRequest defines how to include the pagination token in the API request.
type ContinuationTokenRequest struct {
	// Where the token is located: "query", "header" or "body". Currently, only "query" is supported.
	// +kubebuilder:validation:Enum=query
	// +required
	TokenIn string `json:"tokenIn"`
	// The path or name of the query parameter, header, or body field.
	// For query parameters and headers, this is simply the name.
	// For body fields, this should be a JSON path.
	// +required
	TokenPath string `json:"tokenPath"`
}

// ContinuationTokenResponse defines how to extract the pagination token from the API response.
type ContinuationTokenResponse struct {
	// Where the token is located: "header" or "body".
	//
	// "body" was listed here in prose while the enum admitted only "header", because the body branch of
	// the extractor was a `// Not implemented yet` comment that fell through to "no token" -- i.e. a
	// body token would have silently ended the walk after page one. It is implemented now, through the
	// same ResponseValue primitive the pageNumber strategy uses, so the enum admits it (#119).
	// +kubebuilder:validation:Enum=header;body
	// +required
	TokenIn string `json:"tokenIn"`
	// The path or name of the header or body field.
	// For headers, this is simply the name.
	// For body fields, this should be a JSON path.
	// +required
	TokenPath string `json:"tokenPath"`
	// HasMorePath names a BODY field whose boolean value says whether another page exists. Optional:
	// when it is absent the end of the collection is token ABSENCE, which is this strategy's original
	// and still-common rule.
	//
	// It exists because token absence is not every API's terminator, and relying on it where it is not
	// documented is relying on undocumented behaviour. Zendesk's pagination reference documents exactly
	// one end signal -- repeat "until the meta[has_more] property is false" -- and says nothing about
	// whether after_cursor is present, null or absent on the last page. Against such an API the
	// absence rule never fires and the walk runs to maxPages on every call.
	//
	// When declared it is AUTHORITATIVE: has_more false ends the walk even if a token is still present,
	// which is the Zendesk case and the reason this field exists.
	//
	// has_more true with NO token is Indeterminate, not a continuation. Sending the next request without
	// a token re-fetches the FIRST page, which would loop to maxPages and then blame the operator's cap
	// for a server contradiction; reporting it names the real problem -- the two signals disagree.
	//
	// A declared signal that cannot be read, or that does not hold a boolean, also yields Indeterminate,
	// never Exhausted -- the author said this is how you will know when to stop, so its absence means we
	// do not know.
	// +optional
	HasMorePath string `json:"hasMorePath,omitempty"`
}

// OffsetConfig is a placeholder for future offset pagination settings.
//type OffsetConfig struct{}

// RequestFieldMappingItem defines a single mapping from a path parameter, query parameter or body field
// to a field in the Custom Resource.
// +kubebuilder:validation:XValidation:rule="(has(self.inPath) ? 1 : 0) + (has(self.inQuery) ? 1 : 0) + (has(self.inBody) ? 1 : 0) == 1",message="Either inPath, inQuery or inBody must be set, but not more than one"
type RequestFieldMappingItem struct {
	// InPath defines the name of the path parameter to be mapped.
	// Only one of 'inPath', 'inQuery' or 'inBody' can be set.
	// +optional
	InPath string `json:"inPath,omitempty"`
	// InQuery defines the name of the query parameter to be mapped.
	// Only one of 'inPath', 'inQuery' or 'inBody' can be set.
	// +optional
	InQuery string `json:"inQuery,omitempty"`
	// InBody defines the name of the body parameter to be mapped.
	// Only one of 'inPath', 'inQuery' or 'inBody' can be set.
	// +optional
	InBody string `json:"inBody,omitempty"`
	// InCustomResource defines the JSONPath to the field within the Custom Resource that holds the value.
	// For example: 'spec.name' or 'status.metadata.id'.
	// Note: potentially we could add validation to ensure this is a valid path (e.g., starts with 'spec.' or 'status.').
	// Currently, no validation is enforced on the content of this field.
	// +kubebuilder:validation:Required
	InCustomResource string `json:"inCustomResource"`
}

// FieldMappingItem defines a single unified mapping entry: it relocates a value between the Custom
// Resource and the external API (request OR response direction) and optionally transforms the value as
// it crosses that boundary. It generalizes RequestFieldMappingItem (which is retained, deprecated, for
// backward compatibility): the request anchors inPath/inQuery/inBody keep their existing meaning, and a
// new inResponse anchor selects a field of the API response body to be normalized into the CR-facing
// shape before status population and drift comparison.
//
// Exactly one API-side anchor must be set. The anchor kind implies the direction:
// inPath/inQuery/inBody => request, inResponse => response.
// +kubebuilder:validation:XValidation:rule="(has(self.inPath)?1:0)+(has(self.inQuery)?1:0)+(has(self.inBody)?1:0)+(has(self.inResponse)?1:0) == 1",message="exactly one of inPath, inQuery, inBody or inResponse must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.resolver) || has(self.inPath) || has(self.inQuery) || has(self.inBody)",message="resolver is only valid on a request-direction entry (inPath, inQuery or inBody)"
type FieldMappingItem struct {
	// InPath selects a REQUEST path parameter (request direction).
	// Only one of 'inPath', 'inQuery', 'inBody' or 'inResponse' can be set.
	// +optional
	InPath string `json:"inPath,omitempty"`
	// InQuery selects a REQUEST query parameter (request direction).
	// Only one of 'inPath', 'inQuery', 'inBody' or 'inResponse' can be set.
	// +optional
	InQuery string `json:"inQuery,omitempty"`
	// InBody selects a REQUEST body field (request direction).
	// Only one of 'inPath', 'inQuery', 'inBody' or 'inResponse' can be set.
	// +optional
	InBody string `json:"inBody,omitempty"`
	// InResponse selects a RESPONSE body field by JSONPath (response direction).
	// The value found here is transformed (if valueMapping is set) and relocated to the CR-domain
	// destination given by inCustomResource, so that status population and drift comparison operate on the
	// CR-domain shape.
	// Only one of 'inPath', 'inQuery', 'inBody' or 'inResponse' can be set.
	// +optional
	InResponse string `json:"inResponse,omitempty"`
	// InCustomResource is the JSONPath to the field within the Custom Resource, e.g. 'spec.permission' or
	// 'status.metadata.id'. For request entries it is the SOURCE of the value; for response entries it is
	// the CR-domain DESTINATION whose leaf name and parent path determine where the value lands.
	//
	// Array elements can be addressed either by position ('spec.credentials[0].value') or, preferably, by
	// content with a predicate ('spec.credentials[?type=password].value'), which selects the single element
	// whose given field equals the given value. A predicate is shape-independent: it keeps targeting the
	// right element when the user lists the array in a different order, where a positional index would
	// silently address a different one. The predicate must match exactly one element — matching several is
	// an error rather than a silent first-wins, and on a request body it can only address an element that
	// already exists (it never invents one). Same syntax applies to inBody and to the resolver's
	// nameFromCustomResource/keyFromCustomResource.
	// +optional
	InCustomResource string `json:"inCustomResource,omitempty"`
	// ValueMapping optionally transforms the value as it crosses the CR<->API boundary.
	// +optional
	ValueMapping *ValueMapping `json:"valueMapping,omitempty"`
	// Resolver, when set, sources the field's value from something other than a literal read of
	// inCustomResource — currently a secretRef, substituting a Kubernetes Secret's value. Applied
	// BEFORE valueMapping, so a resolved value may still be alias/jq-transformed afterward. Valid
	// only on request-direction entries (inPath/inQuery/inBody set).
	// +optional
	Resolver *FieldResolver `json:"resolver,omitempty"`
	// DefaultIfAbsent, for a response entry (inResponse), supplies the value to inject at the CR-domain
	// destination when the API omits the source field entirely. This canonicalizes an absent field into a
	// known default so status population and drift comparison converge — e.g. an API that omits a boolean
	// object when it is false. It is an arbitrary JSON value (scalar, object or array). Ignored when the
	// source field is present, and ignored for request-direction entries.
	// +optional
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	DefaultIfAbsent *apiextensionsv1.JSON `json:"defaultIfAbsent,omitempty"`
}

// FieldResolver is the primitive behind issue #31 (secretRef). It is deliberately kept as an extensible
// discriminated union (type + a per-kind struct) rather than collapsed into SecretRef alone, so a future
// resolver kind is an additive change.
//
// An apiLookup kind shipped briefly in 0.12.0 and was removed in 0.15.0 without ever having a user. It
// resolved an alias to an id by calling another action in the SAME RestDefinition, but its Action had to
// name one of the five CRUD verbs (the VerbsDescription.Action enum), so an auxiliary lookup endpoint could
// not be declared and cross-resource lookup — the reason it was built, see
// krateo-rest-dynamic-controller#30 — was inexpressible. The case it appeared to serve (resolving a
// server-generated id) is already covered by additionalStatusFields + inCustomResource: status.id. Do not
// reintroduce it in that shape.
//
// The 'dependentLookup' kind IS that #30 design, and it is not the apiLookup shape: the endpoint is
// declared in Resource.DependentLookups rather than having to name a CRUD verb, matching is client-side,
// and an ambiguous match is an error instead of items[0].
// +kubebuilder:validation:XValidation:rule="self.type == 'secretRef' ? has(self.secretRef) : true",message="secretRef must be set when type is 'secretRef'"
// +kubebuilder:validation:XValidation:rule="self.type == 'dependentLookup' ? has(self.dependentLookup) : true",message="dependentLookup must be set when type is 'dependentLookup'"
// +kubebuilder:validation:XValidation:rule="self.type == 'secretRef' ? !has(self.dependentLookup) : true",message="dependentLookup cannot be set when type is 'secretRef'"
// +kubebuilder:validation:XValidation:rule="self.type == 'dependentLookup' ? !has(self.secretRef) : true",message="secretRef cannot be set when type is 'dependentLookup'"
type FieldResolver struct {
	// Type selects the resolver kind.
	// +kubebuilder:validation:Enum=secretRef;dependentLookup
	// +required
	Type string `json:"type"`
	// SecretRef substitutes a Kubernetes Secret's value for the field (used when type is 'secretRef'). The
	// Secret is always read from the Custom Resource instance's own namespace — there is no field to name a
	// different one.
	// +optional
	SecretRef *SecretRefResolver `json:"secretRef,omitempty"`
	// DependentLookup substitutes the result of a named pre-call read (used when type is
	// 'dependentLookup'). The named lookup is declared in Resource.DependentLookups.
	// +optional
	DependentLookup *DependentLookupRef `json:"dependentLookup,omitempty"`
	// When makes this resolver conditional on the Custom Resource carrying a field. Without it a resolver
	// is unconditional, which is the behaviour every definition has today.
	//
	// AT THE RESOLVER LEVEL, not inside secretRef, and deliberately so: the guard is about whether this
	// MAPPING applies, which is independent of which resolver kind supplies the value. DependentLookupRef
	// keeps its own `when` (LookupWhen) at its existing path, so no published field moves.
	// +optional
	When *ResolverWhen `json:"when,omitempty"`
}

// ResolverWhen makes a resolver conditional on the shape of the Custom Resource.
//
// SEPARATE FROM LookupWhen, which guards a dependentLookup against running unnecessarily. The two differ
// in polarity and in purpose: LookupWhen asks "has the author already supplied this, so I can skip an API
// call", and its field is +required. This one asks "does this mapping apply to this CR at all". Reusing
// LookupWhen here would have required customResourceFieldAbsent on every resolver that wanted a guard.
type ResolverWhen struct {
	// CustomResourceFieldPresent resolves this mapping only when this path resolves to a non-null value on
	// the Custom Resource. When the path is absent or explicitly null, the whole mapping is SKIPPED: no
	// Secret is read and nothing is written to the request.
	//
	// An explicit null counting as absent is the existing convention (see LookupWhen): it is how a CR says
	// "I am not supplying this".
	//
	// THE GUARD PATH IS A SEPARATE READ from the resolver's own paths. If the guard path is ambiguous --
	// a [?key=value] selector matching more than one element -- that is an ERROR, not a skip. A skip would
	// turn a malformed resource into one that silently reconciles without the guarded field, which is the
	// exact outcome the guard exists to prevent.
	//
	// MinLength=1 BECAUSE AN EMPTY PATH SILENTLY DISABLES THE GUARD. The field is +required, so `when: {}`
	// is already refused -- but `customResourceFieldPresent: ""` was admitted, and both evaluation sites
	// treat an empty path as "no guard" and resolve unconditionally. So a templating accident that renders
	// an empty string produced a definition that validates, shows the guard on `kubectl get`, and behaves
	// as though it were absent. A reviewer found this; no test covered it, because an empty path reaches
	// exactly the same code path as a nil guard.
	//
	// Safe as a tightening: this field has never shipped, so no existing definition can carry an empty one.
	// +required
	// +kubebuilder:validation:MinLength=1
	CustomResourceFieldPresent string `json:"customResourceFieldPresent"`
}

// SecretRefResolver substitutes a Kubernetes Secret's value for the field. The Secret is always read from
// the Custom Resource instance's own namespace (no namespace field is exposed, by design: this forecloses
// a cross-namespace secret reference at the type level rather than relying on a runtime check).
type SecretRefResolver struct {
	// NameFromCustomResource is a JSONPath into the Custom Resource yielding the Secret's name.
	// +required
	NameFromCustomResource string `json:"nameFromCustomResource"`
	// KeyFromCustomResource is a JSONPath into the Custom Resource yielding the key within the Secret's data.
	// +required
	KeyFromCustomResource string `json:"keyFromCustomResource"`
}

// DependentLookup is a named, pre-call read against any endpoint in the document, whose selected value is
// substituted into a field of the main request by a fieldMapping entry naming it.
//
// Exactly one of 'select' or 'match' is configured: 'select' picks a value out of a single-object response
// (GitRef's two reads), 'match' finds one item in a list response and takes a field off it (Keycloak's
// alias -> id).
// +kubebuilder:validation:XValidation:rule="has(self.select) != has(self.match)",message="exactly one of select or match must be set: select reads a value out of a single-object response, match finds one item in a list response"
type DependentLookup struct {
	// Name identifies this lookup. A fieldMapping resolver references it by this name, as does a later
	// lookup's parameter via 'fromLookup'.
	// +required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z][a-zA-Z0-9]*$`
	Name string `json:"name"`
	// Method is the HTTP method of the lookup's operation.
	//
	// GET only, deliberately. A lookup is a READ, and the APIs that express a search as POST need a
	// request body, which there is no field here to declare. Admitting POST without that would ship a
	// discoverable value that cannot work -- the mistake apiLookup made. Neither known consumer needs it:
	// GitRef chains two GETs, KeycloakClient lists with a GET. Widen it together with a way to declare
	// the body, when something actually needs one.
	// +required
	// +kubebuilder:validation:Enum=GET
	Method string `json:"method"`
	// Path is the lookup's path, which MUST exist in the document under Method exactly as a verb's does --
	// parameters are resolved against the document, so a path that is not declared there has no parameter
	// schema and cannot be bound.
	//
	// This is a sharper constraint than it looks when transcribing an API's docs. oasgen-provider#120
	// writes GitHub's git-ref read in prose as /repos/{owner}/{repo}/git/ref/heads/{default_branch}, but
	// GitHub's actual operation is GET /repos/{owner}/{repo}/git/ref/{ref} -- ONE parameter, whose value
	// must be formatted "heads/<branch>". The prose path would not resolve; the real one needs the prefix
	// supplied, which is what a parameter's valueMapping is for.
	//
	// A document also has to declare the operation at all. Confirmed with the GitHub KOG: none of the five
	// OAS assets it ships declares any git-ref operation today -- the only git/refs occurrences are
	// git_refs_url hypermedia example strings inside the Repository schema. Adding the operation to the
	// document is a prerequisite for that consumer, separate from this field existing.
	// +required
	Path string `json:"path"`
	// OASPath overrides the document this lookup resolves against, exactly as a verb's does (#108). A
	// lookup against a different service than the resource's own verbs is the case this exists for.
	// +optional
	OASPath string `json:"oasPath,omitempty"`
	// Parameters binds the lookup's OWN path and query parameters, from the Custom Resource or from an
	// earlier lookup's result.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Parameters []LookupParameter `json:"parameters,omitempty"`
	// Select is a gojq program run against the lookup's response body, yielding the single value to
	// substitute, e.g. '.default_branch' or '.object.sha'.
	// +optional
	Select string `json:"select,omitempty"`
	// Match finds exactly one item in a list response and takes a field off it.
	// +optional
	Match *LookupMatch `json:"match,omitempty"`
}

// LookupParameter binds one of a lookup's own parameters. The value comes EITHER from the Custom Resource
// or from an earlier lookup's result, never both.
// +kubebuilder:validation:XValidation:rule="has(self.inPath) != has(self.inQuery)",message="exactly one of inPath or inQuery must be set"
// +kubebuilder:validation:XValidation:rule="has(self.inCustomResource) != has(self.fromLookup)",message="exactly one of inCustomResource or fromLookup must be set: a parameter's value comes either from the Custom Resource or from an earlier lookup, and declaring both leaves the precedence to the implementation rather than the author"
type LookupParameter struct {
	// InPath selects a path parameter of the lookup's operation.
	// +optional
	InPath string `json:"inPath,omitempty"`
	// InQuery selects a query parameter of the lookup's operation.
	// +optional
	InQuery string `json:"inQuery,omitempty"`
	// InCustomResource is a JSONPath into the Custom Resource supplying the value.
	// +optional
	InCustomResource string `json:"inCustomResource,omitempty"`
	// FromLookup names an EARLIER dependentLookups entry whose result supplies the value.
	//
	// "Earlier" is load-bearing and enforced at the Resource level: a lookup may only reference one
	// declared above it. That makes a cycle unrepresentable rather than detected, so there is no solver
	// and no runtime cycle check to get wrong.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	FromLookup string `json:"fromLookup,omitempty"`
	// ValueMapping transforms the value before it is bound, using the same tiers as a fieldMapping entry.
	// The jq tier is what supplies a prefix a declared path needs but the source value does not carry,
	// e.g. '"heads/" + .' for GitHub's {ref}.
	// +optional
	ValueMapping *ValueMapping `json:"valueMapping,omitempty"`
}

// LookupMatch finds exactly one item in a list response and takes a field off it.
//
// There is deliberately NO option to take the first of several matches. apiLookup scoped its list
// server-side and then took items[0], and against Keycloak that resolved silently wrong: verified live in
// ff66424, /authentication/flows ignores ?alias= and returns all 7 flows, so any alias but the first bound
// the wrong id while reporting success. Ambiguity is always an error here, and the absence of a field to
// configure otherwise is the point -- the same reason SecretRefResolver exposes no namespace.
type LookupMatch struct {
	// ItemsAt is a gojq program yielding the array to search. Defaults to '.' for a response that is
	// itself a bare array.
	// +optional
	// +kubebuilder:default="."
	ItemsAt string `json:"itemsAt,omitempty"`
	// WhereField is the field on each item compared against the Custom Resource value, e.g. 'alias'.
	// +required
	WhereField string `json:"whereField"`
	// EqualsFromCustomResource is a JSONPath into the Custom Resource yielding the value to match.
	// +required
	EqualsFromCustomResource string `json:"equalsFromCustomResource"`
	// SelectField is the field taken off the matched item, e.g. 'id'.
	// +required
	SelectField string `json:"selectField"`
	// OnMissing selects what happens when no item matches.
	//   - "requeue" (default): the referent may still be converging -- a flow CR that has not been
	//     created yet is the expected case, not an error.
	//   - "error": no match is a permanent misconfiguration.
	// +optional
	// +kubebuilder:validation:Enum=requeue;error
	// +kubebuilder:default=requeue
	OnMissing string `json:"onMissing,omitempty"`
}

// DependentLookupRef names the lookup a fieldMapping resolver substitutes from.
type DependentLookupRef struct {
	// Name is the dependentLookups entry to substitute from.
	// +required
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// When guards the lookup, so it is skipped when the value is already available. Without a guard, a CR
	// that supplies the value explicitly would still pay for the read and then have the result discarded.
	// +optional
	When *LookupWhen `json:"when,omitempty"`
}

// LookupWhen guards a lookup against running unnecessarily.
type LookupWhen struct {
	// CustomResourceFieldAbsent runs the lookup only when this JSONPath is absent or null in the Custom
	// Resource, so an explicitly supplied value wins and costs no API calls.
	// +required
	CustomResourceFieldAbsent string `json:"customResourceFieldAbsent"`
}

// ValueMapping declares a value transform applied to a FieldMappingItem. Exactly one tier is configured:
// Tier 1 ('alias') is a finite, self-documenting set of bidirectional CR<->API value pairs; Tier 2 ('jq')
// is a gojq program for the transforms the alias primitive cannot express (structural unwrap, conditional
// or non-bijective mapping, null<->sentinel, arithmetic, string surgery). Bitwise/multi-call logic stays
// out of scope (plugin territory).
// +kubebuilder:validation:XValidation:rule="self.type == 'alias' ? has(self.aliases) : true",message="aliases must be set when type is 'alias'"
// +kubebuilder:validation:XValidation:rule="self.type == 'jq' ? has(self.jq) : true",message="jq must be set when type is 'jq'"
type ValueMapping struct {
	// Type selects the transform tier.
	// +kubebuilder:validation:Enum=alias;jq
	// +required
	Type string `json:"type"`
	// Aliases is an explicit set of bidirectional CR<->API value pairs (used when type is 'alias').
	// On the request the CR value is rewritten to its apiValue; on the response the apiValue is rewritten
	// back to the CR value; any value without a matching pair passes through unchanged.
	// +optional
	Aliases []ValueAlias `json:"aliases,omitempty"`
	// JQ is a gojq program (used when type is 'jq'), supplied inline or as a referenced .jq module.
	// The program is one-directional: for a round-tripping field, write the inverse program in the
	// opposite-direction entry.
	// +optional
	JQ *JQProgram `json:"jq,omitempty"`
}

// ValueAlias is a single bidirectional CR<->API value pair, e.g. {customResourceValue: read, apiValue: pull}.
type ValueAlias struct {
	// CustomResourceValue is the value as expressed in the Custom Resource (CR domain).
	// +required
	CustomResourceValue string `json:"customResourceValue"`
	// APIValue is the corresponding value as expressed by the external API (API domain).
	// +required
	APIValue string `json:"apiValue"`
}

// JQProgram is a gojq program supplied EITHER inline OR as a reference to a self-contained .jq module
// asset. Exactly one of Inline or Ref is set. It is the type used everywhere jq is accepted -- per-field
// (ValueMapping.JQ) and document-level (VerbsDescription.RequestTransform/ResponseTransform) -- with ONE
// exception: VerbsDescription.ConflictNotCreatedBody is a ConflictNotCreatedProgram, a copy of this type
// without its two CEL rules, which would take the CRD over the apiserver's CEL cost budget.
// A FIELD ADDED HERE MUST ALSO BE ADDED TO ConflictNotCreatedProgram. The controller decodes that field AS
// a JQProgram, so a field missing from the copy is silently absent there: the apiserver prunes it, and no
// compile error, test or drift guard reports it.
// +kubebuilder:validation:XValidation:rule="has(self.inline) != has(self.ref)",message="exactly one of inline or ref must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.entrypoint) || has(self.ref)",message="entrypoint is only valid together with ref"
type JQProgram struct {
	// Inline is a gojq source literal. Best for short, single-use expressions.
	// +optional
	Inline string `json:"inline,omitempty"`
	// Ref references a self-contained .jq module asset, using the SAME URI scheme as spec.oasPath:
	//   configmap://<namespace>/<name>/<key>   |   http(s)://<url>
	// +optional
	// +kubebuilder:validation:Pattern=`^(configmap:\/\/([a-z0-9-]+)\/([a-z0-9-]+)\/([a-zA-Z0-9._-]+)|https?:\/\/\S+)$`
	Ref string `json:"ref,omitempty"`
	// Entrypoint is the jq function defined in the referenced module to invoke, e.g. "normalize".
	// If empty, the whole module body is executed as the program. Only meaningful together with ref.
	// +optional
	Entrypoint string `json:"entrypoint,omitempty"`
}

// ConflictNotCreatedProgram is a JQProgram -- the same three fields, the same JSON, and the controller decodes it
// as one -- WITHOUT the type's two CEL rules. Carrying them here measured the generated CRD at 1.001x the
// apiserver's total CEL cost budget for the schema, so the apiserver would refuse to install it (see
// TestGeneratedCRDIsWithinCELCostBudget). As that test asks, the two invariants are enforced at generation
// instead, by validateConflictNotCreatedBody: exactly one of inline or ref, and entrypoint only with ref.
// Keep its fields identical to JQProgram's: see the warning there.
type ConflictNotCreatedProgram struct {
	// Inline is a gojq source literal. Best for short, single-use expressions.
	// +optional
	Inline string `json:"inline,omitempty"`
	// Ref references a self-contained .jq module asset, using the SAME URI scheme as spec.oasPath:
	//   configmap://<namespace>/<name>/<key>   |   http(s)://<url>
	// +optional
	// +kubebuilder:validation:Pattern=`^(configmap:\/\/([a-z0-9-]+)\/([a-z0-9-]+)\/([a-zA-Z0-9._-]+)|https?:\/\/\S+)$`
	Ref string `json:"ref,omitempty"`
	// Entrypoint is the jq function defined in the referenced module to invoke, e.g. "normalize".
	// If empty, the whole module body is executed as the program. Only meaningful together with ref.
	// +optional
	Entrypoint string `json:"entrypoint,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.action == 'delete' || !has(self.absenceNotObservable)",message="absenceNotObservable can only be set for 'delete' actions"
// +kubebuilder:validation:XValidation:rule="self.action == 'findby' || !has(self.identifiersMatchPolicy)",message="identifiersMatchPolicy can only be set for 'findby' actions"
// +kubebuilder:validation:XValidation:rule="self.action == 'findby' || self.action == 'get' || !has(self.pagination)",message="pagination can only be set for 'findby' or 'get' actions"
// +kubebuilder:validation:XValidation:rule="self.action == 'dispatch' || !has(self.correlation)",message="correlation can only be set for 'dispatch' actions"
// +kubebuilder:validation:XValidation:rule="self.action != 'dispatch' || has(self.correlation)",message="a 'dispatch' action requires correlation: a dispatch that cannot be correlated would re-fire on every reconcile while reporting Ready"
// +kubebuilder:validation:XValidation:rule="self.action != 'dispatch' || !has(self.async)",message="async cannot be set for 'dispatch' actions: async extracts an operation handle from the trigger response, which is the case a dispatch does not have (a 204-empty trigger carries no handle) — that is what correlation replaces"
type VerbsDescription struct {
	// Name of the action to perform when this api is called [create, update, get, delete, findby, dispatch]
	// +kubebuilder:validation:Enum=create;update;get;delete;findby;dispatch
	// +required
	Action string `json:"action"`
	// Correlation is REQUIRED for, and permitted only on, a 'dispatch' action. See the Correlation type.
	// +optional
	Correlation *Correlation `json:"correlation,omitempty"`
	// Method: the http method to use [GET, POST, PUT, DELETE, PATCH]
	// +kubebuilder:validation:Enum=GET;POST;PUT;DELETE;PATCH
	// +required
	Method string `json:"method"`
	// Path: the path to the api - has to be the same path as the one in the OAS file you are referencing
	// +required
	Path string `json:"path"`
	// OASPath optionally overrides spec.oasPath for THIS VERB ONLY, using the same URI schemes:
	//   configmap://<namespace>/<name>/<key>   |   http(s)://<url>
	//
	// A resource whose verbs span two OAS documents is otherwise undescribable, because spec.oasPath is
	// singular. That is not a degraded case but an impossible one: when a vendor introduces an operation
	// in a later API version, the resource cannot be expressed at all. Aruba's CloudServer is the
	// motivating example -- findby/get/delete live in compute-provider.json (1.0.0) while create lives in
	// compute-provider_v1.1.json (1.1.0), and Aruba's own SDK pins exactly that split.
	//
	// Documents are read as published and never merged: pre-merging would break the guarantee that a
	// generated CRD traces back to one vendor document, which this repo checksum-enforces.
	//
	// Where two documents disagree, the RestDefinition is REFUSED rather than silently preferring one --
	// at GENERATION, not admission, because admission cannot see the documents. The check is scoped to
	// the one place two documents demonstrably feed the same CRD field: parameters are merged across
	// every verb and deduplicated by name, so the same name declared differently by verbs reading
	// different documents would otherwise be resolved by the ORDER of this list.
	//
	// Which document supplies what is unchanged, only made explicit: the create verb's document drives
	// the generated spec schema, the observe (get/findby) document drives status and identifiers, and
	// security schemes come from the resource-level document.
	// +optional
	// +kubebuilder:validation:Pattern=`^(configmap:\/\/([a-z0-9-]+)\/([a-z0-9-]+)\/([a-zA-Z0-9._-]+)|https?:\/\/\S+)$`
	OASPath string `json:"oasPath,omitempty"`
	// RequestFieldMapping provides explicit mapping from API parameters (path, query, or body)
	// to fields in the Custom Resource.
	//
	// Deprecated: use FieldMapping instead. RequestFieldMapping is request-direction only and carries no
	// value transform; it is retained for backward compatibility and each entry is treated as an
	// equivalent request-direction FieldMappingItem at load time. It will be removed after a migration window.
	// +optional
	RequestFieldMapping []RequestFieldMappingItem `json:"requestFieldMapping,omitempty"`
	// FieldMapping provides unified request/response value relocation and optional per-field value
	// transforms (alias or jq). It supersedes RequestFieldMapping: request entries (inPath/inQuery/inBody)
	// behave as before, and response entries (inResponse) normalize the observed body into the CR-domain
	// shape at the reconcile chokepoint, before status population and drift comparison. Being reconcile
	// behavior rather than CRD shape, it is intentionally mutable.
	// +optional
	FieldMapping []FieldMappingItem `json:"fieldMapping,omitempty"`
	// RequestTransform is a whole-document gojq program applied to the assembled request body immediately
	// before it is sent — the document-scoped sibling of a per-field jq valueMapping, mirroring
	// ResponseTransform. Input '.' is the entire body and the single output replaces it.
	//
	// It runs AFTER the per-field fieldMapping entries have composed the body, so the program sees the
	// finished article. That is the inverse of ResponseTransform, which runs BEFORE per-field mapping —
	// both orderings exist so the document program always gets the API-shaped view.
	//
	// Applies only where a body is sent (create/update/delete); on a bodyless verb it is a no-op rather
	// than an invented body. A program that fails to compile or run fails the reconcile rather than
	// sending a partially transformed body.
	//
	// Requires rest-dynamic-controller >= 0.17.0. Between oasgen 0.16.0 and this release the field was
	// REJECTED at admission: it was accepted by the schema and executed by nothing, and rejecting it was
	// preferable to letting it be a silent no-op.
	// +optional
	RequestTransform *JQProgram `json:"requestTransform,omitempty"`
	// ResponseTransform is a whole-document gojq program applied to the raw response body once, at the
	// reconcile chokepoint, before per-field fieldMapping, status population and drift comparison. Input
	// '.' is the entire response body and the single output replaces it. It is the declarative form of a
	// plugin's whole-body response normalizer.
	// +optional
	ResponseTransform *JQProgram `json:"responseTransform,omitempty"`
	// IdentifiersMatchPolicy defines how to match identifiers for the 'findby' action. To be set only for 'findby' actions.
	// If not set, defaults to 'OR'.
	// Possible values are 'AND' or 'OR'.
	// - 'AND': all identifiers must match.
	// - 'OR': at least one identifier must match (the default behavior).
	// +kubebuilder:validation:Enum=AND;OR
	// +optional
	IdentifiersMatchPolicy string `json:"identifiersMatchPolicy,omitempty"`
	// IdentifierComparison defines how the 'findby' action compares an identifier from the API response with
	// the one on the custom resource. To be set only for 'findby' actions.
	// If not set, defaults to 'exact'.
	// Possible values are 'exact' or 'caseFold'.
	// - 'exact': values must be equal (the default behavior; no existing definition changes).
	// - 'caseFold': string identifiers that differ only in letter case are treated as equal, so a findby
	//   adopts an existing object on a vendor whose uniqueness rule is case-insensitive (for example Azure
	//   DevOps, where creating 'MyRepo' while 'myrepo' exists is refused with a 409). Non-string identifiers
	//   are compared exactly as before.
	// Set 'caseFold' only when the vendor documents case-insensitive uniqueness: on a case-sensitive vendor
	// it can adopt the wrong one of two objects that differ only in case.
	// The fold applies to this findby verb's declared identifier paths only, in two places: findby matching
	// (both the spec lookup and the status fallback) and the drift comparison. Every other spec field is
	// still compared exactly. Without the drift half, an adopted resource would read as drifted on the next
	// Observe under compareScopeFullSpec (the default) and issue an update every pass. Known limitation: the
	// fold applies at scalar leaf paths only, so an identifier resolving to a string inside an array element
	// folds in matching but not in drift.
	// THE FOLD APPLIES TO THE COMPARISON, NOT TO THE VENDOR'S STATE: it postpones a rename, it does not
	// prevent it. Adoption alone keeps the vendor's spelling. A spec change, though, goes straight to the
	// update verb with no Observe or comparison in between, so a case-only spec edit renames the vendor at
	// once; and the first update of ANY field renames it whenever the update body carries this identifier
	// (as with compareScope 'updatable' and the identifier in the update body, where every update does).
	// Whether a kind renames therefore depends on the fold, its compareScope and its update body together.
	// Measured on Azure DevOps by a consumer fleet.
	// +kubebuilder:validation:Enum=exact;caseFold
	// +optional
	IdentifierComparison string `json:"identifierComparison,omitempty"`
	// Pagination defines the pagination strategy for 'findby' actions. To be set only for 'findby' actions.
	// ABSENT MEANS A SINGLE PAGE, AND THAT IS A CORRECTNESS SETTING RATHER THAN A SCALE ONE. The same
	// statement is on correlation.observe.pagination and it was missing here, which is the asymmetry that
	// cost a consumer an investigation: "no pagination will be used" reads as a performance note.
	//
	// What it actually means: findby issues ONE request and matches within that response
	// (restclient.go refuses a nil paginator and calls CallFindBySingle). A resource that exists but falls
	// beyond the vendor's default page is reported as NOT FOUND -- and on a findby that is worse than the
	// dispatch case, because the listing succeeded. "Listed, nothing matched" is a SYNTHESISED not-found,
	// the create then stamps krateo.io/external-create-pending, and recovery asks the same findby, which
	// answers the same way. The CR latches at CreateOutcomeUnknown and needs a human (issue 818).
	//
	// MEASURED: a realm with 105 users, where the vendor's default page is 100. A managed user sorting
	// after the page boundary was created at the vendor exactly once, reported absent, and stuck;
	// the control sorting first was Ready. No duplicate -- the resource exists and the CR cannot see it.
	//
	// DECLARING PAGINATION IS NOT USUALLY THE RIGHT FIX. Narrowing the listing is: if the operation
	// accepts a query parameter that identifies the resource, declare it and the response is 0 or 1 items
	// regardless of collection size. Walking 100 items to find one is a worse answer than asking for one,
	// and it stays correct when the collection reaches 10,000. Pagination is for collections that cannot
	// be narrowed.
	//
	// AND A NARROWING PARAMETER MUST BE EXACT. A substring filter returns several items, which issue 444
	// made a REFUSAL rather than an adoption of the first -- so a findby narrowed by a prefix match works
	// until two resources share that prefix, and then stops working. Where the vendor offers an
	// exact-match flag, send it as a constant through the Configuration CR's configurationFields rather
	// than as a spec field: configurationFields wins over a spec field of the same name, so the behaviour
	// cannot be switched off per resource.
	// +optional
	Pagination *Pagination `json:"pagination,omitempty"`
	// ItemsPath names the property holding the collection, for a 'findby' whose response is an ENVELOPE
	// rather than a bare array -- e.g. ".values" for {"total": 12, "values": [...]}. To be set only for
	// 'findby' actions.
	//
	// It resolves ONE question that is asked in two places and must get the same answer in both: the
	// generator reads it to find the schema of an item (so identifiers get their real types instead of
	// degrading to string), and the controller reads it at runtime to find the items themselves. When
	// those two disagree, the generated CRD describes a shape the controller never looks at.
	//
	// Optional, because the overwhelmingly common envelope has exactly one array property and that one is
	// unambiguous. Declare it when there is more than one: an envelope like {"data": [...],
	// "included": [...]} (plain JSON:API) has no single obvious collection, and rather than pick one,
	// both sides refuse -- generation fails with the candidates named. Guessing here is not a smaller
	// version of being right; it silently searches the wrong list and reports not-found, which the
	// reconciler acts on by creating a duplicate.
	//
	// Uses the same path dialect as async.poll.statusPath, fieldMapping and pagination body paths.
	// +optional
	ItemsPath string `json:"itemsPath,omitempty"`
	// SuccessCodes lists additional HTTP status codes to treat as success for this verb, beyond the 2xx
	// codes declared for the operation in the OAS document. Use it when an API returns a non-standard
	// success code the OAS does not document (e.g. a 201 or 202 that the reconciler would otherwise reject
	// as an invalid status). Values are merged with the OAS-derived success codes, never replacing them.
	// +optional
	SuccessCodes []int `json:"successCodes,omitempty"`
	// Headers is a list of static HTTP headers to inject on every request for this verb, e.g. an API that
	// requires a specific 'Accept' media-type or 'Content-Type' the OAS does not otherwise enforce. Header
	// values are sent verbatim and are not validated against the OAS.
	// +optional
	Headers []HeaderItem `json:"headers,omitempty"`
	// Queries is a list of static query parameters to inject on every request for this verb, e.g. an
	// API that requires a specific 'api-version' the CRD-generating path does not carry. Combined with the
	// per-verb path/method and request fieldMapping, this expresses an alternative endpoint for a verb
	// (e.g. an update routed to a different sub-API with its own api-version). Values are sent verbatim.
	// +optional
	Queries []QueryParam `json:"queries,omitempty"`
	// PartialFields names top-level spec fields this verb's body carries as a PARTIAL VIEW of what the
	// vendor holds there, rather than as the complete desired state.
	//
	// WITHOUT IT, A PARTIAL VIEW IS ENFORCED AS THE WHOLE OBJECT. The request body is assembled by
	// top-level spec key, so the whole value goes out under its key and whatever the CR does not express
	// is deleted. Measured on two vendors, with controls:
	//
	//   - Ironic: a CR modelling 2 of the 4 keys in node.extra deleted the other two. 82 seconds without
	//     a control-plane VIP, across 6 PATCHes. Blades whose spec.extra was ABSENT were sent none and
	//     kept theirs, which is what made it attributable.
	//   - GitHub: a webhook PATCH whose config omitted `secret` CLEARED the HMAC secret; a PATCH of
	//     `active` only kept it. Availability in the first case; INTEGRITY, silently, in the second --
	//     there is no observable difference between a hook that verifies signatures and one that does not.
	//
	// WHAT IT DOES. Before the request, the controller reads the resource and overlays the CR's keys onto
	// the vendor's current value for each named field. The CR wins on every key it expresses; every other
	// key the vendor holds survives.
	//
	// IF THAT READ FAILS, THE FIELD IS OMITTED FROM THE REQUEST rather than sent whole. Nothing is sent
	// for it, so the vendor replaces nothing -- which is exactly the state the Ironic control measured as
	// safe. The CR's own changes to that field wait for a successful read, and the resource says so.
	//
	// ONE LEVEL DEEP. The overlay replaces whole values under the field's top-level keys and does not
	// recurse, matching the detection side's depth so the two cannot disagree about which losses they
	// cover. An ARRAY is out of scope: merging one needs a notion of element identity, and declaring a
	// field here that holds an array is a no-op rather than a silent positional merge.
	//
	// THERE IS NO WAY TO SAY "DELETE THIS KEY". A key the CR used to carry and no longer does is left at
	// the vendor's value, deliberately: inferring deletion from absence is the inference that produced
	// this defect.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	PartialFields []string `json:"partialFields,omitempty"`
	// TolerateCodes lists HTTP status codes that, for this verb, are treated as a successful EMPTY response
	// instead of an error. Use it when a code that would otherwise fail the call actually means "the
	// (sub-)resource is simply empty / not present yet" rather than a real failure — e.g. an API returning
	// 404 for an optional collection with no entries. Use with care: tolerating 404 on a verb whose code
	// genuinely signals a deleted resource would mask that deletion.
	// +optional
	TolerateCodes []int `json:"tolerateCodes,omitempty"`
	// NotFoundCodes lists HTTP status codes that, for this verb, mean the external resource does NOT exist
	// (i.e. are remapped to a not-found result) even though they are not 404. Use it for APIs that signal
	// absence with a non-standard code the reconciler would otherwise treat as an error or as existing —
	// e.g. an existence check that returns 410 Gone or 204 for a missing resource. Intended for get/findby.
	// +optional
	NotFoundCodes []int `json:"notFoundCodes,omitempty"`
	// NotFoundBody is the body-based counterpart of NotFoundCodes: a gojq predicate evaluated against the
	// successful (2xx) observe-response. When it yields true the external resource is treated as NOT
	// existing, so the reconciler creates it. Use it for APIs that signal absence with a 200 body rather
	// than a status code. The program must return a boolean, and its input '.' is the RAW body, whose shape
	// differs by verb:
	//   - get:    the whole GET body — e.g. `.items | length == 0`, `.deleted == true`, `.status == "NOT_FOUND"`.
	//   - findby: the SINGLE matched item (a findby no-match already yields not-found on its own), so write
	//             it against the item — e.g. a tombstone `.status == "deleted"`; a list-shaped predicate is
	//             meaningless here.
	// Intended for get/findby only. It is not evaluated while the resource is Pending (mid async create), and
	// a non-boolean result is a reconcile error.
	// +optional
	NotFoundBody *JQProgram `json:"notFoundBody,omitempty"`
	// AbsenceNotObservable, on a delete verb only, states that the vendor cannot show a deleted object as
	// gone: its get answers 2xx whether or not the delete took effect (Nova's quota set, issue 1370). The
	// deletion check then treats the object as unverifiable: a 2xx delete releases the finalizer, a failed
	// one still holds it. Refused together with any absence signal on the kind.
	// +optional
	AbsenceNotObservable bool `json:"absenceNotObservable,omitempty"`
	// ConflictNotCreated lets the BODY of a 409 answer to this verb say "nothing was created". Only
	// create (and dispatch) read it. Absent, a 409 stays ambiguous exactly as before: some vendors answer
	// 409 BECAUSE the resource now exists, so the controller confirms with an existence check rather than
	// retrying the create.
	// It is consulted ONLY when the vendor answered 409 to this verb; the 409 gate is in the controller
	// and cannot be widened from here, so a 5xx or a lost acknowledgement is never reclassified. Each
	// entry names a top-level or nested JSON property of the 409 body and lists the EXACT string values
	// that mean nothing was created; any entry matching is enough. There is no pattern syntax: no prefix,
	// substring or regex, so a value cannot match more than it names.
	// A body that is not JSON, or was cut at 2048 bytes, matches nothing.
	// WARNING: list only values the vendor documents as "nothing was created". One vendor answers 409 with
	// distinct codes for a reserved name (nothing created) and for a name that already exists. Listing the
	// second reclassifies "it exists" as "nothing created", the create is retried, and a duplicate can
	// result.
	// NOT COVERED: a create delegated through createApiRef. The status seen there is the RESTAction's, not
	// the vendor's, so this field has no effect on it.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	ConflictNotCreated []ConflictNotCreatedMatcher `json:"conflictNotCreated,omitempty"`
	// ConflictNotCreatedBody is the pattern-capable counterpart of ConflictNotCreated: a gojq predicate
	// evaluated against the BODY of a 409 answer to this verb. When it yields true, the 409 means "nothing
	// was created" and the create is retried. Use it when no single exact string names the answer: a fault
	// encoded as JSON inside a string property (decode it with `fromjson`), or a message that embeds an
	// identifier (match it with `test` or `startswith`). For example, for a fault nested as a JSON string:
	//   .error_message | fromjson? | .faultstring // "" | test("^Node \\S+ is locked by host \\S+, please retry")
	// Only create (and dispatch) read it, and only when the vendor answered 409; the 409 gate is in the
	// controller and cannot be widened from here. The program's input '.' is the 409 body parsed as ONE
	// JSON document; a body that is not JSON, or was cut at 2048 bytes, matches nothing and the program is
	// not run. It must return a boolean. Anything but true -- false, an error, a non-boolean -- leaves the
	// 409 unclassified, so the controller confirms with an existence check as it does when the field is
	// absent. It may be set together with ConflictNotCreated; either one matching is enough.
	// WARNING: this brings back the pattern power ConflictNotCreated leaves out on purpose. Accept only
	// answers the vendor documents as "nothing was created", and anchor the pattern: a predicate loose
	// enough to also accept a 409 that means "it already exists" retries a create that landed, and a
	// duplicate can result.
	// NOT COVERED: a create delegated through createApiRef, for the same reason as ConflictNotCreated.
	// +optional
	ConflictNotCreatedBody *ConflictNotCreatedProgram `json:"conflictNotCreatedBody,omitempty"`
	// Async declares long-running-operation (async) handling for this mutating verb: after the trigger call
	// returns an operation handle, the controller polls an operations endpoint until it reaches a terminal
	// status, turning an asynchronous API into a synchronous reconcile. Set only on create/update/delete.
	// +optional
	Async *AsyncConfig `json:"async,omitempty"`
	// OmitUnchanged lists top-level spec fields this verb must LEAVE OUT of the update body when the
	// vendor is already known to hold the same value. Permitted only on an `update` action.
	//
	// WHY IT EXISTS (issue 1314): some vendors treat a field's PRESENCE as the intent to change it, so
	// sending an unchanged value is not a no-op -- it fires the side effect that sending a NEW value
	// would. The measured instance is an Azure DevOps project, where a PATCH carrying `name` at its
	// current value makes the vendor perform a rename from X to X and EMAIL EVERY PROJECT MEMBER that the
	// project was renamed. It is not an Azure DevOps special case: a `lastModified` bump, a version
	// increment, a re-validation triggered by touching a field, or an API that rejects a no-op change all
	// behave this way.
	//
	// A field is omitted only when ALL THREE hold, and anything unknown means it is SENT:
	//
	//  1. it is listed here, and
	//  2. its digest has not changed since the last applied spec -- an author's edit is always sent, and
	//     with no recorded baseline at all (fresh adoption) the field is sent, or a genuine rename would
	//     be dropped on the first update after adoption, and
	//  3. the last completed Observe found the vendor holding the same value.
	//
	// (3) IS WHAT MAKES IT SAFE, and it is the whole reason this is not simply "omit when unchanged". An
	// async update that is ACCEPTED (202) and then fails at the vendor is recorded as sent, so spec and
	// baseline agree while the vendor does not: without (3) the field would be omitted for ever and the
	// change never re-sent -- a silent permanent divergence, worse than the notification this removes.
	// A field the last Observe saw differing is therefore sent, changed or not, which is what repairs it.
	//
	// INEFFECTIVE FOR A FIELD THE VENDOR'S RESPONSE DOES NOT CARRY, deliberately and visibly. Agreement
	// cannot be shown for a value that is never returned, so such a field is always sent and listing it
	// does nothing. That is the honest outcome: the alternative -- treating "not returned" as "agrees" --
	// would reinstate exactly the divergence (3) exists to prevent.
	//
	// TOP-LEVEL FIELDS ONLY. The comparison this rests on works on top-level digests, so a nested path is
	// out of scope; a dotted path here is a declaration the controller cannot honour.
	//
	// NO EFFECT on a kind whose update is a RESTAction (`updateApiRef`): that forwards the whole spec and
	// cannot be introspected, so the option is reported as a stated no-op rather than silently ignored.
	// +optional
	OmitUnchanged []string `json:"omitUnchanged,omitempty"`
}

// Correlation declares how ONE invocation of a dispatch verb is identified afterwards, which is the only
// thing that makes a dispatch safe in a level-based reconciler.
//
// A dispatch-style endpoint (ArgoCD sync, GitHub workflow_dispatch, Jenkins build, Argo resubmit) fits
// none of the CRUD five: two POSTs are two runs, so the call is not idempotent, and the canonical case
// answers 204 with an empty body, so nothing comes back to key on. Without correlation every reconcile
// would re-fire it, which is why this is required rather than optional (#199).
//
// It is NOT the async case. AsyncConfig/OperationRef extract a handle FROM THE TRIGGER RESPONSE and poll
// it; where that handle exists, async already covers the endpoint and no dispatch verb is needed. The
// token here travels the other way: the CR supplies it, the API echoes it, and the controller finds it
// again in a collection. That is the only loop available when the trigger tells you nothing.
//
// The token IS the resource's identity, which answers what drift means for an action. Observation reduces
// to a findby: the token is found => Ready, nothing fires; the token is absent => the resource does not
// exist => the dispatch fires. Changing the token in the spec is therefore a NEW invocation, and firing
// for it happens exactly once, because its own run is what then stops it. Comparison is scoped to this
// field alone and never fullSpec, so an unrelated spec edit cannot read as drift on a resource whose only
// response to drift would be to POST again.
type Correlation struct {
	// FromSpec is the dot-path of the spec field the CR supplies as the correlation token, e.g.
	// "inputs.correlationId". It must resolve to a field that exists in the generated spec schema;
	// generation refuses otherwise, since a token the CR cannot carry can never be matched.
	// +required
	FromSpec string `json:"fromSpec"`
	// Observe is the collection endpoint in which the invocation becomes visible.
	// +required
	Observe CorrelationObserve `json:"observe"`
	// EchoedAt is the path, PER ITEM of that collection, at which the token comes back — e.g.
	// ".inputs.correlationId". Uses the same path dialect as itemsPath and async.poll.statusPath.
	//
	// Whether a given vendor really echoes the token is exactly what this field forces the author to
	// establish before the RestDefinition is accepted, instead of discovering it as a resource that
	// reports Ready and never converges.
	// +required
	EchoedAt string `json:"echoedAt"`
}

// CorrelationObserve is the collection read in which a dispatched invocation is looked up.
type CorrelationObserve struct {
	// Method for the collection read. POST is allowed because some APIs expose search that way.
	// +kubebuilder:validation:Enum=GET;POST
	// +required
	Method string `json:"method"`
	// Path of the collection endpoint, written exactly as the OAS document declares it (paths are matched
	// by exact string, so a differing parameter name is a miss).
	// +required
	Path string `json:"path"`
	// ItemsPath names the property holding the collection when the response is an ENVELOPE rather than a
	// bare array — e.g. "workflow_runs" for {"total_count": 3, "workflow_runs": [...]}.
	//
	// Same rule, and the same reason, as the findby itemsPath: optional because the common envelope has
	// exactly one array property, required as soon as there is more than one, because guessing searches
	// the wrong list and reports not-found — which here means firing the dispatch a second time.
	// +optional
	ItemsPath string `json:"itemsPath,omitempty"`
	// Pagination walks the collection page by page while looking for the echoed token.
	//
	// Absent means a SINGLE page, which is what this verb did before 0.73.0. That was a correctness
	// problem and not only a scale one: a dispatch whose echo had fallen past page one was reported
	// ABSENT, and on a dispatch kind not-found is what makes the controller fire the invocation again.
	// So a collection longer than one page could re-run something that had already happened.
	//
	// The walk is the same one a paginated findby uses, so the same strategies, the same bounds and the
	// same three-valued outcome apply — in particular, exhausting a bound is reported as its own outcome
	// and NEVER as absence.
	// +optional
	Pagination *Pagination `json:"pagination,omitempty"`
	// Queries are static query parameters sent on EVERY page of the correlation walk, including after
	// the pagination token is appended.
	//
	// WHY THIS EXISTS. A vendor can make its pagination MODE depend on a query parameter. Zendesk
	// switches to cursor pagination only when `page[size]` is sent: without it the response carries no
	// `meta.has_more` or `meta.after_cursor`, so a declared continuationToken pagination has nothing to
	// follow and the walk sees one page. A dispatch kind whose correlation token is not on that page can
	// then never reach Ready, and files nothing either -- with no error on the CR (issue 719).
	//
	// ON EVERY PAGE is the load-bearing half. The obvious implementation threads these into the first
	// request and lets pagination build the rest, which drops them from page 2 onward -- and on such a
	// vendor the walk silently reverts to offset mode mid-walk, so the token path disappears and the walk
	// stops after one page with no error. It works here because WalkPaginated reuses one call
	// configuration for every page and the paginator only ADDS its token to the existing query
	// (continuation_token.go: `q := req.URL.Query()`, then `q.Set`), rather than replacing it.
	//
	// A MISSPELLED KEY IS REFUSED, NOT PRUNED, which is why this reuses QueryParam rather than a map:
	// `name` and `value` are both required, so `{nmae: "x"}` prunes to `{}` at admission and then fails
	// the required check. An open map would accept the typo and drop it silently -- the shape that made
	// this field necessary in the first place, since `queries` on a verb was pruned with only a helm
	// warning on 0.73.0.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Queries []QueryParam `json:"queries,omitempty"`
	// ResponseTransform reshapes EACH ITEM of the collection before echoedAt is evaluated against it,
	// exactly as a findby verb's responseTransform does.
	//
	// Without it, echoedAt has to address the vendor's raw item shape — and it is a dot-path, which
	// cannot select one element of an array by a field value. A token carried in a custom-fields list
	// (Zendesk: `custom_fields: [{id: 31750115749148, value: "<token>"}]`) is unreachable without first
	// reshaping the item, which is why this exists rather than making echoedAt an expression: one
	// mechanism, applied where findby already applies it, instead of a second path dialect.
	// +optional
	ResponseTransform *JQProgram `json:"responseTransform,omitempty"`
}

// ConflictNotCreatedMatcher is one exact-equality test against a 409 response body. See
// VerbsDescription.ConflictNotCreated.
type ConflictNotCreatedMatcher struct {
	// Path is a dotted path to a string property of the JSON body, e.g. ".typeKey" or ".error.code".
	// Property names only: no indexes, wildcards or expressions.
	// +kubebuilder:validation:Pattern=`^(\.[A-Za-z_][A-Za-z0-9_-]*)+$`
	// +kubebuilder:validation:MaxLength=128
	Path string `json:"path"`
	// Equals lists the exact string values of the property that mean nothing was created. Compared with
	// string equality, case-sensitively: no prefix, substring or regex.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	Equals []string `json:"equals"`
}

// AsyncConfig declares how a mutating verb's long-running operation is driven to completion.
type AsyncConfig struct {
	// Mode selects how the long-running operation is driven:
	//   - "blocking" (default): the trigger reconcile polls the operation to completion inline (Model A).
	//     Simplest, but occupies a reconcile worker for the duration of the operation.
	//   - "requeue": the trigger reconcile fires the operation, records its handle, and returns; each
	//     subsequent reconcile polls the operation once and requeues until it reaches a terminal status
	//     (Model B). Non-blocking — it never pins a worker — and adds terminal-failure detection to the
	//     otherwise blind "wait for the resource to appear" pending flow. Because the operation is triggered
	//     before its handle is recorded, the trigger must be idempotent (as for blocking mode). requeue
	//     applies to create/update; delete always polls inline, since the finalizer must be held until the
	//     delete operation completes.
	// +kubebuilder:validation:Enum=blocking;requeue
	// +optional
	Mode string `json:"mode,omitempty"`
	// OperationRef: how to extract the operation handle from the trigger response.
	// +required
	OperationRef OperationRef `json:"operationRef"`
	// Poll: the polling endpoint and its terminal semantics.
	// +required
	Poll PollConfig `json:"poll"`
	// PostGet: after terminal success, re-run the resource's get/findby to fetch the final state.
	// +optional
	PostGet bool `json:"postGet,omitempty"`
}

// OperationRef declares how to extract the async operation handle from the trigger response.
type OperationRef struct {
	// In: where the handle is located: "body" (a JSONPath into the trigger response body) or "header".
	// +kubebuilder:validation:Enum=body;header
	// +required
	In string `json:"in"`
	// Path: the JSONPath (for in=body) or header name (for in=header) that carries the handle.
	// +required
	Path string `json:"path"`
	// JQ: optional gojq program to derive the handle from the raw value at Path (e.g. an id from a URL).
	// +optional
	JQ *JQProgram `json:"jq,omitempty"`
}

// PollConfig declares the polling endpoint and the values that mark a terminal outcome.
type PollConfig struct {
	// Method: the HTTP method for the poll call (GET in practice).
	// +kubebuilder:validation:Enum=GET
	// +optional
	Method string `json:"method,omitempty"`
	// Path: the poll endpoint template. Two things must hold together, and both are checked when the
	// RestDefinition is processed rather than left to fail on the first poll:
	//
	//  1. it must contain the literal {operationId} token — that is the parameter name the extracted handle
	//     is bound to in rest-dynamic-controller;
	//  2. it must be an EXACT key of the OAS paths object, because paths are resolved by exact string
	//     lookup.
	//
	// Together they mean the poll endpoint must be declared in the OAS document with a path parameter whose
	// name matches handleParam below.
	// +required
	Path string `json:"path"`
	// HandleParam is the NAME of the path parameter in Path that receives the extracted operation handle.
	// Defaults to "operationId".
	//
	// Despite that default's spelling this is NOT the OAS `operationId` keyword: that identifies an
	// operation definition and is optional, whereas this names a path parameter. An async API is not
	// required to expose anything called operationId — it only has to return a handle somewhere in the
	// trigger response (declared by operationRef) and offer a poll endpoint that accepts it.
	//
	// Set this when the OAS document names the parameter something else, which vendor specs routinely do:
	// Aruba's baremetal API declares .../monitor/{id}, so path: .../monitor/{id} with handleParam: id uses
	// that document unmodified. Before this field existed the document had to be patched to rename the
	// parameter to operationId.
	//
	// Requires rest-dynamic-controller >= 0.18.0; an older controller ignores it and binds to operationId.
	// +optional
	HandleParam string `json:"handleParam,omitempty"`
	// StatusPath: JSONPath to the status field in the poll response.
	// +required
	StatusPath string `json:"statusPath"`
	// SuccessValues: status values that mark terminal success.
	// +kubebuilder:validation:MinItems=1
	// +required
	SuccessValues []string `json:"successValues"`
	// FailureValues: status values that mark terminal failure.
	// +optional
	FailureValues []string `json:"failureValues,omitempty"`
	// IntervalSeconds: delay between polls. Defaults to 1.
	// +optional
	IntervalSeconds int `json:"intervalSeconds,omitempty"`
	// MaxAttempts: maximum number of poll attempts. Defaults to 10.
	// +optional
	MaxAttempts int `json:"maxAttempts,omitempty"`
	// TimeoutSeconds: overall cap on the polling loop. 0 means no explicit cap (bounded by MaxAttempts).
	// +optional
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// HeaderItem is a single static HTTP header injected on every request for a verb.
type HeaderItem struct {
	// Name is the HTTP header name, e.g. 'Accept' or 'Content-Type'.
	// +required
	Name string `json:"name"`
	// Value is the HTTP header value, sent verbatim.
	// +required
	Value string `json:"value"`
}

// QueryParam is a single static query parameter injected on every request for a verb.
type QueryParam struct {
	// Name is the query parameter name, e.g. 'api-version'.
	// +required
	Name string `json:"name"`
	// Value is the query parameter value, sent verbatim.
	// +required
	Value string `json:"value"`
}

// +kubebuilder:validation:XValidation:rule="!(has(self.createApiRef) && has(self.observeApiRef) && !has(self.observeApiRef.notFoundExpr))",message="createApiRef with observeApiRef requires observeApiRef.notFoundExpr, so a create can be triggered when the delegated observe reports the resource absent"
// A DELEGATED OBSERVE WITH notFoundExpr IS ALSO A CONVERGENCE CHECK, and this rule used to ignore it
// while the rule ABOVE required it. The two contradicted each other: a definition that satisfied
// "createApiRef with observeApiRef requires notFoundExpr" was then rejected for having no get or
// findby verb, so the composition the first rule exists to enable could not be expressed at all.
//
// FOUND BY A CONSUMER WHOSE KIND IT BLOCKED, not by a test: keycloak-config-kog's client-scope
// assignment has no per-item read -- the vendor answers 404 for the assignment URL whether or not
// the scope is assigned -- so get and findby are both unavailable, while notFoundExpr over the
// client's whole optional-scope list answers the question exactly.
//
// THIS IS NOT A LOOSENING. notFoundExpr is a gojq boolean over {spec, status} evaluated on every
// ordinary reconcile (observe_restaction.go), so it is level-based in the same sense a get is. What
// the rule must forbid is a createApiRef with NO way to tell whether the create landed, and that is
// still forbidden.
//
// AND DO NOT "SIMPLIFY" THIS BY TELLING SUCH A KIND TO DECLARE A get ANYWAY. A get pointed at a URL
// that always answers 200 is worse than no get: externalResourceStillExists would read the resource
// as verifiably PRESENT after a successful delete and hold the finalizer forever (see issue 885).
// +kubebuilder:validation:XValidation:rule="!has(self.createApiRef) || self.verbsDescription.exists(v, v.action == 'get' || v.action == 'findby') || (has(self.observeApiRef) && has(self.observeApiRef.notFoundExpr))",message="createApiRef requires a get or findby verb, or an observeApiRef with notFoundExpr, so the controller can verify the create converged (level-based convergence)"
// +kubebuilder:validation:XValidation:rule="!self.verbsDescription.exists(v, v.action == 'delete' && has(v.absenceNotObservable) && v.absenceNotObservable) || !(self.verbsDescription.exists(v, v.action == 'findby' || (v.action == 'get' && (has(v.notFoundBody) || has(v.notFoundCodes)))) || (has(self.observeApiRef) && has(self.observeApiRef.notFoundExpr)))",message="absenceNotObservable on the delete verb contradicts an absence signal on this kind (notFoundBody or notFoundCodes on the get, a findby verb, or observeApiRef.notFoundExpr)"
// +kubebuilder:validation:XValidation:rule="!has(self.compareScope) || self.compareScope != 'identifiersAndStatus' || (has(self.identifiers) && size(self.identifiers) > 0) || (has(self.additionalStatusFields) && size(self.additionalStatusFields) > 0)",message="compareScope 'identifiersAndStatus' requires at least one identifier or additionalStatusField to compare against"
// +kubebuilder:validation:XValidation:rule="!has(self.compareScope) || self.compareScope != 'updatable' || self.verbsDescription.exists(v, v.action == 'update')",message="compareScope 'updatable' requires an update verb: with no update verb the set of updatable fields is empty, so nothing would ever be compared and the resource would silently never report drift"
// +kubebuilder:validation:XValidation:rule="!(has(self.includedSpecFields) && has(self.excludedSpecFields))",message="declare at most one of includedSpecFields or excludedSpecFields: an allowlist and a blocklist over the same fields is a contradiction, not a merge"
// +kubebuilder:validation:XValidation:rule="!self.verbsDescription.exists(v, v.action == 'dispatch') || !self.verbsDescription.exists(v, v.action == 'create' || v.action == 'update')",message="a 'dispatch' verb cannot be combined with 'create' or 'update': the dispatch IS the create, and there is nothing an update of a past invocation could mean"
// +kubebuilder:validation:XValidation:rule="self.verbsDescription.filter(v, v.action == 'dispatch').size() <= 1",message="declare at most one 'dispatch' verb: two dispatches on one kind have no defined order and no way to tell which one a correlated invocation came from"
// +kubebuilder:validation:XValidation:rule="!self.verbsDescription.exists(v, v.action == 'dispatch') || !(has(self.createApiRef) || has(self.updateApiRef) || has(self.deleteApiRef) || has(self.observeApiRef))",message="a 'dispatch' verb cannot be combined with any *ApiRef: delegating to a Snowplow RESTAction and declaring a correlated dispatch are the two alternative answers to the same problem, and declaring both leaves which one runs decided by the order of checks in the controller rather than by the author"
// +kubebuilder:validation:XValidation:rule="!has(self.dependentLookups) || self.dependentLookups.all(i, l, !has(l.parameters) || l.parameters.all(p, !has(p.fromLookup) || self.dependentLookups.exists(j, o, j < i && o.name == p.fromLookup)))",message="a dependentLookups parameter's fromLookup must name a lookup declared EARLIER in the list: resolution is in declaration order, and restricting references to preceding entries makes a cycle unrepresentable rather than something detected at runtime"
// NOTE: the two checks that a dependentLookup resolver names a DECLARED lookup are deliberately NOT CEL
// rules here. They have to traverse verbsDescription x fieldMapping, and neither list carries a MaxItems
// bound -- verbsDescription's was removed on purpose (#169), because bounding it only ever existed to keep
// a different rule inside the cost budget. Written as CEL they are refused outright by the apiserver:
// "estimated rule cost exceeds budget by factor of more than 100x", and worse, they push the TOTAL for the
// whole schema over its limit, which takes down the entire CRD install rather than one validation. Measured
// with the apiserver's own estimator in crd_cost_budget_test.go, which exists so this cannot regress.
//
// They are enforced at generation instead, by validateDependentLookups, where there is no cost budget and
// the message can name the offending verb. That is the same place a per-verb oasPath disagreement is
// refused.
// +kubebuilder:validation:XValidation:rule="!self.verbsDescription.exists(v, v.action == 'dispatch') || !has(self.compareScope)",message="compareScope cannot be set alongside a 'dispatch' verb: a dispatch is compared on its correlation token alone, so any other scope would make an unrelated spec edit read as drift on a resource whose only response to drift is to fire the dispatch again"
type Resource struct {
	// Name: the name of the resource to manage
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Kind is immutable, you cannot change that once the CRD has been generated"
	// +required
	Kind string `json:"kind"`
	// VerbsDescription: the list of verbs to use on this resource
	//
	// A per-verb oasPath override used to be refused here, because the field shipped in the CRD and
	// NOTHING READ IT: the write was admitted and the verb resolved from spec.oasPath regardless, silently
	// generating the CRD from the wrong document. The rule is gone because #108 implemented it -- every
	// per-verb lookup now resolves against the verb's own document, and two documents that disagree about
	// a merged parameter are refused at generation rather than resolved by verb order.
	//
	// The MaxItems=32 bound went with it. It was never a limit on verbs; it existed only to keep that
	// rule's comprehension inside the apiserver's CEL cost budget, which an unbounded one exceeds at
	// CRD-install time -- taking the whole CRD down rather than just the validation (#169).
	// +required
	VerbsDescription []VerbsDescription `json:"verbsDescription"`
	// DependentLookups declares named, pre-call reads whose selected value feeds a field of the main
	// request, via a fieldMapping entry whose resolver names the lookup.
	//
	// This is the shape apiLookup could not express and was removed for (ff66424): its Action had to name
	// a verb in verbsDescription, and that field is a closed enum, so an auxiliary endpoint could not be
	// declared at all. A lookup is declared HERE, as a sibling of verbsDescription, precisely so it can
	// name any endpoint in the document without widening that enum.
	//
	// Two consumers define this shape, filed independently by two providers:
	//   - oasgen-provider#108's GitHub GitRef needs a CHAIN -- the default branch, then that branch's sha
	//     -- where the second read's path parameter is the first read's result.
	//   - rest-dynamic-controller#30's KeycloakClient needs client-side MATCHING over a list: find the
	//     authentication flow whose alias equals a CR field, take its id.
	//
	// MaxItems is REQUIRED, not stylistic: the uniqueness and ordering rules below are CEL comprehensions,
	// and Kubernetes costs a rule statically against the declared bound. An unbounded list estimates as
	// effectively infinite and the apiserver refuses the whole CRD -- taking the install down rather than
	// the RestDefinition (#169). Eight is generous; the two known consumers use two and one.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.all(l, self.filter(o, o.name == l.name).size() == 1)",message="dependentLookups names must be unique: a fieldMapping resolver names a lookup, so two lookups sharing a name leave which one runs decided by list order rather than by the author"
	// +optional
	DependentLookups []DependentLookup `json:"dependentLookups,omitempty"`
	// Identifiers: the list of fields to use as identifiers - used to populate the status of the resource
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Identifiers are immutable, you cannot change them once the CRD has been generated"
	// +optional
	Identifiers []string `json:"identifiers,omitempty"`
	// AdditionalStatusFields: the list of fields to use as additional status fields - used to populate the status of the resource
	//
	// APPEND-ONLY, not immutable. Entries may be added at the end; the existing ones must stay in place,
	// in order, unchanged.
	//
	// Fully immutable was too strong and blocked an ordinary upgrade: a KOG chart that adds a status field
	// -- github-provider-kog 0.3.2 adding `merged` and `merged_at` to PullRequest -- could not be applied
	// over an existing install at all, and the only way through was deleting the RestDefinition and its
	// CRs. On the cluster that hit it those CRs were 24 publish records, so that was not an option.
	//
	// Appending is safe: the generated CRD gains optional status properties (and any printer columns), and
	// stored objects simply do not carry them yet. The operations still refused are the ones that break
	// stored objects or columns -- removing, renaming, reordering, or changing an existing entry.
	//
	// The rule is a prefix comparison. `oldSelf.all(i, v, self[i] == v)` is a TWO-VARIABLE comprehension,
	// available in the apiserver's CEL from Kubernetes 1.32, which is below this chart's 1.36 floor. The
	// obvious alternative, `self.slice(0, size(oldSelf)) == oldSelf`, needs ext.Lists, which the apiserver
	// only enables from 1.34 -- and a CRD whose CEL does not compile is rejected outright, so that would
	// have broken installs on 1.33 rather than merely failing to validate.
	//
	// MaxItems and MaxLength are REQUIRED for the rule above, not stylistic. Kubernetes costs a CEL rule
	// statically, and a comprehension over an unbounded list of unbounded strings estimates as effectively
	// infinite: the apiserver refused the whole CRD with "estimated rule cost exceeds budget by factor of
	// more than 100x", which rejects the install rather than the RestDefinition. The bounds make the
	// estimate finite. They are generous -- a resource with more than 64 additional status fields, or a
	// field path longer than 253 characters, is not a thing we have seen.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="size(self) >= size(oldSelf) && oldSelf.all(i, v, self[i] == v)",message="AdditionalStatusFields is append-only: you may add new entries at the end, but existing entries cannot be removed, renamed, reordered or changed once the CRD has been generated"
	// +optional
	AdditionalStatusFields []string `json:"additionalStatusFields,omitempty"`
	// CompareScope selects which fields the drift comparison (Observe) considers when deciding whether the
	// external resource is up to date.
	//   - "fullSpec" (default, also when unset): every spec field is compared against the observed response.
	//   - "identifiersAndStatus": only the fields listed in identifiers + additionalStatusFields are compared.
	//     Fields outside that set no longer trigger updates, so use this ONLY when those fields capture
	//     everything worth reconciling (e.g. all other spec fields are create-only / server-managed). It trades
	//     precision for ergonomics: no per-field responseTransform/fieldMapping is needed to stop false drift on
	//     divergently-shaped response fields. Being reconcile behavior rather than CRD shape, it is mutable.
	//   - "updatable": only the fields the UPDATE verb's request body can actually express are compared,
	//     derived from the OAS rather than declared by hand. A field the update cannot send is a field the
	//     controller cannot fix, so comparing it can only produce an update that changes nothing and a
	//     difference that returns on the next reconcile. This sits between "fullSpec" (which loops on
	//     server-assigned or create-only fields) and "identifiersAndStatus" (which stops comparing almost
	//     everything, including drift that IS fixable). Requires an update verb — see the validation below.
	// +kubebuilder:validation:Enum=fullSpec;identifiersAndStatus;updatable
	// +optional
	CompareScope string `json:"compareScope,omitempty"`
	// PruneUpdateBody controls the update-body prune (issue 960): when the CR carries a nested key that the
	// UPDATE operation's request-body schema does not list and does not require, the controller does not send
	// it. That keeps a create-only or read-only nested field from riding along on every spec edit.
	//
	// ABSENT MEANS TRUE, and the CRD carries NO `default:` on purpose: an apiserver-materialised default is
	// visible to CEL validation and would permanently satisfy has(self.pruneUpdateBody). Set it to false
	// ONLY when the vendor tolerates keys its own document does not list and you need them sent.
	//
	// Either way the outcome is visible: the UpdateBodyComplete condition on each resource names the paths
	// that were dropped ("K of M request-body paths"), or says the prune is OFF. Being reconcile behaviour
	// rather than CRD shape, it is mutable.
	// +optional
	PruneUpdateBody *bool `json:"pruneUpdateBody,omitempty"`
	// ConfigurationFields: the list of fields to use as configuration fields
	// MUTABLE since this change, on the principle #666 settled: gate on DATA LOSS, not on symmetry.
	//
	//	ADD     a spec property is pruned; whatever live CRs hold there goes with it, irreversibly
	//	        -> DESTRUCTIVE, and warned about by name before the apply
	//	REMOVE  the property comes back -> ADDITIVE; nothing is ever lost -> no gate
	//
	// This field had the SAME shape as excludedSpecFields and was named in #666's own symptom list with
	// the identical error message -- that issue documented two frozen fields and unfroze one. Adding an
	// entry calls removeConfiguredFields from the SPEC builder, so the property is pruned exactly as an
	// exclusion prunes it; removing one lets it return.
	//
	// NOT append-only, for the same reason excludedSpecFields is not: removals lose nothing, so there is
	// nothing for a gate to protect. And it is the REMOVAL that a consumer needs in the case that
	// motivated #666 -- a credential sitting in a CR spec, where the remedy is to move it into the
	// Configuration CR and the author has to be able to change their mind afterwards.
	//
	// WHY identifiers IS STILL IMMUTABLE and this is not, since they sit two fields apart: both of that
	// field's directions lose something. Adding an identifier under `AND` makes matching STRICTER, so a
	// CR that matched its external object can stop matching and be orphaned or re-created; removing one
	// makes it LOOSER, which is #444's measured case -- a CR adopted a different object on a shared
	// non-unique field, reported Synced=True, and then deleted it. The principle keeps that field frozen
	// and frees this one; it is not an inconsistency.
	// +optional
	ConfigurationFields []ConfigurationField `json:"configurationFields,omitempty"`
	// ExcludedSpecFields: the list of fields to exclude from the spec of the generated CRD (for example
	// server-generated technical IDs could be excluded)
	//
	// MUTABLE, and deliberately not append-only (#666). It was strictly immutable until 0.72.0, which made a
	// blocklist unrecoverable: a wide vendor schema inverts badly -- Keycloak's RealmRepresentation has 152
	// fields, so "I want 30 of them" means naming ~122 exclusions, and one wrong entry could only be undone by
	// deleting the RestDefinition and with it every CR of that kind. Append-only would not have helped, because
	// the recovery an author needs is REMOVING an entry they should never have added.
	//
	// Changing it regenerates the CRD rather than being silently accepted: excludedSpecFields lives in
	// spec.resource, and status.resourceHash is a sha256 over the WHOLE of spec.resource, so an edit here is
	// drift on the next Observe and Update re-renders. That is the property that makes this safe to unfreeze,
	// and it is the one to re-check before unfreezing anything else in this struct.
	//
	// REMOVING an entry widens the spec, which is always safe. ADDING one prunes a property the CRD may
	// already be serving, and any CR that still sets it will be rejected on its next apply -- so generation
	// emits a warning naming the field (status.schemaWarnings plus a Warning event) rather than refusing. The
	// apiserver prunes the field from stored CRs without consulting this provider, so refusing the edit would
	// not protect anything that is not already at risk; the author is the only one who can say whether the
	// field is still wanted.
	//
	// WHAT THE EXCLUSION IS APPLIED TO: the MERGED, FINISHED spec, not the raw create-verb schema. The
	// generator starts from the request body of the verb that defines the resource (create, then dispatch,
	// then update only when neither of those is declared, #236), then mutates it in a fixed order:
	// addParametersToSpec merges the path and query parameters of EVERY verb into it, configurationRef is
	// added, configurationFields are pulled out, and only THEN does the exclusion run. A path names a
	// property of that result, wherever it came from. Three readings of these semantics have been wrong
	// because nothing here said so, and one of them explained a missing `uuid` by two different mechanisms
	// and retracted both.
	//
	// The consequence authors need. A field that is in neither the create body NOR any verb's parameters is
	// not in the spec, so excluding it removes nothing. An OPTIONAL parameter that only get or update
	// declares (a query parameter, say) DOES enter the spec and IS removed by an exclusion naming it. A
	// REQUIRED parameter -- every path parameter is one -- is NOT removed: excluding it would leave a kind
	// that cannot build its own request URL, so generation warns instead (#410) and keeps the property,
	// unless the status schema can supply it (it is an identifier or an additionalStatusField), in which
	// case the exclusion removes it as usual.
	//
	// A no-op entry WARNS rather than failing: a SchemaGenerationError with code CodeFieldNotFound, "field
	// '<name>' set in excludedSpecFields not found in schema". includedSpecFields is the opposite on the
	// same mistake -- an entry that matches nothing is FATAL there -- and the two are mutually exclusive at
	// admission, so a list is one or the other.
	//
	// AN ABSENT WARNING DOES NOT PROVE THE FIELD WAS REMOVED. Three cases are silent: (1) a ONE-segment
	// exclusion that a request-direction fieldMapping already supplies is suppressed on purpose (#484) --
	// the mapping omitted the parameter from the spec, the two declarations are meant to coexist, and the
	// exclusion is inert because the mapping did the job; (2) an empty list returns before looking at
	// anything; (3) a required parameter that status cannot satisfy gets the #410 warning above, a
	// DIFFERENT message from the not-found one, and is not removed. Read the warning text, not only its
	// presence or absence.
	//
	// THE INVERSE HOLDS TOO: an absent warning does not prove an exclusion is PRESENT either, and a property
	// missing from the generated spec is NOT evidence that excludedSpecFields removed it. The commonest other
	// cause is a request-direction fieldMapping supplying that parameter, which omits its own spec property;
	// the field may also simply not be in the create body or in any verb's parameters. Before suspecting an
	// exclusion, check in this order: is the field in the create body or a verb parameter at all, and does a
	// fieldMapping supply it? Only then look at this list.
	// +optional
	ExcludedSpecFields []string `json:"excludedSpecFields,omitempty"`
	// IncludedSpecFields: the ALLOWLIST counterpart of excludedSpecFields. When set, the generated spec keeps
	// ONLY these fields (plus the machinery described below); when unset, nothing changes.
	//
	// A blocklist inverts badly on a wide vendor schema. Keycloak's RealmRepresentation has 152 fields, so
	// "I want 30 of them" means naming ~122 exclusions, and a list that long is easy to get wrong. (Until
	// 0.72.0 excludedSpecFields was also immutable, so getting it wrong once was unrecoverable without deleting
	// the RestDefinition and its CRs; #666 lifted that, but the INVERSION is the reason this field exists and
	// it is unaffected -- naming 122 exclusions correctly is still worse than naming 30 inclusions.) The Keycloak KOG
	// abandoned the vendor document over exactly this and hand-writes a curated OAS per kind -- a 328-line
	// generator plus a vendored subset standing in for a 30-line RestDefinition.
	//
	// It is a correctness control as much as an economy. An unbounded generated schema is a liability at the
	// apiserver: a CRD has already been taken down here by the CEL cost budget (#169, "estimated rule cost
	// exceeds budget" is a CRD-INSTALL failure, not a validation failure). Bounding what gets generated is
	// load-bearing even for a single integration.
	//
	// APPEND-ONLY rather than immutable, following additionalStatusFields. Widening a subset is safe -- the
	// CRD gains fields. Narrowing it removes fields that live CRs may be setting, which is the thing
	// immutability actually protects against. See the note on AdditionalStatusFields above for why the rule
	// is a prefix comparison and why the MaxItems/MaxLength bounds are required rather than stylistic: a CEL
	// comprehension over an unbounded list costs as effectively infinite and gets the whole CRD rejected.
	//
	// Dot-notation selects nested fields, as in excludedSpecFields. A path naming a parent keeps that parent's
	// whole subtree; naming a child keeps the parent and only the listed children.
	//
	// ALWAYS KEPT, whether listed or not, because they are machinery the resource cannot function without:
	// configurationRef (without it the resource has no way to reference its credentials), spec fields derived
	// from REQUIRED OAS parameters (without them the resource cannot build its own URL -- the same breakage
	// #197 fixed), and the identifier selectors materialised into the spec of a resource with no create verb
	// (without them findby can never match). Optional parameter-derived fields are ordinary fields and can be
	// dropped.
	//
	// A listed field that does not exist in the generated schema is REFUSED, where excludedSpecFields only
	// warns. The asymmetry is deliberate: a typo in a blocklist silently leaves a field IN, where it is
	// visible and discoverable; a typo in an allowlist silently leaves a field OUT, and the author sees a
	// missing field with no explanation and a CR that fails validation on a field they believed they had
	// included.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="size(self) >= size(oldSelf) && oldSelf.all(i, v, self[i] == v)",message="IncludedSpecFields is append-only: you may add new entries at the end, but existing entries cannot be removed, renamed, reordered or changed once the CRD has been generated"
	// +optional
	IncludedSpecFields []string `json:"includedSpecFields,omitempty"`
	// RequirePresentFields are spec paths whose ABSENCE from the observed object is drift (issue 886).
	//
	// THE DEFAULT IS THAT AN ABSENT KEY IS NOT DRIFT, and that default is right for almost every field: a
	// vendor that omits a key it does not populate, or one that returns a partial representation, would
	// otherwise be reported as drifting forever and the resource would update on every reconcile. So the
	// comparison skips a key the observed object does not carry.
	//
	// WHICH IS WRONG FOR A FIELD THE VENDOR IS SUPPOSED TO ECHO. If a resource declares a setting and the
	// vendor silently drops it, the observed object simply lacks the key -- and the controller reports
	// Synced with the setting never applied. An OPT-IN whitelist is the only shape that fixes that without
	// changing the default for everyone: listing a path says "absence here IS drift", and listing none
	// leaves every existing resource comparing exactly as before.
	//
	// NOT FOR STATE RETURNED SOMEWHERE ELSE. A field the vendor reports under a different key, or nested
	// differently from the spec, is not absent -- it is elsewhere, and this field cannot find it. Use
	// responseTransform to reshape the response, inResponse on the verb to point at where the value
	// actually lives, or compareScope to narrow what is compared at all. Listing such a path here makes the
	// resource drift permanently, which is the same failure this field exists to prevent, arriving from the
	// other direction.
	//
	// A DECLARED EMPTY VALUE IS SATISFIED BY ABSENCE, so listing a path does not mean "this key must
	// always be in the response" -- it means "a NON-EMPTY declaration must be". A vendor that drops an
	// empty collection from its representation is behaving correctly, and reporting that as drift would
	// update on every resync forever, which is the failure the absent-key default exists to prevent.
	//
	// SO AN EMPTY VALUE MUST NOT BE REFUSED AT ADMISSION EITHER, which is the shape to avoid in a kind's
	// own schema: where omitting a key leaves the vendor's previous value in place, a declared empty
	// collection is the ONLY way to clear a setting, and a minItems:1 would make a restriction
	// impossible to undo. Measured on one vendor: five of eight config keys on a registration policy
	// accept an empty list and then do not carry the key at all.
	//
	// AN EMPTY VALUE IS nil, "", an empty list or an empty object -- NOT false and NOT 0. A vendor that
	// silently drops a false or a zero is doing exactly what this field exists to catch.
	//
	// THREE SHAPES ARE STILL REPORTED AS DRIFT and this field cannot currently fix them: a vendor that
	// returns the whole enclosing object empty, a vendor that returns an explicit null, and a
	// declaration that is only RECURSIVELY empty -- {"a": [], "b": []} is a two-key object, so it is not
	// empty by the rule above. Whether the last should count is deliberately unsettled: two fields of
	// one real resource give the same shape opposite meanings, where an all-empty object means "nobody
	// is permitted" on one and is indistinguishable from absence on the other. Empty-equals-absent is a
	// per-vendor, per-field property.
	//
	// Dot-notation selects nested fields, as in excludedSpecFields.
	//
	// NO APPEND-ONLY RULE, deliberately, unlike includedSpecFields. Narrowing an allowlist removes fields
	// that live CRs may be setting; removing an entry HERE only makes the comparison less strict, which
	// cannot invalidate a CR that already validates. The MaxItems/MaxLength bounds are still required: they
	// keep the list bounded for any future CEL rule, because a comprehension over an unbounded list costs
	// as effectively infinite and gets the whole CRD rejected.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	RequirePresentFields []string `json:"requirePresentFields,omitempty"`
	// ObserveApiRef, when set, delegates the OBSERVE of this resource to a Snowplow RESTAction instead of the
	// get/findby verbs: the rest-dynamic-controller invokes the referenced RESTAction (via snowplow /call,
	// under its own identity) each reconcile — passing the resource's name/namespace/uid, its identifier
	// values AND THE WHOLE SPEC under "spec" as request extras — and projects the RESTAction's composed .status into
	// this resource's status (leaving the runtime-managed conditions untouched). It dissolves proxies whose
	// only job is to compose a multi-call observation (read several sub-resources and shape one status). The
	// referenced RESTAction is trusted platform configuration. Being reconcile behavior rather than CRD
	// shape, it is intentionally mutable.
	// +optional
	ObserveApiRef *ApiRef `json:"observeApiRef,omitempty"`
	// CreateApiRef, when set, delegates CREATE of this resource to a Snowplow RESTAction instead of the
	// create verb: the controller invokes the referenced RESTAction (passing the resource's name/namespace/
	// uid and its whole spec — the desired state — as request extras) to run the multi-call provisioning
	// sequence, and projects any composed .status it returns into this resource's status. The RESTAction
	// MUST be idempotent: the controller does not verify per-call success — it re-invokes create every
	// reconcile until Observe reports the resource exists (level-based convergence). This therefore REQUIRES
	// a get/findby verb — OR an observeApiRef whose notFoundExpr reports non-existence — the observe that
	// reports non-existence; with none, the resource is marked Available after a single unverified
	// invocation. Dissolves proxies whose only job is to chain create calls (e.g. create instance -> attach
	// disk -> start).
	// +kubebuilder:validation:XValidation:rule="!has(self.statusSchema)",message="statusSchema is read only from observeApiRef; remove it here, or move it to observeApiRef if this resource has a delegated observe"
	// +optional
	CreateApiRef *ApiRef `json:"createApiRef,omitempty"`
	// DeleteApiRef, when set, delegates DELETE of this resource to a Snowplow RESTAction instead of the
	// delete verb: on deletion the controller invokes the referenced RESTAction (the teardown sequence) and
	// holds the finalizer until it succeeds. The RESTAction MUST be idempotent and tolerate an already-gone
	// sub-resource.
	// +kubebuilder:validation:XValidation:rule="!has(self.statusSchema)",message="statusSchema is read only from observeApiRef; remove it here, or move it to observeApiRef if this resource has a delegated observe"
	// +optional
	DeleteApiRef *ApiRef `json:"deleteApiRef,omitempty"`
	// UpdateApiRef, when set, delegates UPDATE of this resource to a Snowplow RESTAction instead of the
	// update verb: when Observe reports drift the controller invokes the referenced RESTAction (passing the
	// whole spec — the desired state) to re-apply it. Like create, the RESTAction MUST be idempotent.
	// +kubebuilder:validation:XValidation:rule="!has(self.statusSchema)",message="statusSchema is read only from observeApiRef; remove it here, or move it to observeApiRef if this resource has a delegated observe"
	// +optional
	UpdateApiRef *ApiRef `json:"updateApiRef,omitempty"`
	// AbsenceIsAuthoritative is an OPT-IN assertion that a SUCCESSFUL findby which matches nothing is
	// proof the external resource does not exist (issue 987). Absent by default, and absent changes
	// nothing for any existing definition.
	//
	// WHY IT EXISTS. After a create, the controller cannot tell "the vendor has not listed it yet" from
	// "the create never happened", so a findby no-match is read as UNDETERMINED and the resource waits.
	// That is the safe reading, and it costs one resync of a wrong condition. A kind that sets this block
	// tells the runtime the no-match is a real answer once the create is old enough (see after), so the
	// controller may stop waiting. The cost of the declaration being wrong is a released finalizer over
	// an external resource that still exists.
	//
	// WHY AN ASSERTION AND NOT A DERIVATION. pagination plus identifiersMatchPolicy: AND looks sufficient
	// and is not. AND means ALL identifiers must match; it does not establish that the match is UNIQUE,
	// nor that the match fields are IMMUTABLE after create. A mutable match field stops matching an object
	// that exists, which is exactly the false absence this must never produce. Deriving it would also
	// change behaviour for definitions that already set both fields for reasons their authors never
	// considered. So the author states what the schema cannot know, and the block's presence is that
	// statement.
	//
	// WHAT GENERATION REFUSES, because it can check these (at generation rather than admission, since
	// the check traverses verbsDescription and, written as CEL, would be costed against an unbounded
	// list -- the same bargain dependentLookups makes, #169):
	//   - the kind sets observeApiRef. The observe is DELEGATED, so a declared findby is never executed
	//     and the block would be a silent no-op, for the same reason as the next entry.
	//   - the kind has NO findby verb. There is no findby no-match to be authoritative about, so the
	//     block would be a silent no-op, and a declaration that does nothing reads as a safeguard.
	//   - the findby declares NO pagination AND the block does not set lookupIsComplete. Absent pagination
	//     means ONE PAGE, so a resource that exists beyond the vendor's default page is reported NOT FOUND
	//     (issue 818). Answering "absent" there releases a finalizer over a live resource -- strictly
	//     worse than the latch this replaces. Either declaring pagination or asserting lookupIsComplete
	//     satisfies it; the message names both.
	//   - the findby's identifiersMatchPolicy is OR or unset. OR means "at least one identifier matches",
	//     so a match is not proof of identity and cannot support an authoritative absence either. On the
	//     delete path that is not a wrong adoption but a destructive delete of a different live object.
	//     (With matchFieldsAreImmutable required, AND cannot miss through a renamed identifier.)
	//
	// WHAT GENERATION CANNOT CHECK, and therefore cannot vouch for: that the match fields are immutable
	// (hence matchFieldsAreImmutable, which must be written out rather than implied), that the lookup is
	// complete (hence lookupIsComplete) and the vendor's real listing lag (hence after).
	//
	// ONLY A SUCCESSFUL NO-MATCH COUNTS. A 5xx, a transport failure or an operation still in flight
	// stays undetermined whatever this block says.
	//
	// Like any edit to spec.resource this changes status.resourceHash, so editing it regenerates the CRD
	// once even though the generated schema does not depend on it.
	// +optional
	AbsenceIsAuthoritative *AbsenceIsAuthoritative `json:"absenceIsAuthoritative,omitempty"`
}

// AbsenceIsAuthoritative declares that a successful findby no-match is proof of non-existence, for a
// kind whose findby is complete over the candidates (paginated, or asserted via lookupIsComplete). See
// Resource.AbsenceIsAuthoritative for why this is an assertion and what generation refuses.
type AbsenceIsAuthoritative struct {
	// After is how old a create must be before a findby no-match is believed. It covers the vendor's
	// listing lag: a listing that has not yet caught up with a create it acknowledged.
	//
	// A Go duration string such as "90s", "2m" or "30m", typed as metav1.Duration so a consumer reads it
	// with the type the rest of Kubernetes uses. (Every other time-like field in this API is an integer
	// count of seconds -- poll.intervalSeconds, poll.timeoutSeconds -- with the unit carried in the field
	// name; this one is a declaration an author reads next to a vendor's documentation, where "30m" is
	// harder to get wrong than 1800.)
	//
	// OPTIONAL. When omitted the runtime's own default applies, which is 2m.
	//
	// NEITHER NUMBER HAS A MEASUREMENT BEHIND IT. The runtime's 2m default is documented as unmeasured,
	// and so is the 30m used in this field's examples. A number's presence in a default or an example is
	// not evidence that it is long enough for any particular vendor. Too SHORT is the dangerous
	// direction: a listing that lags past it reads as absent, and the controller acts on that. Measure
	// the vendor's lag, then choose.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	// +optional
	After *metav1.Duration `json:"after,omitempty"`
	// MatchFieldsAreImmutable is the author's assertion that every field findby matches on (the
	// identifiers) cannot change after create. It is REQUIRED and can only be true: the block exists to
	// make that assertion, and a block that says false is a contradiction rather than a configuration.
	//
	// It cannot be checked. A mutable match field stops matching an object that exists, which reads as
	// absent. If any identifier can be edited at the vendor, do not set this block.
	// +kubebuilder:validation:Enum=true
	// +required
	MatchFieldsAreImmutable bool `json:"matchFieldsAreImmutable"`
	// LookupIsComplete is the author's assertion that THIS LOOKUP WOULD FIND THE OBJECT IF IT EXISTED.
	// It is OPTIONAL, because a findby that declares pagination need not set it, and it can only be true,
	// for the same reason as matchFieldsAreImmutable: false would assert the opposite of the only thing
	// the field exists to assert.
	//
	// It stands in for pagination where the API has none to declare. An API that returns everything in
	// one call IS complete, and absent pagination already means a single page, so it has nothing more to
	// say. Generation refuses a findby with neither pagination nor this field.
	//
	// It asserts MORE than "one call returns everything": it asserts that the findby's comparison
	// matches the vendor's own equality semantics. A vendor that compares case-insensitively, queried by
	// an exact-match findby, misses an object that exists; so would any other normalisation the vendor
	// applies and the findby does not. Case-sensitivity is named as one way to violate this; it is
	// UNMEASURED, and is documented here as part of what the author asserts rather than as a known defect.
	//
	// It cannot be checked. If it is wrong, a live external resource is reported absent and its
	// finalizer released.
	// +kubebuilder:validation:Enum=true
	// +optional
	LookupIsComplete bool `json:"lookupIsComplete,omitempty"`
}

// ApiRef references a Snowplow RESTAction (templates.krateo.io/v1) that the controller resolves via
// snowplow's /call endpoint under its own authn identity.
type ApiRef struct {
	// Name of the RESTAction to resolve.
	// +required
	Name string `json:"name"`
	// Namespace of the RESTAction.
	// +required
	Namespace string `json:"namespace"`
	// Extras are static key/values merged UNDER the per-instance context (this resource's name, namespace,
	// uid and spec) that the controller passes to snowplow as request extras; the per-instance context wins
	// on conflict. Use them to parameterize the RESTAction (e.g. a fixed endpoint or api-version).
	// +optional
	Extras *apiextensionsv1.JSON `json:"extras,omitempty"`
	// NotFoundExpr (observeApiRef only) is a gojq boolean predicate evaluated against {spec, status}, where
	// status is the RESTAction's composed result. When it returns true the resource is reported as NOT
	// existing, so the controller creates it — this is what lets observeApiRef compose with createApiRef
	// (which otherwise it cannot, because a delegated observe reports existence unconditionally).
	// +optional
	NotFoundExpr *JQProgram `json:"notFoundExpr,omitempty"`
	// UpToDateExpr (observeApiRef only) is a gojq boolean predicate over {spec, status}. When it returns
	// false the resource is reported as drifted, so the controller updates it (composing with updateApiRef).
	// Absent => the resource is assumed up-to-date.
	// +optional
	UpToDateExpr *JQProgram `json:"upToDateExpr,omitempty"`
	// StatusSchema types the fields a DELEGATED observe returns, so additionalStatusFields do not all
	// default to string (issue 889).
	//
	// WHY THE GENERATOR HAS NOTHING ELSE TO GO ON. The status schema is derived from an observe
	// response: the get verb's, the findby verb's, or a dispatch resource's correlation item. A resource
	// whose observation is delegated to a RESTAction has none of those -- the RESTAction's output is not
	// described in any OAS document this generator can read -- so every entry in additionalStatusFields
	// is emitted as `type: string`. A boolean comes back as "true", an integer as "42", and a consumer
	// comparing them has to know which fields were lied about.
	//
	// A MAP OF LEAF NAME TO TYPE, matching additionalStatusFields' own flat shape rather than admitting a
	// nested JSON Schema. The delegated observe's output is a flat object by construction: it is what a
	// RESTAction's notFoundExpr and the status mapping read, both of which address leaves. A nested
	// schema would be a second schema language in this CRD for a case nobody has.
	//
	// PURELY ADDITIVE. An observeApiRef without statusSchema falls through to the three existing sources,
	// which is exactly today's behaviour -- so no existing RestDefinition's generated CRD changes shape,
	// which matters for a consumer who fingerprints theirs and treats an unattributable diff as a spoiled
	// instrument.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	// READ ONLY FROM observeApiRef. This field exists on all four ApiRefs because they share this one Go
	// type, but exactly one line reads it -- render/helper.go, from spec.resource.observeApiRef -- so a
	// statusSchema on createApiRef, updateApiRef or deleteApiRef was accepted at admission and then
	// silently ignored. Those three now REFUSE it at admission (issue 925); this one is the one that works.
	StatusSchema map[string]StatusFieldType `json:"statusSchema,omitempty"`
}

// StatusFieldType is the JSON Schema type of one delegated-observe status field.
//
// THE FOUR SCALARS, and no object or array. These are the types a status leaf can carry through the
// status mapping, and they are the same set spec_fields.go's scalarSchemaType accepts for the existence
// predicate -- deliberately the same vocabulary rather than a second one.
// +kubebuilder:validation:Enum=string;integer;number;boolean
type StatusFieldType string

// RestDefinitionSpec is the specification of a RestDefinition.
type RestDefinitionSpec struct {
	// Path to the OpenAPI specification. This value can change over time, for example if the OAS file is updated but be sure to not change the requestbody of the `create` verb.
	// +required
	// - configmap://<namespace>/<name>/<key>
	// - http(s)://<url>
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^(configmap:\/\/([a-z0-9-]+)\/([a-z0-9-]+)\/([a-zA-Z0-9._-]+)|https?:\/\/\S+)$`
	OASPath string `json:"oasPath"`
	// ServerURL overrides the base URL the document declares in `servers[0]`, for every request this
	// resource makes. It exists for a self-hosted instance of a service whose published OpenAPI document
	// names the vendor's own endpoint: GitHub Enterprise Server serves the same API as github.com, at
	// https://<host>/api/v3.
	//
	// It REPLACES servers[0] rather than adding to it, and that is a security property rather than a
	// convenience. The endpoint host policy is built from the document's servers, so on a self-hosted
	// install the vendor's public host stops being permitted at all -- a misconfigured install fails
	// closed instead of reaching the public service with the credential meant for the private one.
	//
	// Give it a WHOLE base URL, scheme included, and keep the path:
	//   https://ghe.corp.example.com/api/v3      correct
	//   https://ghe.corp.example.com:8443/api/v3 correct, port preserved
	//   ghe.corp.example.com                     REJECTED, no scheme
	//   https://ghe.corp.example.com             accepted, but on GHES every request 404s -- the
	//                                            /api/v3 prefix is part of the base URL, not the paths
	//
	// A trailing slash is tolerated. The field is deliberately NOT a host: a name containing "host"
	// invites exactly the prefix-less value on the last line, which is accepted here and fails much
	// later, at the vendor.
	//
	// It is MUTABLE, unlike resourceGroup. Correcting a self-hosted hostname is a legitimate edit, and it
	// takes effect on the next reconcile with no restart, because the RestDefinition is read before the
	// client is constructed at every entry point. It also sits OUTSIDE spec.resource on purpose:
	// resourceHash marshals spec.resource only and that hash gates CRD regeneration, so a field inside it
	// would re-apply the resource CRD on every hostname change, for a value the generated schema does not
	// depend on.
	//
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?:\/\/[^\/\s]+(\/[^\s]*)?$`
	ServerURL string `json:"serverURL,omitempty"`
	// Group: the group of the resource to manage
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="ResourceGroup is immutable, you cannot change that once the CRD has been generated"
	// +required
	ResourceGroup string `json:"resourceGroup"`
	// The resource to manage
	// +required
	Resource Resource `json:"resource"`
}

type ConfigurationField struct {
	FromOpenAPI        FromOpenAPI        `json:"fromOpenAPI"`
	FromRestDefinition FromRestDefinition `json:"fromRestDefinition"`
}

type FromOpenAPI struct {
	Name string `json:"name"`
	In   string `json:"in"` // "query", "path", "header", "cookie"
}

type FromRestDefinition struct {
	// Actions: the list of actions this configuration applies to. Use ["*"] to apply to all actions.
	// +kubebuilder:validation:MinItems=1
	// +required
	Actions []string `json:"actions"`
}

type KindApiVersion struct {
	// APIVersion: the api version of the resource
	// +optional
	APIVersion string `json:"apiVersion,omitempty"`

	// Kind: the kind of the resource
	// +optional
	Kind string `json:"kind,omitempty"`
}

// RestDefinitionStatus is the status of a RestDefinition.
type RestDefinitionStatus struct {
	rtv1.ConditionedStatus `json:",inline"`

	// OASPath: the path to the OAS Specification file.
	OASPath string `json:"oasPath"`

	// Resource: the resource to manage
	// +optional
	Resource KindApiVersion `json:"resource"`

	// Configuration: the configuration of the resource
	// +optional
	Configuration KindApiVersion `json:"configuration"`

	// Digest: the digest of the managed resources
	// +optional
	Digest string `json:"digest,omitempty"`

	// HasSecuritySchemes: whether the OAS document defines security schemes.
	// Cached here so Observe does not need to re-fetch the OAS document on every reconcile.
	// +optional
	HasSecuritySchemes *bool `json:"hasSecuritySchemes,omitempty"`

	// OASHash: a content hash of the resolved OAS document at the last successful Create/Update. Observe
	// re-hashes the referenced OAS each reconcile and treats a change as drift, so an edit to the OAS source
	// (e.g. the referenced ConfigMap) is picked up even when oasPath itself is unchanged.
	// +optional
	OASHash string `json:"oasHash,omitempty"`

	// ResourceHash: a content hash of spec.resource at the last successful Create/Update.
	//
	// The CRD is regenerated when the OAS content changes, which was sufficient while every input to
	// generation was immutable. additionalStatusFields is append-only rather than immutable (a KOG chart
	// adding a status field must be upgradable in place), and since #666 excludedSpecFields is fully mutable,
	// adding a status field must be upgradable in place), so a RestDefinition can now change in a way that
	// alters the generated schema while the OAS is byte-identical. Without this the apply would be accepted
	// and then do nothing -- the CRD keeping its old status schema, looking for all the world like it had
	// worked.
	// +optional
	ResourceHash string `json:"resourceHash,omitempty"`

	// AuthSecretDigest: a hash of the Secret names (grouped by namespace) currently referenced, across every
	// Configuration CR instance of this RestDefinition's Configuration Kind, by usernameRef/passwordRef/
	// tokenRef. Observe re-collects and re-hashes these references each reconcile and treats a change as
	// drift, so RDC's per-namespace auth-secret RBAC (see AuthSecretRBACNamespaces) is refreshed whenever a
	// Configuration instance starts, stops, or changes which Secret it authenticates with.
	// +optional
	AuthSecretDigest string `json:"authSecretDigest,omitempty"`

	// AuthSecretRBACNamespaces: the namespaces in which a namespace-scoped Role+RoleBinding currently grants
	// RDC's ServiceAccount read access to the auth Secrets collected above. Tracked so a namespace that no
	// longer has any referencing Configuration instance has its now-unneeded RBAC removed, and so RestDefinition
	// delete can tear down every namespace's RBAC without re-listing (possibly already-gone) Configuration instances.
	// +optional
	AuthSecretRBACNamespaces []string `json:"authSecretRBACNamespaces,omitempty"`

	// SecretRefRBACNamespaces: the namespaces in which a namespace-scoped Role+RoleBinding currently grants
	// RDC's ServiceAccount read access to the Secrets named by a secretRef fieldMapping resolver, collected
	// across every instance of the GENERATED Kind (not the Configuration Kind -- see AuthSecretRBACNamespaces
	// for that one).
	//
	// SEPARATE from AuthSecretRBACNamespaces, and the separation is load-bearing rather than tidiness.
	// SyncAuthSecretRBAC deletes the Role in every namespace that is in the caller's recorded set and no
	// longer in its collected set. Two callers sharing one record would each delete the other's namespaces on
	// every reconcile, and the symptom -- a credential readable one moment and Forbidden the next -- would
	// pass every unit test, because a single-caller test cannot observe the other caller. The Role NAMES are
	// distinct for the same reason (see deploy.SecretRefRoleName).
	// +optional
	SecretRefRBACNamespaces []string `json:"secretRefRBACNamespaces,omitempty"`

	// SecretRefDigest: a hash of the Secret names (grouped by namespace) currently referenced by a secretRef
	// fieldMapping resolver, across every instance of the GENERATED Kind.
	//
	// WITHOUT THIS THE GRANT IS NEVER PROVISIONED. syncSecretRefRBAC runs only from Create and Update, and
	// the generated CRD is created INSIDE Create -- so Create's own collection always sees zero instances,
	// because no CR of the kind can exist before its CRD does. Observe must therefore notice when the
	// instances change, or nothing ever reaches Update. A consumer measured exactly this on a real cluster:
	// 8 CRs across 7 namespaces, 6.5 minutes, zero Roles provisioned.
	//
	// This is #473's lesson applied to the second caller: a digest answers "did the references change", and
	// the companion existence check in Observe answers "does the Role still exist", which a digest cannot.
	// +optional
	SecretRefDigest string `json:"secretRefDigest,omitempty"`

	// GeneratorBuild: the build identity of the oasgen-provider that last generated this
	// RestDefinition's CRD -- the string stamped in at link time via -X main.Build, the same one
	// SERVICE_VERSION carries.
	//
	// Exists because none of the four hashes above covers the GENERATOR. oasHash covers the documents,
	// resourceHash covers spec.resource, digest covers the rendered managed resources and
	// authSecretDigest covers the referenced Secrets: all four describe the INPUT. Upgrading the
	// provider changes the FUNCTION applied to that input and leaves every one of them equal, so
	// Observe reported "up to date" and a release's generation fixes never reached a CRD that already
	// existed. Worse, the rendered-digest comparison DOES carry the new RDC image to the per-definition
	// Deployment -- so the runtime half of a release arrived and the generation half silently did not,
	// which is the hardest shape to notice because the upgrade visibly worked (#453).
	//
	// Empty is meaningful and self-healing: a plain `go build` stamps nothing, so an unstamped binary
	// records "" and never triggers on it, and the next stamped build sees a difference and regenerates
	// once. That is correct rather than unfortunate -- the CRD really was last generated by a build
	// that cannot be identified.
	// +optional
	GeneratorBuild string `json:"generatorBuild,omitempty"`

	// SchemaWarnings: the generation and validation warnings produced by the CURRENT render of this
	// RestDefinition, as rendered messages.
	//
	// Each entry carries its machine-readable code in brackets right after the kind prefix, for example
	// `generation error [StatusFieldNotFound] at identifiers.realm: ...` or
	// `validation error [MissingBaseAction]: ...`; an entry emitted without a code has no bracket. Key on
	// the code, not the prose: the code is the stable key for a consumer, and the wording after it may be
	// reworded between releases.
	//
	// These are deliberately non-fatal -- a RestDefinition carrying them is still Ready and still Synced,
	// because failing generation over a declaration that names a missing field would break working
	// installs. They are recorded here because the FACT is permanent while the channel that used to carry
	// it was not: they also go to a Warning Event, and the apiserver's default --event-ttl is one hour,
	// so a definition installed yesterday with broken declarations was indistinguishable from a correct
	// one through every cluster-visible channel (#462).
	//
	// REWRITTEN ON EVERY RENDER, including to empty. A fixed declaration clears this rather than leaving a
	// stale complaint, which is the property that makes it worth reading at all.
	//
	// "INCLUDING TO EMPTY" IS ABOUT THE FIELD AND NOT THE WIRE. An empty result is omitted from the
	// serialised object rather than written as `[]`, deliberately: `schemaWarnings: []` on every healthy
	// RestDefinition is noise in every `kubectl get -o yaml`.
	//
	// SO AN ABSENT FIELD MEANS EITHER "this render produced no warnings" OR "this RestDefinition has not
	// been rendered by a version that writes the field", and the two cannot be told apart from this field
	// alone. Read status.generatorBuild alongside it when that distinction matters -- for example when
	// sweeping a fleet for definitions whose declarations need fixing (#492).
	//
	// +optional
	SchemaWarnings []string `json:"schemaWarnings,omitempty"`
}

// Why the printer columns below are arranged as they are.
//
// This block is deliberately separated from the doc comment by a blank line: controller-gen folds any
// contiguous prose above a type into the CRD's published `description`, so rationale written adjacent to the
// markers ends up shipped to every consumer of the API. It belongs in the source, not in the schema.
//
// API VERSION is in the DEFAULT view rather than priority=10, because it is the one fact a reader needs from
// this object and cannot derive. The resource CRD's version comes from the OAS info.version (normalized by
// crdgen); the Configuration CRD is always v1alpha1. The two halves this object generates are therefore
// served at DIFFERENT versions, and nothing else on the cluster says which.
//
// It was priority=10 -- `-o wide` only -- so the default view was NAME/READY/AGE. Three separate parties then
// concluded the value was unpublished: a blueprint author hardcoded v1alpha1 in seven examples, a consumer
// reimplemented crdgen's normalizer in their own validator, and an issue was filed asking for a field that
// already existed. The answer was one flag away and nobody passed it.
//
// CONFIGURATION shows the other half's apiVersion -- the asymmetry that causes the confusion. Empty is
// meaningful rather than missing: no Configuration CRD is generated unless configurationFields or security
// schemes are present. It stays at priority=10 so the default view remains short.

// The helm.sh/resource-policy annotation on RestDefinition below is set here, on the TYPE, rather than
// hand-added to the chart: the chart's copy is GENERATED -- apis/generate.go ends with
// `cp ../crds/*.yaml ../../../helm/oasgen-provider-crds/templates/` -- so an annotation edited into that
// file is erased by the next `make generate`, which is exactly what the CI drift guard runs. Set here it
// is part of the generated artifact and reaches the chart and RDC's testdata copy alike.
//
// WHY HELM MUST NOT DELETE THAT CRD: deleting it reaps every RestDefinition and every CRD they generated,
// and those CRs' finalizers then DELETE REAL EXTERNAL RESOURCES at the vendor. The provider's own guard
// cannot prevent it -- deploy.go refuses to drop a generated CRD with live instances, but Helm deletes the
// parent directly and asks the controller nothing. Measured on a live cluster upgrading from the pre-split
// chart: created 22:21:23, removed by the provider chart's upgrade 22:21:24, taking four RestDefinitions
// and four generated CRDs with it (#297).
//
// Verified in Helm v3.19.0's source rather than its docs -- pkg/kube/client.go's deletion loop for
// "present in the original, absent from the target" short-circuits on
// `annotations[ResourcePolicyAnno] == KeepPolicy`. That is `==`, so the value is CASE-SENSITIVE: `keep`
// works and `KEEP` does nothing (helm#5394).
//
// Cost, deliberate: `helm uninstall` now leaves the CRD behind, and removing it is an explicit
// `kubectl delete crd restdefinitions.ogen.krateo.io`. Upgrades are unaffected; the policy short-circuits
// deletion only. For a CRD whose removal fires finalizers against live infrastructure, naming the thing
// you are deleting is the right price.
//
// THIS BLOCK IS SEPARATED FROM THE DOC COMMENT BY A BLANK LINE ON PURPOSE. controller-gen folds
// contiguous prose above a type into the CRD's `description`, so writing it as part of the doc comment
// ships all of the above into every cluster's schema and into `kubectl explain` output.

// RestDefinition is a RestDefinition type with a spec and a status.
// +kubebuilder:object:root=true
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,categories={krateo,restdefinition,core}
// +kubebuilder:printcolumn:name="READY",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="API VERSION",type="string",JSONPath=".status.resource.apiVersion"
// +kubebuilder:printcolumn:name="KIND",type="string",JSONPath=".status.resource.kind",priority=10
// +kubebuilder:printcolumn:name="CONFIGURATION",type="string",JSONPath=".status.configuration.apiVersion",priority=10
// +kubebuilder:printcolumn:name="OAS PATH",type="string",JSONPath=".status.oasPath",priority=10
type RestDefinition struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RestDefinitionSpec   `json:"spec,omitempty"`
	Status RestDefinitionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// RestDefinitionList is a list of RestDefinition objects.
type RestDefinitionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []RestDefinition `json:"items"`
}

// GetCondition of this RestDefinition.
func (mg *RestDefinition) GetCondition(ct rtv1.ConditionType) rtv1.Condition {
	return mg.Status.GetCondition(ct)
}

// SetConditions of this RestDefinition.
func (mg *RestDefinition) SetConditions(c ...rtv1.Condition) {
	mg.Status.SetConditions(c...)
}
