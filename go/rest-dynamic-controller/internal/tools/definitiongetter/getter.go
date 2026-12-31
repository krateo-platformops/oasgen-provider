package getter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/auth"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/jqmodule"
	"github.com/krateo-platformops/unstructured-runtime/pkg/pluralizer"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// ErrDefinitionNotFound is returned by Get when no matching RestDefinition exists for the resource (a
// genuine absence), as distinct from a transient failure to list/read definitions. Callers (e.g. Delete)
// use it to decide whether it is safe to proceed without the definition or must retry.
var ErrDefinitionNotFound = errors.New("no matching RestDefinition found")

// configurationVersion is the fixed API version of every oasgen-generated <Kind>Configuration CRD,
// independent of the managed resource's own (OAS info.version-derived) version — mirrors oasgen's
// resourceVersion constant (internal/controllers/restdefinition/restdefinition.go). The managed resource
// and its Configuration sibling are separate kinds in the same group that can legitimately sit at
// different versions, so the Configuration GVK must never inherit the managed resource's version.
const configurationVersion = "v1alpha1"

// Pagination defines the pagination strategy for a "findby" action.
//
// MIRRORS oasgen-provider's apis/restdefinitions/v1alpha1/types.go. These two structs are the same
// contract decoded twice, and a field present in only one is silently dropped rather than rejected --
// which is how #51 shipped half-working. Change both or neither.
// Correlation declares how ONE invocation of a dispatch verb is identified afterwards. See
// oasgen-provider's apis/restdefinitions/v1alpha1 Correlation for the design; this is its runtime mirror.
//
// The token is CR-SUPPLIED and echoed back, not extracted from the trigger response -- a response-carried
// handle is the async/operationRef case, and the canonical dispatch answers 204 with an empty body. The
// token IS the resource's identity, so observation reduces to a findby: token found => Ready and nothing
// fires; token absent => the resource does not exist => the dispatch fires, exactly once, because its own
// run is then what stops it.
type Correlation struct {
	// FromSpec is the dot-path, within the CR's spec, of the field carrying the token.
	FromSpec string `json:"fromSpec"`
	// Observe is the collection read in which the invocation becomes visible.
	Observe CorrelationObserve `json:"observe"`
	// EchoedAt is the dot-path, within ONE ITEM of that collection, at which the token comes back.
	EchoedAt string `json:"echoedAt"`
}

// CorrelationObserve is the collection read used to look up a dispatched invocation.
type CorrelationObserve struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	// ItemsPath names the property holding the collection for an envelope response; empty means infer,
	// which succeeds only when exactly one array property is present.
	ItemsPath string `json:"itemsPath,omitempty"`
	// Pagination walks the collection page by page. Absent means a single call, which is what this verb
	// did before 0.73.0 -- a correlation observe read exactly one page, so an invocation whose echo had
	// fallen past page one was reported ABSENT. On a dispatch kind not-found means dispatch again, so a
	// collection longer than a page could re-run an invocation that had already happened.
	Pagination *Pagination `json:"pagination,omitempty"`
	// Queries are static query parameters sent on every page of the correlation walk (issue 719).
	//
	// MIRRORS oasgen-provider's types.go. A field present in only one of the two is silently dropped --
	// which here would mean the CRD ACCEPTS a queries declaration the walk never sends, so a vendor that
	// needs it to paginate at all would answer in the wrong mode and the walk would see one page.
	Queries []QueryParam `json:"queries,omitempty"`
	// ResponseTransform reshapes EACH ITEM of the collection before the echoed token is looked for,
	// exactly as a findby verb's does (#145). Without it echoedAt has to address the vendor's raw item
	// shape, which cannot select one element of an array by a field value -- so a token carried in, say,
	// a custom-fields list was unreachable.
	ResponseTransform *JQProgram `json:"responseTransform,omitempty"`
}

type Pagination struct {
	// Type specifies the pagination strategy: "continuationToken", "pageNumber" or "offsetLimit".
	Type string `json:"type"`
	// Configuration for 'continuationToken' pagination. Required if type is 'continuationToken'.
	ContinuationToken *ContinuationTokenConfig `json:"continuationToken,omitempty"`
	// Configuration for 'pageNumber' pagination. Required if type is 'pageNumber'.
	PageNumber *PageNumberConfig `json:"pageNumber,omitempty"`
	// Configuration for 'offsetLimit' pagination. Required if type is 'offsetLimit'.
	OffsetLimit *OffsetLimitConfig `json:"offsetLimit,omitempty"`
}

// PageNumberConfig holds the settings for page-number pagination (?page=N&per_page=M).
type PageNumberConfig struct {
	// Request: how the page number (and optionally the page size) are sent.
	Request PageNumberRequest `json:"request"`
	// Response: how "another page exists" is recognised. A header or body signal must be declared;
	// there is no item-count fallback, and construction refuses a block without one.
	Response *PageNumberResponse `json:"response,omitempty"`
	// MaxPages bounds the walk. Exhausting it is its own outcome, never absence.
	MaxPages int `json:"maxPages"`
}

// PageNumberRequest declares how the page cursor is sent.
type PageNumberRequest struct {
	// Where the page number goes. Only "query" is supported.
	PageIn string `json:"pageIn"`
	// PagePath is the parameter name carrying the page number, e.g. "page".
	PagePath string `json:"pagePath"`
	// StartPage is the number of the first page -- 1 for most APIs, 0 for 0-based ones.
	StartPage int `json:"startPage"`
	// SizeIn / SizePath / PageSize optionally request a page size.
	SizeIn   string `json:"sizeIn,omitempty"`
	SizePath string `json:"sizePath,omitempty"`
	PageSize int    `json:"pageSize,omitempty"`
}

// PageNumberResponse declares how the last page is recognised. Exactly one mechanism.
type PageNumberResponse struct {
	// Header recognises "more pages exist" by matching a response header.
	Header *PageNumberHeaderSignal `json:"header,omitempty"`
	// Body recognises the end by comparing against a total the API reports.
	Body *PageNumberBodySignal `json:"body,omitempty"`
}

// PageNumberHeaderSignal matches a header to decide whether another page exists.
type PageNumberHeaderSignal struct {
	// Name of the header, e.g. "Link".
	Name string `json:"name"`
	// Matches is a substring whose presence means another page exists, e.g. `rel="next"`.
	Matches string `json:"matches"`
	// AbsentMeans says what an ABSENT header means: "lastPage" or "indeterminate" (the default,
	// also what an empty value means).
	AbsentMeans string `json:"absentMeans,omitempty"`
}

// AbsentMeansLastPage is the AbsentMeans value declaring that a response without the header is the
// last page of the collection.
const AbsentMeansLastPage = "lastPage"

// PageNumberBodySignal reads a total from the body and compares it against progress so far.
type PageNumberBodySignal struct {
	// TotalPagesPath is a path to the total number of pages.
	TotalPagesPath string `json:"totalPagesPath,omitempty"`
	// TotalItemsPath is a path to the total number of items. It is compared against the items actually read; request.pageSize is not needed and is never used to judge the end.
	TotalItemsPath string `json:"totalItemsPath,omitempty"`
}

// OffsetLimitConfig holds the settings for offset pagination (?offset=N&limit=M, ?$skip=N&$top=M,
// ?startAt=N&maxResults=M). It is pageNumber with a window address instead of a page ordinal.
//
// THE WINDOW ADVANCES BY THE NUMBER OF ITEMS RECEIVED, not by the declared limit, and that is the one
// place this strategy deliberately differs from the obvious reading of the vendor's own documentation.
// A server is free to clamp a requested limit -- documented maxima such as 100 are common -- and
// advancing by the REQUESTED limit after a clamped page steps straight over every item the clamp
// withheld. The collection is then reported complete having read a fraction of it, which is the silent
// miss the short-page rule was deleted for rather than repaired.
//
// The cost of advancing by what arrived is that a vendor which filters server-side AFTER windowing can
// return an empty window with items still beyond it. That case terminates early where the clamp case
// reads the wrong answer silently, and it is rare where the clamp is common.
//
// IT FOLLOWS THAT AN EMPTY PAGE CAN NEVER BE "MorePages": the advance IS the item count, so a page of
// nothing cannot move the window and a walk that treated it as continuing would request the same window
// forever. Every branch below therefore resolves an empty page one way or the other.
type OffsetLimitConfig struct {
	// Request: how the window's start (and optionally its size) are sent.
	Request OffsetLimitRequest `json:"request"`
	// Response: how the end of the collection is recognised. Exactly one of body or endsOnEmptyPage.
	Response *OffsetLimitResponse `json:"response,omitempty"`
	// MaxPages bounds the walk. Exhausting it is its own outcome, never absence.
	MaxPages int `json:"maxPages"`
}

// OffsetLimitRequest declares how the window is addressed.
type OffsetLimitRequest struct {
	// Where the offset goes. Only "query" is supported.
	OffsetIn string `json:"offsetIn"`
	// OffsetPath is the parameter name carrying the window start, e.g. "offset", "$skip", "startAt".
	OffsetPath string `json:"offsetPath"`
	// StartOffset is the offset of the first window -- 0 for most APIs, 1 for 1-based ones.
	StartOffset int `json:"startOffset"`
	// LimitIn / LimitPath / Limit optionally request a window size.
	LimitIn   string `json:"limitIn,omitempty"`
	LimitPath string `json:"limitPath,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// OffsetLimitResponse declares how the end of the collection is recognised. Exactly one mechanism.
//
// There is no header signal here, unlike pageNumber. A next-link header addresses the next page for
// you, and an API that returns one is describing a cursor rather than a window -- continuationToken is
// the strategy for that, and offering both would invite a declaration that walks by offset while
// reading an end signal belonging to a different traversal.
type OffsetLimitResponse struct {
	// Body recognises the end by comparing a reported total against the items actually read.
	Body *OffsetLimitBodySignal `json:"body,omitempty"`
	// EndsOnEmptyPage declares that a window returning zero items is the end of the collection.
	//
	// It exists because a measured endpoint has no total, no hasMore, no next link and no token header,
	// confirmed with a positive control against a sibling endpoint that does carry one: requiring a body
	// signal would strand it. It is a DECLARATION rather than a default because it is an assumption about
	// the vendor -- sound against a limit clamp, which returns fewer items but never zero while items
	// remain, and unsound against a vendor that caps the offset window, where an empty page past the cap
	// with items still beyond it reads as the end.
	EndsOnEmptyPage bool `json:"endsOnEmptyPage,omitempty"`
}

// OffsetLimitBodySignal reads a total from the body and compares it against progress so far.
type OffsetLimitBodySignal struct {
	// TotalItemsPath is a path to the total number of items in the collection. It is compared against
	// the items actually read. There is no totalPagesPath counterpart: a window has no page ordinal, so
	// a page count cannot be turned into an offset without assuming the very page size a clamp breaks.
	TotalItemsPath string `json:"totalItemsPath"`
}

// ContinuationTokenConfig holds the specific settings for token-based pagination.
type ContinuationTokenConfig struct {
	// Request: defines how to include the pagination token in the API request.
	Request ContinuationTokenRequest `json:"request"`
	// Response: defines how to extract the pagination token from the API response.
	Response ContinuationTokenResponse `json:"response"`
	// MaxPages bounds the walk. Exhausting it is its own outcome, never absence.
	MaxPages int `json:"maxPages"`
}

// ContinuationTokenRequest defines how to include the pagination token in the API request.
type ContinuationTokenRequest struct {
	// Where the token is located: "query", "header" or "body". Currently, only "query" is supported.
	TokenIn string `json:"tokenIn"`
	// The path or name of the query parameter, header, or body field.
	// For query parameters and headers, this is simply the name.
	// For body fields, this should be a JSON path.
	TokenPath string `json:"tokenPath"`
}

// ContinuationTokenResponse defines how to extract the pagination token from the API response.
type ContinuationTokenResponse struct {
	// Where the token is located: "header" or "body". BOTH are supported -- the body branch was a
	// `// Not implemented yet` stub that fell through to "no token", silently ending the walk after
	// page one, and #119 implemented it through the shared ResponseValue primitive. This comment said
	// "only header is supported" for longer than that was true.
	TokenIn string `json:"tokenIn"`
	// The path or name of the header or body field.
	// For headers, this is simply the name.
	// For body fields, this should be a JSON path.
	TokenPath string `json:"tokenPath"`
	// HasMorePath names a BODY field whose boolean says whether another page exists. Optional;
	// absent means the end signal is token ABSENCE. When declared it is authoritative.
	HasMorePath string `json:"hasMorePath,omitempty"`
}

// OffsetConfig is a placeholder for future offset pagination settings.
//type OffsetConfig struct{}

// RequestFieldMappingItem defines a single mapping from a path parameter, query parameter or body field
// to a field in the Custom Resource.
type RequestFieldMappingItem struct {
	// InPath defines the name of the path parameter to be mapped.
	// Only one of 'inPath', 'inQuery' or 'inBody' can be set.
	InPath string `json:"inPath,omitempty"`
	// InQuery defines the name of the query parameter to be mapped.
	// Only one of 'inPath', 'inQuery' or 'inBody' can be set.
	InQuery string `json:"inQuery,omitempty"`
	// InBody defines the name of the body parameter to be mapped.
	// Only one of 'inPath', 'inQuery' or 'inBody' can be set.
	InBody string `json:"inBody,omitempty"`
	// InCustomResource defines the JSONPath to the field within the Custom Resource that holds the value.
	// For example: 'spec.name' or 'status.metadata.id'.
	InCustomResource string `json:"inCustomResource"`
}

// FieldMappingItem is the runtime mirror of the RestDefinition FieldMappingItem (unified request/response
// mapping). Exactly one API-side anchor is set: inPath/inQuery/inBody select a request parameter,
// inResponse selects a response body field to be normalized into the CR-domain shape.
//
// Every path here is parsed by internal/tools/pathparsing, so besides dot and quoted-bracket notation it
// also addresses array elements — by position ("credentials[0].value") or, shape-independently, by content
// with a predicate ("credentials[?type=password].value").
type FieldMappingItem struct {
	InPath           string        `json:"inPath,omitempty"`
	InQuery          string        `json:"inQuery,omitempty"`
	InBody           string        `json:"inBody,omitempty"`
	InResponse       string        `json:"inResponse,omitempty"`
	InCustomResource string        `json:"inCustomResource,omitempty"`
	ValueMapping     *ValueMapping `json:"valueMapping,omitempty"`
	// Resolver, when set, sources the field's value from something other than a literal read of
	// InCustomResource. Valid only on request-direction entries (inPath/inQuery/inBody set). Applied
	// BEFORE ValueMapping (a resolved value may still be alias/jq-transformed afterward).
	Resolver *FieldResolver `json:"resolver,omitempty"`
	// DefaultIfAbsent (response entries only) is the JSON value injected at the CR-domain destination when
	// the API omits the inResponse source field entirely.
	DefaultIfAbsent json.RawMessage `json:"defaultIfAbsent,omitempty"`
}

// FieldResolver is the runtime mirror of the RestDefinition FieldResolver (issue #31). secretRef is the
// only kind; an apiLookup kind shipped in 0.12.0 and was removed in 0.15.0 (see oasgen's types.go).
type FieldResolver struct {
	Type      string             `json:"type"`
	SecretRef *SecretRefResolver `json:"secretRef,omitempty"`
	// DependentLookup names the pre-call read whose result is substituted for this field (used when Type
	// is "dependentLookup"). The lookup itself is declared once, in Resource.DependentLookups.
	DependentLookup *DependentLookupRef `json:"dependentLookup,omitempty"`
	// When, if set, makes the whole mapping conditional on the CR carrying a field. Without it a resolver
	// is unconditional, which is every definition's behaviour before this field existed.
	//
	// MUST BE READ HERE OR THE GUARD IS INERT. The CRD accepting `when` and this struct ignoring it would
	// give a definition that validates, shows the field on `kubectl get`, and silently resolves the mapping
	// anyway -- worse than not having the field, because the failure would no longer match the definition.
	When *ResolverWhen `json:"when,omitempty"`
}

// ResolverWhen makes a resolver conditional on the shape of the CR. Separate from LookupWhen, which guards
// a dependentLookup against running unnecessarily: that one asks "has the author already supplied this",
// this one asks "does this mapping apply at all".
type ResolverWhen struct {
	// CustomResourceFieldPresent resolves the mapping only when this path resolves to a non-null value.
	// Absent or explicitly null means the mapping is skipped entirely.
	CustomResourceFieldPresent string `json:"customResourceFieldPresent"`
}

// DependentLookupRef names the lookup a resolver substitutes from, with an optional guard.
type DependentLookupRef struct {
	// Name is the Resource.DependentLookups entry to substitute from.
	Name string `json:"name"`
	// When, if set, skips the lookup when the value is already available on the CR, so an explicitly
	// supplied value wins and costs no API calls.
	When *LookupWhen `json:"when,omitempty"`
}

// LookupWhen guards a lookup against running unnecessarily.
type LookupWhen struct {
	// CustomResourceFieldAbsent runs the lookup only when this JSONPath is absent or null on the CR.
	CustomResourceFieldAbsent string `json:"customResourceFieldAbsent"`
}

// DependentLookup is a named pre-call read against any endpoint in the document, whose selected value a
// FieldResolver substitutes into the outgoing request.
//
// Exactly one of Select or Match is set, enforced at admission. Select reads a value out of a
// single-object response; Match finds one item in a list response and takes a field off it.
type DependentLookup struct {
	Name string `json:"name"`
	// Method and Path identify the operation, which must exist in the document under that method exactly
	// as a verb's does -- parameters are resolved against the document.
	Method string `json:"method"`
	Path   string `json:"path"`
	// OASPath, when set, is the document THIS LOOKUP runs against, overriding the definition-level
	// spec.oasPath, exactly as a verb's does.
	OASPath string `json:"oasPath,omitempty"`
	// Parameters binds the lookup's own path and query parameters, from the CR or from an earlier lookup.
	Parameters []LookupParameter `json:"parameters,omitempty"`
	// Select is a jq program over the response body yielding the value to substitute.
	Select string `json:"select,omitempty"`
	// Match finds exactly one item in a list response and takes a field off it.
	Match *LookupMatch `json:"match,omitempty"`
}

// LookupParameter binds one of a lookup's own parameters. The value comes either from the CR or from an
// EARLIER lookup's result, never both; "earlier" is enforced at admission, which is what makes a cycle
// unrepresentable rather than something this code has to detect.
type LookupParameter struct {
	InPath           string        `json:"inPath,omitempty"`
	InQuery          string        `json:"inQuery,omitempty"`
	InCustomResource string        `json:"inCustomResource,omitempty"`
	FromLookup       string        `json:"fromLookup,omitempty"`
	ValueMapping     *ValueMapping `json:"valueMapping,omitempty"`
}

// LookupMatch finds exactly one item in a list response and takes a field off it.
//
// There is deliberately no "take the first match" option. The removed apiLookup resolver scoped its list
// server-side and then took items[0]; against Keycloak, whose /authentication/flows ignores ?alias= and
// returns every flow, that bound the WRONG id while reporting success. An ambiguous match is an error.
type LookupMatch struct {
	// ItemsAt is a jq program yielding the array to search; "." for a bare-array response.
	ItemsAt string `json:"itemsAt,omitempty"`
	// WhereField is the field on each item compared against the CR value.
	WhereField string `json:"whereField"`
	// EqualsFromCustomResource is a JSONPath into the CR yielding the value to match.
	EqualsFromCustomResource string `json:"equalsFromCustomResource"`
	// SelectField is the field taken off the matched item.
	SelectField string `json:"selectField"`
	// OnMissing is "requeue" (default) or "error": a referent that does not exist yet is the expected
	// case, not a misconfiguration.
	OnMissing string `json:"onMissing,omitempty"`
}

// SecretRefResolver substitutes a Kubernetes Secret's value for the field. There is no namespace field:
// the Secret is always read from the Custom Resource instance's own namespace.
type SecretRefResolver struct {
	// NameFromCustomResource is a JSONPath into the Custom Resource yielding the Secret's name.
	NameFromCustomResource string `json:"nameFromCustomResource"`
	// KeyFromCustomResource is a JSONPath into the Custom Resource yielding the key within the Secret's data.
	KeyFromCustomResource string `json:"keyFromCustomResource"`
}

// ValueMapping is the runtime mirror of a value transform. BOTH tiers now apply in BOTH directions:
// 'alias' always did; 'jq' gained the request direction in #117, which removed the one part of the request
// surface with no transformation hook -- path and query parameters -- and with it the plugins that existed
// to do string surgery on them.
//
// A request-direction jq entry that cannot be honoured (does not compile, fails, or returns a value with
// no URL form) now sets RequestConfiguration.BuildErr and the call is refused. It used to be skipped, which
// meant the field was simply absent: a URL that still parses, a 404, and a reconciler that creates on 404.
//
// Inline and ref: are equivalent here: resolveJQRefs materializes Ref into Inline before anything executes.
// See the fieldmapping package doc for the full matrix. Note that requestTransform IS run -- from
// Create/Update/Delete in restResources.go, after the body is assembled -- for those three verbs only;
// declaring one on get or findby does nothing, since those send no body.
type ValueMapping struct {
	Type    string       `json:"type"`
	Aliases []ValueAlias `json:"aliases,omitempty"`
	JQ      *JQProgram   `json:"jq,omitempty"`
}

// ValueAlias is a single bidirectional CR<->API value pair.
type ValueAlias struct {
	CustomResourceValue string `json:"customResourceValue"`
	APIValue            string `json:"apiValue"`
}

// JQProgram mirrors a gojq program supplied inline or as a module reference.
type JQProgram struct {
	Inline     string `json:"inline,omitempty"`
	Ref        string `json:"ref,omitempty"`
	Entrypoint string `json:"entrypoint,omitempty"`
}

// ConflictNotCreatedMatcher mirrors the API type of the same name.
type ConflictNotCreatedMatcher struct {
	Path   string   `json:"path"`
	Equals []string `json:"equals"`
}

type VerbsDescription struct {
	// Name of the action to perform when this api is called
	Action string `json:"action"`
	// Method: the http method to use [GET, POST, PUT, DELETE, PATCH]
	Method string `json:"method"`
	// Path: the path to the api
	Path string `json:"path"`
	// OASPath, when set, is the OAS document THIS VERB is executed against, overriding the
	// definition-level spec.oasPath. It exists because one resource's lifecycle can span two documents --
	// Aruba CloudServer reads from compute-provider 1.0 and creates against 1.1 -- and the generator has
	// resolved per verb since 0.25.0.
	//
	// This field was absent from the RDC side entirely until #220: the generator built a correct CRD from
	// the second document and the controller then executed every verb against the first, so the verb that
	// needed the second document failed with "operation not found" and the feature worked at no released
	// version.
	OASPath string `json:"oasPath,omitempty"`
	// RequestFieldMapping provides explicit mapping from API parameters (path, query, or body)
	// to fields in the Custom Resource. Deprecated: mirrored for backward compatibility; prefer FieldMapping.
	//
	// PRECEDENCE, because "prefer FieldMapping" leaves it open and a consumer inferred it backwards.
	// BuildCallConfig applies this field FIRST and FieldMapping SECOND, and both write directly with no
	// existence check -- the "avoid overwriting existing values" guard is on step 3's by-name
	// auto-populate only. So where a verb declares BOTH for the same parameter with different sources,
	// the CURRENT field wins and this one is overwritten.
	//
	// Pinned by TestTheCurrentMappingFieldWinsOnConflict, whose two sources resolve to distinguishable
	// values so the arm cannot pass whichever field won. And
	// TestTheTwoMappingFieldsProduceTheSameRequest pins that the same declaration on either field
	// produces an identical request across Parameters, Query, Headers, Cookies and Body -- which is what
	// a consumer needs before migrating verbs off this field, since doing so edits spec.resource and
	// regenerates every generated CRD.
	RequestFieldMapping []RequestFieldMappingItem `json:"requestFieldMapping,omitempty"`
	// FieldMapping is the unified request/response field mapping (see FieldMappingItem). Response-direction
	// entries (inResponse) are applied to the observed body before status population and drift comparison.
	FieldMapping []FieldMappingItem `json:"fieldMapping,omitempty"`
	// RequestTransform / ResponseTransform are whole-document jq programs, both applied by the jq engine:
	// ResponseTransform in fieldmapping.NormalizeResponseBody, RequestTransform in
	// fieldmapping.ApplyRequestTransform (Create/Update/Delete, after the body is assembled).
	RequestTransform  *JQProgram `json:"requestTransform,omitempty"`
	ResponseTransform *JQProgram `json:"responseTransform,omitempty"`
	// IdentifiersMatchPolicy defines how to match identifiers for the 'findby' action. To be set only for 'findby' actions.
	// If not set, defaults to 'OR'.
	// Possible values are 'AND' or 'OR'.
	// - 'AND': all identifiers must match.
	// - 'OR': at least one identifier must match (the default behavior).
	IdentifiersMatchPolicy string `json:"identifiersMatchPolicy,omitempty"`
	// IdentifierComparison is how findby compares identifiers: "exact" (default) or "caseFold".
	IdentifierComparison string `json:"identifierComparison,omitempty"`
	// Pagination defines the pagination strategy for 'findby' actions. To be set only for 'findby' actions.
	// If not set, no pagination will be used.
	Pagination *Pagination `json:"pagination,omitempty"`
	// Correlation is set only on a 'dispatch' verb and is what makes one observable (#199).
	//
	// MIRRORS oasgen-provider's types.go, and the mirror is load-bearing in both directions: the generator
	// reads it to build the status schema from an item of the collection, this side reads it to find the
	// invocation in that collection's DATA. A field present on only one side is silently dropped rather
	// than rejected, and dropping this one means the controller cannot tell a dispatched run from an
	// absent one -- so it would POST again on every reconcile.
	Correlation *Correlation `json:"correlation,omitempty"`
	// ItemsPath names the property holding the collection for an ENVELOPE findby response, e.g. ".values".
	//
	// MIRRORS oasgen-provider's types.go. The generator uses it to find the item SCHEMA; this side uses it
	// to find the item DATA. A field present in only one of the two is silently dropped rather than
	// rejected, and here that would mean the CRD describes one list while the controller searches another.
	ItemsPath string `json:"itemsPath,omitempty"`
	// SuccessCodes lists additional HTTP status codes treated as success for this verb, merged with the
	// OAS-declared 2xx codes.
	SuccessCodes []int `json:"successCodes,omitempty"`
	// Headers are static HTTP headers injected on every request for this verb.
	Headers []HeaderItem `json:"headers,omitempty"`
	// Queries are static query parameters injected on every request for this verb.
	Queries []QueryParam `json:"queries,omitempty"`
	// TolerateCodes are HTTP status codes treated as a successful empty response for this verb.
	TolerateCodes []int `json:"tolerateCodes,omitempty"`
	// NotFoundCodes are status codes remapped to a not-found result for this verb.
	NotFoundCodes []int `json:"notFoundCodes,omitempty"`
	// NotFoundBody is a gojq boolean predicate against the successful observe-response; when it returns true
	// the external resource is treated as not existing (body-based counterpart of NotFoundCodes). Its input
	// is the RAW body: for get, the whole GET body (e.g. .items|length==0); for findby, the single matched
	// item (a no-match already yields not-found), e.g. a tombstone .status == "deleted".
	NotFoundBody *JQProgram `json:"notFoundBody,omitempty"`
	// AbsenceNotObservable, on a delete verb only, states that the vendor cannot show a deleted object as gone
	// (its get answers 2xx either way), so the deletion check treats the object as unverifiable and the
	// delete result governs (issue 1370). Refused by the CRD on any other verb, and on a kind that declares
	// an absence signal.
	AbsenceNotObservable bool `json:"absenceNotObservable,omitempty"`
	// ConflictNotCreated lists exact-equality tests against a 409 response body that mean "nothing was
	// created" (issue 1013). Consulted only on a 409 answered to create or dispatch; nil is today's
	// behaviour.
	//
	// MIRRORS the API type. This is the copy that matters: the controller decodes THIS struct with one
	// lenient json.Unmarshal, so a field present only on the API type parses, validates, appears in the
	// CRD and does nothing -- with no test failing. TestConflictNotCreatedSurvivesTheMirror decodes a
	// real RestDefinition through Get to hold that line.
	ConflictNotCreated []ConflictNotCreatedMatcher `json:"conflictNotCreated,omitempty"`
	// ConflictNotCreatedBody is a gojq boolean predicate against a 409 response body that, when true,
	// means "nothing was created" (issue 1317): the pattern-capable counterpart of ConflictNotCreated, for
	// a fault encoded as JSON inside a string or a message that embeds an identifier. Consulted only on a
	// 409 answered to create or dispatch; nil is today's behaviour. MIRRORS the API type for the same
	// reason as ConflictNotCreated; TestConflictNotCreatedSurvivesTheMirror holds it too.
	ConflictNotCreatedBody *JQProgram `json:"conflictNotCreatedBody,omitempty"`
	// Async declares long-running-operation handling for this mutating verb.
	Async *AsyncConfig `json:"async,omitempty"`
	// OmitUnchanged mirrors the oasgen RestDefinition field of the same name (issue 1314): top-level spec
	// fields this verb leaves out of the update body when the last completed Observe found the vendor
	// holding the same value AND the author has not edited them since the last applied spec.
	//
	// MIRRORED HERE BECAUSE A FIELD MISSING FROM THIS STRUCT IS A FEATURE THAT SHIPS AND DOES NOTHING.
	// OASPath above records the precedent: it was absent from the RDC side until #220, so the generator
	// built a correct CRD and the controller ignored it, and the feature "worked at no released version".
	// TestOmitUnchangedSurvivesTheRoundTripToTheController is the guard against repeating that.
	//
	// Anything unknown means the field is SENT: no baseline, a field the vendor does not return, or no
	// completed Observe. Read the full contract on the oasgen field; the rules are stated once there.
	OmitUnchanged []string `json:"omitUnchanged,omitempty"`
	// PartialFields names top-level spec fields this verb's body carries as a PARTIAL VIEW of what the
	// vendor holds there (issue 400). Before the request the controller reads the resource and overlays
	// the CR's keys onto the current value, so keys the CR does not model survive instead of being
	// deleted by the replay.
	//
	// MIRRORS oasgen-provider's types.go, and the ItemsPath note above applies with teeth: a field
	// present in only one of the two is silently dropped, and here that would mean the CRD ACCEPTS a
	// partialFields declaration that the controller never acts on -- an author told their data is
	// protected while every update still deletes it. That failure is quieter than having no field at all.
	PartialFields []string `json:"partialFields,omitempty"`
}

// HeaderItem is a single static HTTP header injected on every request for a verb.
type HeaderItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// QueryParam is a single static query parameter injected on every request for a verb.
type QueryParam struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// AsyncConfig is the runtime mirror of the RestDefinition async/LRO configuration.
type AsyncConfig struct {
	// Mode is "blocking" (default, Model A: poll to completion inline) or "requeue" (Model B: fire, record
	// the handle, and poll once per reconcile until terminal). requeue applies to create/update; delete
	// always polls inline. See the oasgen CRD field for details.
	Mode         string       `json:"mode,omitempty"`
	OperationRef OperationRef `json:"operationRef"`
	Poll         PollConfig   `json:"poll"`
	PostGet      bool         `json:"postGet,omitempty"`
}

// OperationRef mirrors how to extract the async operation handle from the trigger response.
type OperationRef struct {
	In   string     `json:"in"`
	Path string     `json:"path"`
	JQ   *JQProgram `json:"jq,omitempty"`
}

// PollConfig mirrors the polling endpoint and its terminal semantics.
type PollConfig struct {
	Method string `json:"method,omitempty"`
	Path   string `json:"path"`
	// HandleParam is the NAME of the path parameter in Path that receives the extracted async operation
	// handle. Defaults to "operationId" when empty, which is what every RestDefinition written before this
	// field existed relies on. It has nothing to do with the OAS `operationId` keyword — that identifies an
	// operation definition; this names a path parameter.
	HandleParam     string   `json:"handleParam,omitempty"`
	StatusPath      string   `json:"statusPath"`
	SuccessValues   []string `json:"successValues"`
	FailureValues   []string `json:"failureValues,omitempty"`
	IntervalSeconds int      `json:"intervalSeconds,omitempty"`
	MaxAttempts     int      `json:"maxAttempts,omitempty"`
	TimeoutSeconds  int      `json:"timeoutSeconds,omitempty"`
}

type Resource struct {
	// Name: the name of the resource to manage
	Kind string `json:"kind"`
	// Identifiers: the list of fields to use as identifiers
	Identifiers []string `json:"identifiers"`
	// AdditionalStatusFields: the list of additional status fields to use
	AdditionalStatusFields []string `json:"additionalStatusFields"`
	// RequirePresentFields are spec paths whose ABSENCE from the observed object is drift (issue 886).
	//
	// Opt-in per kind. The absent-key default is right for most of them -- a vendor legitimately may
	// not echo a field the request sent -- so this names the paths where absence is a real difference.
	//
	// NOT for state the vendor returns under a DIFFERENT path: declaring that here never converges,
	// because the vendor will never have it where the comparison looks. Use a responseTransform, an
	// inResponse fieldMapping, or compareScope for that.
	RequirePresentFields []string `json:"requirePresentFields,omitempty"`
	// CompareScope selects which fields the drift comparison considers: "" / "fullSpec" compares every spec
	// field against the observed response; "identifiersAndStatus" compares ONLY identifiers +
	// additionalStatusFields. Mirrors the oasgen CRD field.
	CompareScope string `json:"compareScope,omitempty"`
	// PruneUpdateBody switches the update-body prune (issue 960) on or off for this kind. Mirrors the oasgen
	// CRD field. ABSENT MEANS TRUE: it is a pointer so absent and false differ, and the CRD carries no
	// `default:` (an apiserver-materialised default would be visible to CEL and permanently satisfy has()).
	// Read it ONLY through PruneUpdateBodyEnabled.
	PruneUpdateBody *bool `json:"pruneUpdateBody,omitempty"`
	// ConfigurationFields: the list of fields to use as configuration fields
	ConfigurationFields []ConfigurationField `json:"configurationFields,omitempty"`
	// VerbsDescription: the list of verbs to use on this resource
	VerbsDescription []VerbsDescription `json:"verbsDescription"`
	// DependentLookups are the resource's named pre-call reads, referenced by a FieldResolver of type
	// "dependentLookup". Resolution is in declaration order, and a lookup may only read an earlier one.
	DependentLookups []DependentLookup `json:"dependentLookups,omitempty"`
	// ObserveApiRef, when set, delegates observe to a Snowplow RESTAction (invoked via snowplow /call)
	// whose composed .status is projected into this resource's status. Mirrors the oasgen CRD field.
	ObserveApiRef *ApiRef `json:"observeApiRef,omitempty"`
	// CreateApiRef / DeleteApiRef / UpdateApiRef, when set, delegate create / delete / update to a Snowplow
	// RESTAction (an idempotent multi-call sequence) invoked via snowplow /call. Mirrors the oasgen CRD fields.
	CreateApiRef *ApiRef `json:"createApiRef,omitempty"`
	DeleteApiRef *ApiRef `json:"deleteApiRef,omitempty"`
	UpdateApiRef *ApiRef `json:"updateApiRef,omitempty"`
	// AbsenceIsAuthoritative, when set, is the author's assertion that a SUCCESSFUL findby which matches
	// nothing is proof the external resource does not exist (issue 987). Mirrors the oasgen CRD field, which
	// refuses it at generation unless the findby paginates and matches by ALL identifiers. Absent by
	// default, and absent keeps Exists returning an error for a findby no-match.
	AbsenceIsAuthoritative *AbsenceIsAuthoritative `json:"absenceIsAuthoritative,omitempty"`
}

// PruneUpdateBodyEnabled reports whether the update-body prune runs. Absent is true (issue 972).
func (r Resource) PruneUpdateBodyEnabled() bool {
	return r.PruneUpdateBody == nil || *r.PruneUpdateBody
}

// AbsenceIsAuthoritative mirrors the oasgen block of the same name. MatchFieldsAreImmutable is carried so
// the type round-trips the CRD; it is the author's assertion and nothing here can check it.
type AbsenceIsAuthoritative struct {
	// After is how old a create must be before the runtime believes a findby no-match. A metav1.Duration so
	// it reads the same string form ("30m") the CRD carries.
	After                   *metav1.Duration `json:"after,omitempty"`
	MatchFieldsAreImmutable bool             `json:"matchFieldsAreImmutable,omitempty"`
}

// GracePeriod is the value for the runtime's ExternalCreateRecoveryGracePeriod: the declared After, or ZERO
// when there is no block or no After. Zero is not a number chosen here -- the runtime reads zero as "use
// your own default" (2m) -- so an unset After must never become a guessed duration.
func (a *AbsenceIsAuthoritative) GracePeriod() time.Duration {
	if a == nil || a.After == nil {
		return 0
	}
	return a.After.Duration
}

// ApiRef references a Snowplow RESTAction resolved via snowplow's /call endpoint.
type ApiRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Extras are static key/values merged under the per-instance context passed to snowplow as request extras.
	Extras map[string]interface{} `json:"extras,omitempty"`
	// NotFoundExpr / UpToDateExpr (observeApiRef only) are gojq boolean predicates over {spec, status} - where
	// status is the RESTAction's composed result - that let a delegated observe report non-existence
	// (NotFoundExpr true => create) and drift (UpToDateExpr false => update), composing with create/update.
	NotFoundExpr *JQProgram `json:"notFoundExpr,omitempty"`
	UpToDateExpr *JQProgram `json:"upToDateExpr,omitempty"`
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
	Action string `json:"action"`
}

type Info struct {
	// URL of the OAS 3.0 JSON file that is being requested.
	URL string `json:"url"`

	// ServerURL, when set, is spec.serverURL: the base URL that REPLACES the document's servers[0] for
	// every request this resource makes (#374). Empty means the document's own servers[0] stands.
	//
	// It travels on Info rather than being read where the client is built because the RestDefinition is
	// listed live on every Get here, before the client is constructed -- which is also why a value edit
	// takes effect on the next reconcile with no restart.
	ServerURL string `json:"serverURL,omitempty"`

	// The resource to manage
	Resource Resource `json:"resources,omitempty"`

	// The spec of the configuration resource
	ConfigurationSpec map[string]interface{}

	// SetAuth function, when called, sets the authentication for the request.
	SetAuth func(req *http.Request)
}

type Getter interface {
	Get(un *unstructured.Unstructured) (*Info, error)
}

func Dynamic(cfg *rest.Config, pluralizer pluralizer.PluralizerInterface) (Getter, error) {
	if cfg == nil {
		return nil, fmt.Errorf("rest config is nil")
	}

	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}

	return &dynamicGetter{
		pluralizer:    pluralizer,
		dynamicClient: dyn,
		jqResolver:    jqmodule.New(dyn, nil),
	}, nil
}

var _ Getter = (*dynamicGetter)(nil)

type dynamicGetter struct {
	dynamicClient dynamic.Interface
	pluralizer    pluralizer.PluralizerInterface
	// jqResolver materializes JQProgram.Ref (configmap:// / http(s):// jq modules) into JQProgram.Inline at
	// load time, so downstream jq consumers only ever see inline source.
	jqResolver *jqmodule.Resolver
}

// Get retrieves the related RestDefinition for the given unstructured object.
// The information is extracted from the RestDefinition and returned as an Info struct.
//
// On an error the Info is nil, EXCEPT when the RestDefinition was found and decoded and a later,
// credential-bearing step failed: then the Info carries the static Resource and the error is still
// non-nil. See the comment at the return.
func (g *dynamicGetter) Get(un *unstructured.Unstructured) (*Info, error) {
	gvr, err := g.pluralizer.GVKtoGVR(un.GroupVersionKind())
	if err != nil {
		return nil, fmt.Errorf("getting GVR for '%v' in namespace: %s", un.GetKind(), un.GetNamespace())
	}

	// THE OWNING DEFINITION, NOT THE FIRST MATCH (issue 1380). owner.go carries the measurement, and the
	// reason the endpoint host policy cannot stand in for this check.
	item, err := g.chooseDefinition(context.Background(), gvr, func(it *unstructured.Unstructured) bool {
		kind, _, _ := unstructured.NestedString(it.Object, "spec", "resource", "kind")
		group, _, _ := unstructured.NestedString(it.Object, "spec", "resourceGroup")
		return kind == un.GetKind() && group == gvr.Group
	})
	if err != nil {
		return nil, err
	}
	{
		res, ok, err := unstructured.NestedFieldNoCopy(item.Object, "spec", "resource")
		if !ok {
			return nil, fmt.Errorf("missing spec.resource in definition for '%v' in namespace: %s", gvr, un.GetNamespace())
		}
		if err != nil {
			return nil, err
		}

		group, ok, err := unstructured.NestedString(item.Object, "spec", "resourceGroup")
		if !ok {
			return nil, fmt.Errorf("missing spec.resourceGroup in definition for '%v' in namespace: %s", gvr, un.GetNamespace())
		}
		if err != nil {
			return nil, err
		}

		// Resolution matches on KIND and GROUP, never on the version. That is deliberate and it is also
		// the most misleading code in this module, so read the next paragraph before concluding anything
		// about krateo.io/oas-version from it.
		//
		// Someone asking "is the chart's 1.36 floor really load-bearing, or can we lower it?" lands here,
		// sees a definition resolved without any reference to the version label, and reasonably concludes
		// the label is optional. It is not. The selector is applied one layer above, on the controller's
		// ListWatcher (rest-dynamic-controller main.go, the WithListWatcher block), as exact equality on
		// krateo.io/oas-version. An instance carrying no label is never delivered to the controller at
		// all, so this function never runs for it.
		//
		// In other words: this tolerates version SKEW between an instance and its definition. It does not
		// tolerate label ABSENCE, and it cannot, because it sits downstream of the filter that drops
		// those instances. The evidence that argues against the floor is here; the thing that makes the
		// floor necessary is above it.
		//
		// composition-dynamic-controller has the same shape with a different fallback -- see the tier-3
		// note in core-provider's archive/getter.go.
		kind, ok, err := unstructured.NestedString(item.Object, "spec", "resource", "kind")
		if !ok {
			return nil, fmt.Errorf("missing kind in definition for '%v' in namespace: %s", gvr, un.GetNamespace())
		}
		if err != nil {
			return nil, err
		}
		// UNREACHABLE BY CONSTRUCTION, kept as an assertion rather than deleted. chooseDefinition's
		// predicate already required this match -- but the predicate and this body now live in different
		// functions, so the invariant crossing that boundary is worth stating. (It was a loop control
		// statement when this body iterated over every definition.)
		if kind != un.GetKind() {
			return nil, fmt.Errorf("resolved RestDefinition %s/%s declares kind %q, not %q",
				item.GetNamespace(), item.GetName(), kind, un.GetKind())
		}

		oasPath, ok, err := unstructured.NestedString(item.Object, "spec", "oasPath")
		if !ok {
			return nil, fmt.Errorf("missing spec.oasPath in definition for '%v' in namespace: %s", gvr, un.GetNamespace())
		}
		if err != nil {
			return nil, err
		}

		// spec.serverURL is OPTIONAL, so an absent field is not an error -- but a field that is PRESENT
		// and not a string is, and the two must not collapse into each other. Treating a malformed value
		// as absent would send every request to the vendor's public endpoint while the RestDefinition
		// visibly names a private one, which is the exact failure spec.serverURL exists to prevent and
		// the hardest kind to notice: the CR says one thing and the traffic does another.
		serverURL, _, err := unstructured.NestedString(item.Object, "spec", "serverURL")
		if err != nil {
			return nil, fmt.Errorf("reading spec.serverURL in definition for '%v' in namespace %s: %w",
				gvr, un.GetNamespace(), err)
		}

		if group == gvr.Group {
			// Convert the map to JSON
			jsonData, err := json.Marshal(res)
			if err != nil {
				return nil, err
			}
			// Convert the JSON to a struct
			var resource Resource
			err = json.Unmarshal(jsonData, &resource)
			if err != nil {
				return nil, err
			}

			info := &Info{
				URL:       oasPath,
				ServerURL: serverURL,
				Resource:  resource,
			}

			//log.Printf("Found definition for '%v' in namespace: %s", gvr, un.GetNamespace())
			// print info as json for debugging
			//infoJson, _ := json.MarshalIndent(info, "", "  ")
			//log.Printf("Definition info: %s", string(infoJson))

			// FROM HERE ON, A FAILURE RETURNS THE INFO IT HAS, alongside the error. Everything above is the
			// RestDefinition's static spec and needs no credential; everything below reads the
			// Configuration, its Secrets and jq modules, any of which can be unreadable (RBAC, a missing
			// Secret). A caller must still treat a non-nil error as a failure and may not USE the info as
			// if it were complete (SetAuth, ConfigurationSpec and jq refs may be unset). The one reader of
			// the partial value is Exists, which needs only Resource, to learn that a kind can never have
			// its existence read (issue 1019) without the credential that failed.
			err = g.processConfigurationRef(un, info)
			if err != nil {
				return info, err
			}

			if err := g.resolveJQRefs(context.Background(), info, item.GetNamespace()); err != nil {
				return info, err
			}

			return info, nil
		}
	}
	return nil, fmt.Errorf("%w for '%v' in namespace %s", ErrDefinitionNotFound, gvr, un.GetNamespace())
}

// resolveJQRefs walks every JQProgram carried by the resource's verbs and materializes any module reference
// (JQProgram.Ref) into JQProgram.Inline, so downstream jq consumers only deal with inline source.
func (g *dynamicGetter) resolveJQRefs(ctx context.Context, info *Info, ownNamespace string) error {
	if info == nil {
		return nil
	}
	for i := range info.Resource.VerbsDescription {
		v := &info.Resource.VerbsDescription[i]
		for _, p := range []*JQProgram{v.RequestTransform, v.ResponseTransform, v.NotFoundBody, v.ConflictNotCreatedBody} {
			if err := g.materializeJQ(ctx, p, ownNamespace); err != nil {
				return err
			}
		}
		for j := range v.FieldMapping {
			if vm := v.FieldMapping[j].ValueMapping; vm != nil {
				if err := g.materializeJQ(ctx, vm.JQ, ownNamespace); err != nil {
					return err
				}
			}
		}
		if v.Async != nil {
			if err := g.materializeJQ(ctx, v.Async.OperationRef.JQ, ownNamespace); err != nil {
				return err
			}
		}
	}
	// The observeApiRef existence/drift predicates may also be module refs.
	if ar := info.Resource.ObserveApiRef; ar != nil {
		for _, p := range []*JQProgram{ar.NotFoundExpr, ar.UpToDateExpr} {
			if err := g.materializeJQ(ctx, p, ownNamespace); err != nil {
				return err
			}
		}
	}
	return nil
}

// materializeJQ resolves a single JQProgram's module reference into inline source. A module that names an
// Entrypoint has it appended as the trailing query (module defs + `<entrypoint>`); a module with no
// entrypoint must itself be a complete jq program. Inline programs and nil are left unchanged.
func (g *dynamicGetter) materializeJQ(ctx context.Context, p *JQProgram, ownNamespace string) error {
	if p == nil || p.Ref == "" {
		return nil
	}
	src, err := g.jqResolver.Fetch(ctx, p.Ref, ownNamespace)
	if err != nil {
		return fmt.Errorf("resolving jq module: %w", err)
	}
	program := string(src)
	if p.Entrypoint != "" {
		program = program + "\n" + p.Entrypoint
	}
	p.Inline = program
	p.Ref = ""
	p.Entrypoint = ""
	return nil
}

// processConfigurationRef processes the configuration reference for the given unstructured object.
// It retrieves the configuration spec and authentication methods from the Configuration CR.
// It returns an error if the configuration reference is not valid or if the retrieval fails.
func (g *dynamicGetter) processConfigurationRef(un *unstructured.Unstructured, info *Info) error {
	configRef, ok, err := unstructured.NestedStringMap(un.Object, "spec", "configurationRef")
	if err != nil {
		return fmt.Errorf("getting spec.configurationRef for resource of kind '%v' in namespace: %s", un.GetKind(), un.GetNamespace())
	}
	if !ok {
		return nil // No auth or configuration defined
	}

	// The default namespace used to search the Configuration CR is the same namespace as the unstructured object
	namespace := un.GetNamespace()
	if val, ok := configRef["namespace"]; ok { // if the namespace is specified in the configRef field, use it to search the Configuration CR
		namespace = val
	}

	gvk := un.GroupVersionKind()
	gvk.Kind = fmt.Sprintf("%sConfiguration", gvk.Kind) // e.g., "WorkflowConfiguration"
	gvk.Version = configurationVersion

	gvr, err := g.pluralizer.GVKtoGVR(gvk)
	if err != nil {
		return err
	}

	// CONSENT IS CHECKED HERE, BEFORE THE Get AND NOT AFTER IT (issue 1371).
	//
	// The position is the whole point. Asking first means a refusal is decided without reading, or even
	// confirming the existence of, the Configuration -- so it cannot report whether a Configuration the
	// caller may not use is there. Move this below the Get and the check still refuses the right
	// references, while the Get's own NotFound starts answering the question the refusal withholds.
	//
	// An own-namespace reference is NOT checked: naming a Configuration beside you is the ordinary case
	// and needs no grant. Only a reference that leaves its namespace does, and only when switched on.
	// An EXPLICIT EMPTY namespace is not treated as a foreign one. `namespace: ""` leaves the variable empty,
	// which differs from the resource's own namespace and would otherwise be reviewed -- but an empty
	// namespace does not mean "every namespace" to the Get below (it issues a cluster-scoped request for a
	// namespaced resource, which no Configuration answers) while it DOES mean exactly that in a review's
	// resourceAttributes. Reviewing it would ask a question with a wider meaning than the read it guards.
	if namespace != "" && namespace != un.GetNamespace() && consentEnabled() {
		if err := checkConfigurationConsent(context.Background(), g.dynamicClient, un.GetNamespace(), gvr, configRef["name"], namespace); err != nil {
			return err
		}
	}

	config, err := g.dynamicClient.Resource(gvr).
		Namespace(namespace).
		Get(context.Background(), configRef["name"], metav1.GetOptions{})
	if err != nil {
		return err
	}

	configSpec, ok, err := unstructured.NestedMap(config.Object, "spec", "configuration")
	if err != nil {
		return err
	}
	if ok {
		info.ConfigurationSpec = configSpec
	}

	authMethods, ok, err := unstructured.NestedMap(config.Object, "spec", "authentication")
	if err != nil {
		return err
	}
	if !ok {
		return nil // No auth methods defined
	}

	return parseAuthentication(authMethods, g.dynamicClient, info)
}

// parseAuthentication parses the authentication object and returns the appropriate AuthMethod for the given AuthType.
// It returns an error if the authentication object is not valid.
func parseAuthentication(authMethods map[string]interface{}, dyn dynamic.Interface, info *Info) error {
	for authTypeStr, authMethod := range authMethods {
		authType, err := auth.ToType(authTypeStr)
		if err != nil {
			return err
		}

		authMethodMap, ok := authMethod.(map[string]interface{})
		if !ok {
			return fmt.Errorf("invalid auth method format for type: %s", authTypeStr)
		}

		switch authType {
		case auth.AuthTypeBasic:
			usernameRef, ok, err := unstructured.NestedStringMap(authMethodMap, "usernameRef")
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("missing usernameRef in basic auth")
			}

			username, err := GetSecret(context.Background(), dyn, SecretKeySelector{
				Name:      usernameRef["name"],
				Namespace: usernameRef["namespace"],
				Key:       usernameRef["key"],
			})
			if err != nil {
				return err
			}

			passwordRef, ok, err := unstructured.NestedStringMap(authMethodMap, "passwordRef")
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("missing passwordRef in basic auth")
			}

			password, err := GetSecret(context.Background(), dyn, SecretKeySelector{
				Name:      passwordRef["name"],
				Namespace: passwordRef["namespace"],
				Key:       passwordRef["key"],
			})
			if err != nil {
				return err
			}

			info.SetAuth = func(req *http.Request) {
				req.SetBasicAuth(username, password)
			}

			return nil
		case auth.AuthTypeBearer:
			tokenRef, ok, err := unstructured.NestedStringMap(authMethodMap, "tokenRef")
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("missing tokenRef in bearer auth")
			}
			token, err := GetSecret(context.Background(), dyn, SecretKeySelector{
				Name:      tokenRef["name"],
				Namespace: tokenRef["namespace"],
				Key:       tokenRef["key"],
			})
			if err != nil {
				return err
			}

			info.SetAuth = func(req *http.Request) {
				req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
			}
			return nil

		case auth.AuthTypeAPIKey:
			// An OAS `apiKey` scheme sends the credential VERBATIM in a header the document names. Neither
			// the header nor any prefix can be read from the document here — this package never parses the
			// OAS (DocScheme is built later, on the client) — so oasgen carries both onto the Configuration
			// CR and they are read back out of it.
			tokenRef, ok, err := unstructured.NestedStringMap(authMethodMap, "tokenRef")
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("missing tokenRef in apiKey auth")
			}
			header, _, err := unstructured.NestedString(authMethodMap, "header")
			if err != nil {
				return err
			}
			// An empty header is rejected rather than defaulted: http.Header.Set("") silently produces a
			// malformed request, so guessing "Authorization" here would turn a configuration mistake into a
			// wrong-but-plausible call. oasgen defaults this field when the document is unambiguous.
			if strings.TrimSpace(header) == "" {
				return fmt.Errorf("missing header in apiKey auth: the header name the credential is sent in must be set")
			}
			// Optional; empty means send the credential exactly as stored, which is what apiKey means.
			valuePrefix, _, err := unstructured.NestedString(authMethodMap, "valuePrefix")
			if err != nil {
				return err
			}
			token, err := GetSecret(context.Background(), dyn, SecretKeySelector{
				Name:      tokenRef["name"],
				Namespace: tokenRef["namespace"],
				Key:       tokenRef["key"],
			})
			if err != nil {
				return err
			}

			info.SetAuth = func(req *http.Request) {
				req.Header.Set(header, valuePrefix+token)
			}
			return nil
		}
	}
	return fmt.Errorf("no supported auth method found")
}

type SecretKeySelector struct {
	Name      string
	Namespace string
	Key       string
}

func GetSecret(ctx context.Context, client dynamic.Interface, secretKeySelector SecretKeySelector) (string, error) {
	gvr := schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "secrets",
	}

	sec, err := client.Resource(gvr).Namespace(secretKeySelector.Namespace).Get(ctx, secretKeySelector.Name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	data, _, err := unstructured.NestedMap(sec.Object, "data")
	if err != nil {
		return "", err
	}
	// Check if the key exists in the data
	value, exists := data[secretKeySelector.Key]
	if !exists {
		return "", fmt.Errorf("key %s not found in secret %s/%s", secretKeySelector.Key, secretKeySelector.Namespace, secretKeySelector.Name)
	}

	// Check if the value is a string
	bsec, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("value for key %s in secret %s/%s is not a string", secretKeySelector.Key, secretKeySelector.Namespace, secretKeySelector.Name)
	}
	bkey, err := base64.StdEncoding.DecodeString(bsec)
	if err != nil {
		return "", fmt.Errorf("failed to decode secret key: %w", err)
	}
	// Trim surrounding whitespace. Every caller of GetSecret uses the value as a
	// credential -- a basic username/password, a bearer token or an apiKey -- and
	// leading or trailing whitespace is never part of one. It is, however, the
	// DEFAULT outcome of most ways of producing a Secret: `jq -r ... > file`,
	// `echo`, and virtually every text editor append a newline, and
	// `kubectl create secret --from-file` preserves it faithfully.
	//
	// Untrimmed, that newline reaches http.Header.Set and Go rejects the entire
	// request with an error that names neither the credential nor the cause:
	//
	//	net/http: invalid header field value for "Authorization"
	//
	// The Secret looks correct under every normal inspection -- the trailing 0a is
	// only visible under xxd -- so the natural first suspicion is the endpoint or
	// an expired token, not an invisible byte. Trimming cannot discard meaningful
	// input, whereas not trimming turns a near-universal authoring accident into
	// an opaque and permanent reconcile failure.
	return strings.TrimSpace(string(bkey)), nil
}

// absenceDeclarer is the optional capability RecoveryGracePeriod needs. It is NOT on Getter so that the many
// Getter fakes keep compiling; a Getter without it simply declares no window.
type absenceDeclarer interface {
	absenceIsAuthoritativeFor(ctx context.Context, gvr schema.GroupVersionResource) (*AbsenceIsAuthoritative, error)
}

// RecoveryGracePeriod reads the RestDefinition for the one kind this process serves and returns the
// window to hand to the runtime's builder at CONSTRUCTION time.
//
// The window is a controller-construction option while its source lives in the RestDefinition, so it is
// read ONCE, at startup, for the single GroupVersionResource this process serves (one process, one kind).
// No definition for the kind, or none carrying the block, is zero (the runtime default) rather than an
// error: that is every existing kind, and the handler reports a missing definition on its own at reconcile.
// A failure to LIST definitions is an error and not a silent zero, because zero here would apply the 2m
// default to a kind that may have declared a longer window, and too SHORT is the dangerous direction.
func RecoveryGracePeriod(ctx context.Context, g Getter, gvr schema.GroupVersionResource) (time.Duration, error) {
	d, ok := g.(absenceDeclarer)
	if !ok {
		return 0, nil
	}
	block, err := d.absenceIsAuthoritativeFor(ctx, gvr)
	if err != nil {
		return 0, err
	}
	return block.GracePeriod(), nil
}

// absenceIsAuthoritativeFor finds the RestDefinition whose kind resolves to gvr and returns its block, or
// nil. It matches on group and on the pluralised kind, since the process knows its resource, not its kind.
func (g *dynamicGetter) absenceIsAuthoritativeFor(ctx context.Context, gvr schema.GroupVersionResource) (*AbsenceIsAuthoritative, error) {
	item, err := g.chooseDefinition(ctx, gvr, g.declaresGVR(gvr))
	if err != nil {
		// A kind with no definition keeps its established meaning here -- absence is not authoritative --
		// but an AMBIGUITY is an error and must not collapse into that same nil (issue 1380).
		if errors.Is(err, ErrDefinitionNotFound) {
			return nil, nil
		}
		return nil, err
	}
	{
		raw, found, err := unstructured.NestedMap(item.Object, "spec", "resource", "absenceIsAuthoritative")
		if err != nil {
			return nil, fmt.Errorf("reading spec.resource.absenceIsAuthoritative of %q: %w", item.GetName(), err)
		}
		if !found {
			return nil, nil
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		var block AbsenceIsAuthoritative
		if err := json.Unmarshal(b, &block); err != nil {
			return nil, fmt.Errorf("decoding spec.resource.absenceIsAuthoritative of %q: %w", item.GetName(), err)
		}
		return &block, nil
	}
	// See the note in declaredVerbsFor: the not-found answer moved to the chooseDefinition error branch,
	// so a trailing return here is unreachable.
}
