package restclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/fieldmapping"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pagination"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pathparsing"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	rawyaml "gopkg.in/yaml.v3"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TODO: maybe consider to wrap http.Response in our Response struct to have access to headers, status code, etc.
// In order to have isPending method attached to a complete response object.
type Response struct {
	ResponseBody any
	// Headers carries the HTTP response headers, so callers (e.g. the async engine) can read an operation
	// handle from a header such as Operation-Location on a 202 Accepted. May be nil.
	Headers http.Header
	// Normalized reports that ResponseBody has ALREADY had its verb's responseTransform and response
	// fieldMapping applied, and must not have them applied again.
	//
	// findby has to normalize before it matches -- the match compares against the CR, so it needs the item
	// in the CR's shape (#145). That makes the body it returns already-normalized, and the observe path
	// would otherwise normalize it a second time. A second pass is not harmless: whole-document jq is not
	// guaranteed idempotent, and a per-entry fieldMapping LIFTS a value and then REMOVES its source, so
	// re-running it finds the source already gone. Silent corruption rather than an error.
	Normalized bool
	// MatchReport is set ONLY by findby, ONLY on a match, and ONLY when an OR identifier policy decided
	// that match on a strict subset of the declared identifiers. Nil in every other case. See
	// OrMatchReport: it records the basis of an adoption that already happened and changes nothing about
	// it (#444).
	//
	// Carried on the Response rather than logged where it is discovered because nothing in this package
	// logs -- UnstructuredClient has no logger, and the same reasoning that put DiscardedServerURLs on the
	// client applies here. It is NOT a field on the client, though: that one is immutable build-time data,
	// while this is per-call, and the client is cached and shared across verbs for a document, so a
	// mutable field on it would be a data race under -race.
	MatchReport *OrMatchReport
	statusCode  int
}

// StatusCode is the external API's HTTP status for this response, or 0 when none was recorded (a
// transport error never reaches a status).
//
// Exported for the C8 audit emitter (#253), which needs http.response.status_code on a SUCCESSFUL write.
// A failure already carries it on *StatusError; a success had it only in this unexported field, so the
// value existed and was unreachable -- instrumentation.go has been recording it as a metric attribute all
// along. Same shape as IsPending: a reader for one field rather than exporting the field itself.
func (r *Response) StatusCode() int {
	if r == nil {
		return 0
	}
	return r.statusCode
}

func (r *Response) IsPending() bool {
	if r == nil {
		return false
	}
	return r.statusCode == http.StatusProcessing || r.statusCode == http.StatusContinue || r.statusCode == http.StatusAccepted
}

// maxErrorBodyBytes caps how much of a failed response we read into an error.
//
// An error body is UNTRUSTED INPUT of unknown size -- a vendor having a bad day can answer a 502 with an
// HTML page, or megabytes of it -- so this is read through an io.LimitReader rather than io.ReadAll. 2 KiB
// is chosen to comfortably hold a JSON error object while never being worth streaming.
const maxErrorBodyBytes = 2048

// statusCodeError builds the inner error for a rejected status, with the vendor's explanation when there is
// one. Both request paths use it so their messages cannot drift apart -- an asymmetry between those two
// sites has already caused several defects in this package.
func statusCodeError(code int) error {
	return fmt.Errorf("invalid status code: %d", code)
}

// errorBodySnippet reads up to maxErrorBodyBytes of a failed response so the VENDOR'S OWN EXPLANATION
// reaches the error, and returns "" when there is nothing useful.
//
// Today the StatusError is built before the body is ever read, so the explanation is discarded at the source
// on exactly the path where it carries the most information. One measured case: a CR said
//
//	create failed: unexpected status: 400: invalid status code: 400
//
// while the vendor had said "There is already a backup policy assigned to the resource". That sentence was
// the entire explanation for a 34-minute investigation, and it existed in the response the controller was
// holding when it threw it away (#334).
//
// CORRECTION (2026-10-31): the paragraph that stood here claimed this body goes "in the error, not in a
// condition", on the reasoning that errors reach only logs and events while conditions are readable by
// anyone with `get` on the CR. THAT REASONING IS WRONG IN THIS ARCHITECTURE, and it was wrong when it was
// written:
//
//	func ReconcileError(err error) metav1.Condition { ... Message: err.Error() ... }
//
// The runtime turns EVERY error a handler returns into the Synced condition's message. So this snippet has
// been CR-visible since the moment it was added, on every failed create, update and delete -- and the
// distinction the comment drew does not exist. (It is not new exposure that #334 introduced: returned
// errors became condition messages long before it. What #334 changed is how much vendor text travels that
// path.)
//
// The underlying caution still stands on its own merits: a vendor error body is attacker-influenced text
// that may echo submitted content, and it now lands in an API object readable with `get`. That is a real
// consideration and it deserves a real decision rather than a comment asserting it has been avoided. What
// is NOT true is that keeping the body out of a hand-built condition keeps it off the CR.
//
// NO PATTERN-BASED REDACTION, deliberately. A redactor that misses is worse than none: it invites the
// assumption that what got through is safe.
//
// The body is consumed either way so connection reuse is not broken.
// redactSnippet keeps resolved sensitive values out of the vendor's error text (#567).
//
// A SEPARATE CHANNEL FROM THE VERBOSE DUMP, and that is why it needs its own call. The dump goes through
// debuggingRoundTripper and only when krateo.io/connector-verbose is on; this snippet reaches the log
// through logVendorBody at INFO, on every failed call, with no flag at all -- and Info is deliberate so
// that it is visible on a default install. So this was the WIDER of the two leaks while being the
// narrower in content.
//
// VendorBodySnippet's own doc comment already stated the rule -- "never log a credential at any level:
// Krateo exports logs to the platform's log store, so a log line is narrower than a condition but is not
// private" -- and nothing enforced it.
//
// BOTH construction sites call this, Call and the pagination path. Fixing one of two parallel paths while
// the issue reads as closed is exactly how the response-dump half of this hid: the report named
// dumpResponseWithPrettyJSON and httputil.DumpResponse leaked identically.
//
// It closes the reconciled resource's OWN resolved values, which are known strings. It cannot reach
// another object's secret echoed in an error body, for the same reason value-based redaction cannot reach
// a collection response -- nothing ever resolved it. Much narrower here, since an error response is
// rarely a collection.
func redactSnippet(s string, sensitive []string) string {
	if s == "" {
		return s
	}
	return string(redact([]byte(s), sensitive))
}

func errorBodySnippet(body io.ReadCloser) string {
	if body == nil {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxErrorBodyBytes+1))
	if err != nil && len(raw) == 0 {
		return ""
	}
	truncated := len(raw) > maxErrorBodyBytes
	if truncated {
		raw = raw[:maxErrorBodyBytes]
	}
	snippet := strings.TrimSpace(string(raw))
	if snippet == "" {
		return ""
	}
	// Collapse newlines: an error string spanning lines is unreadable in a log line and in kubectl output.
	snippet = strings.Join(strings.Fields(snippet), " ")
	if truncated {
		// Say it was cut, so a reader does not mistake a clipped sentence for the vendor's whole answer.
		snippet += " [truncated]"
	}
	return snippet
}

// errNilRequestConfiguration is returned by every entry point that takes a *RequestConfiguration when
// handed nil. The configuration is required, not optional: the request path reads it unconditionally.
var errNilRequestConfiguration = errors.New("restclient: request configuration (opts) is required and must not be nil")

func (u *UnstructuredClient) Call(ctx context.Context, cli *http.Client, path string, opts *RequestConfiguration) (Response, error) {
	// opts is REQUIRED. Every successful request dereferences it (SensitiveValues, CollectionRead, the
	// status-code lists), so a nil here used to panic on the first success; say so at the entry point.
	if opts == nil {
		return Response{}, errNilRequestConfiguration
	}
	// Refuse a configuration that failed to assemble. See RequestConfiguration.BuildErr: a dropped path
	// parameter still produces a syntactically valid URL, which answers 404, which the reconciler acts on
	// by creating.
	if opts.BuildErr != nil {
		return Response{}, opts.BuildErr
	}
	if u.DocScheme == nil {
		return Response{}, fmt.Errorf("OpenAPI document scheme not initialized")
	}
	// A PLACEHOLDER THAT SURVIVED SUBSTITUTION MUST NOT REACH THE WIRE. buildPath replaces the parameters
	// it was given and silently leaves any it was not, so an absent value produces a request for the
	// literal template -- measured on a live mock as `GET /v2.1/flavors/%7Bid%7D`, twelve times, where
	// `%7Bid%7D` is `{id}` (#361).
	//
	// That is worse than a failure because a real API answers it plausibly: Nova returns 404 itemNotFound,
	// which is indistinguishable from "this resource does not exist", so the controller draws a conclusion
	// about existence from a URL it should never have built.
	//
	// Deliberately NOT keyed on the document. The declaration was correct in every observed case -- six
	// documents, all with `required: true` -- and was ignored for an unrelated reason, so a check that
	// consults the parameter block would have passed here. A leftover `{...}` is wrong whatever the vendor
	// declared.
	// THE VENDOR'S OWN DEFAULTS BEFORE ANYTHING READS THE MAPS, which is a correctness requirement and
	// not a style choice. This call used to sit just above ValidateRequest, and from there it could not
	// work: the path check below returns first, and buildPath consumes BOTH Parameters and Query to
	// construct the URI. A query default filled afterwards was worse than one never filled -- the URI was
	// already built without it while ValidateRequest, reading the map, then PASSED. A request reported
	// valid that does not carry the value is the one outcome worse than a loud refusal.
	//
	// Found by a consumer counting the affected parameters in their own corpus rather than taking my
	// word that there were none.
	u.ApplyVendorRequiredDefaults(string(opts.Method), path, opts.Parameters, opts.Query, opts.Headers, opts.Cookies)

	if missing := pathparsing.UnresolvedPathParams(path, opts.Parameters); len(missing) > 0 {
		return Response{}, &UnresolvedPathError{Path: path, Missing: missing}
	}
	uri := buildPath(u.Server, path, opts.Parameters, opts.Query)
	if uri == nil {
		return Response{}, fmt.Errorf("failed to build URI using server %s and path %s", u.Server, path)
	}

	// We must check if there is a server override for this specific operation
	// so we look it up in the OpenAPI.
	// TODO: make helper function for this logic
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return Response{}, fmt.Errorf("path not found: %s", path)
	}
	httpMethod := string(opts.Method)
	ops := pathItem.GetOperations()
	if ops != nil {
		op, ok := ops.Get(strings.ToLower(httpMethod))
		if !ok {
			return Response{}, fmt.Errorf("operation not found for method %s at path %s", httpMethod, path)
		}

		if len(op.Servers) > 0 {
			server := op.Servers[0] // Use the first server defined for the operation (multiple servers per operation are not supported by Rest Dynamic Controller)
			// Changed the uri since we have a server override for this operation
			uri = buildPath(server.URL, path, opts.Parameters, opts.Query)
			if uri == nil {
				return Response{}, fmt.Errorf("failed to build URI using server %s and path %s", server.URL, path)
			}
		}
	}

	err := u.ValidateRequest(httpMethod, path, opts.Parameters, opts.Query, opts.Headers, opts.Cookies)
	if err != nil {
		return Response{}, err
	}

	var response any
	var payload []byte

	headers := make(http.Header)
	payload = nil
	// A JSON Patch body is a top-level ARRAY, so a map-only type assertion rejected it.
	//
	// ApplyRequestTransform returns `any` and happily emits a slice, so a requestTransform producing
	// RFC-6902 was reachable, documented, and non-functional: it died one layer later as
	// `invalid body type: []interface {}`. Confirmed against a real Ironic, whose PATCH accepts ONLY a
	// top-level array -- with this, `PATCH /v1/nodes/<id>` carrying
	// `[{"op":"replace","path":"/instance_info",...}]` returns 200 (#308).
	//
	// An EMPTY ARRAY is deliberately NOT treated like an empty map. `[]` is a well-formed no-op JSON Patch
	// and must reach the server; `{}` is the assembled-but-unset body this code declines to send. Folding
	// them together would make a legitimate no-op indistinguishable from "nothing to send".
	//
	// `default` still rejects genuinely wrong types, so this widens the accepted set by exactly one shape
	// rather than removing the guard.
	hasBody := false
	switch b := opts.Body.(type) {
	case nil:
	case map[string]any:
		hasBody = len(b) != 0
	case []any:
		hasBody = true
	default:
		return Response{}, fmt.Errorf("invalid body type: %T", opts.Body)
	}
	if hasBody {
		jsonBody, err := json.Marshal(opts.Body)
		if err != nil {
			return Response{}, err
		}
		payload = jsonBody
		// Derived from the OAS operation, not assumed. Falls back to application/json when the document
		// declares no resolvable media type, which is what this line did unconditionally before.
		//
		// Set BEFORE opts.Headers is applied below, deliberately: a verbsDescription[].headers entry naming
		// Content-Type must still win, because it is the author's explicit override for a document that
		// declares the wrong thing.
		mediaType := u.bodyMediaType(httpMethod, path)
		if mediaType == "" {
			mediaType = "application/json"
		}
		headers.Set("Content-Type", mediaType)
	}

	// ACCEPT, OUTSIDE THE HAS-A-BODY BRANCH ABOVE -- deliberately. The Content-Type block sits inside it,
	// and putting Accept there would skip every GET, which is the only shape that was failing: a
	// correlation.observe is a GET with no body, and Zendesk answers 415 to a missing Accept before it
	// checks auth. Measured on cluster 057 by zendesk-kog, 34+ events.
	//
	// Set BEFORE opts.Headers is applied below, for the reason already written above about Content-Type: a
	// verbsDescription[].headers entry naming Accept must still win, because it is the author's explicit
	// override for a document that declares the wrong thing. CorrelationObserve has no headers field, so
	// for the correlation walk this derived value is the ONLY way an Accept can be set at all.
	accept := u.acceptMediaType(httpMethod, path)
	if accept == "" {
		accept = "application/json"
	}
	headers.Set("Accept", accept)

	for k, v := range opts.Headers {
		headers.Set(k, v)
	}

	req := &http.Request{
		Method: httpMethod,
		URL:    uri,
		Proto:  "HTTP/1.1",
		Body:   io.NopCloser(bytes.NewReader(payload)),
		Header: headers,
		// Set explicitly, because this is a STRUCT LITERAL. http.NewRequest type-asserts the body to
		// *bytes.Reader/*bytes.Buffer/*strings.Reader and derives ContentLength from it; a struct literal
		// does not -- and io.NopCloser would defeat that assertion anyway, since it hides the reader
		// behind an opaque io.ReadCloser.
		//
		// Left unset, ContentLength is 0 with a non-nil Body, which net/http reads as "length unknown"
		// and sends Transfer-Encoding: chunked. That framing buys nothing for a body already fully
		// buffered in memory, and some HTTP front ends refuse it (#307).
		//
		// Safe because payload is assigned exactly twice -- nil at the top, then the marshalled body --
		// and nothing between that and here mutates it. GetBody below hands out a fresh reader over the
		// SAME payload, so the declared length and the bytes written cannot diverge. They must not: a
		// ContentLength that disagrees with the body makes net/http truncate the write or block waiting
		// for bytes that never arrive, which would present as a network fault rather than a client bug.
		ContentLength: int64(len(payload)),
	}
	// GetBody makes the body REPLAYABLE, which is what lets net/http follow a 307/308.
	//
	// Constructing http.Request as a struct literal leaves GetBody nil. http.Client will not follow a
	// redirect that preserves the method when it cannot reproduce the body, so it hands the 3xx back to
	// the caller instead -- where it fails the OAS status gate, because no sane document lists 307 as a
	// success for an update. The resource then never converges.
	//
	// Observed on a GitHub repository that had been RENAMED: GitHub serves the old name with a 307, which
	// every ordinary client follows, and this one did not -- so the CR sat ReconcileError forever on
	// "unexpected status: 307" (#132).
	//
	// Deliberately NOT fixed by adding 307 to successCodes: that would treat "this resource lives
	// somewhere else now" as success and silently stop reconciling the real object, which is worse than
	// failing loudly.
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(payload)), nil }
	// Carry the reconcile span on the request so the otelhttp transport emits a
	// child client span and injects a W3C traceparent (continuing the trace).
	req = req.WithContext(ctx)

	for k, v := range opts.Cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}

	// Wrap the (possibly debug) transport with otelhttp so outbound calls to the
	// managed external API are trace-instrumented. No-op when tracing is disabled.
	cli.Transport = instrumentTransport(cli.Transport)

	if u.SetAuth != nil {
		u.SetAuth(req)
	}

	// TODO: to be re-enabled when libopenapi-validator is stable
	//if u.Validator != nil {
	//	valid, validationErrors := u.Validator.ValidateRequest(req)
	//	if !valid {
	//		log.Println("Request is NOT valid according to OpenAPI specification:")
	//		for _, err := range validationErrors {
	//			log.Println(err.Error())
	//		}
	//		// Returning a generic error as the validation errors are already logged.
	//		return Response{}, fmt.Errorf("request validation failed")
	//	} else {
	//		log.Println("Request is valid according to OpenAPI specification")
	//	}
	//}

	start := time.Now()
	resp, err := u.do(cli, req, opts.SensitiveValues, opts.CollectionRead)
	if err != nil {
		recordOutboundCall(ctx, httpMethod, path, 0, start)
		return Response{}, fmt.Errorf("making request: %w", err)
	}
	recordOutboundCall(ctx, httpMethod, path, resp.StatusCode, start)
	defer resp.Body.Close()

	// If this verb declares the returned status code as meaning "not found", remap it to a not-found
	// result (StatusError 404) so the existence logic treats the external resource as absent, even when
	// the API signals absence with a non-standard code (e.g. 410 Gone or a 204).
	if HasValidStatusCode(resp.StatusCode, opts.NotFoundCodes...) {
		return Response{}, &StatusError{
			StatusCode: http.StatusNotFound,
			Inner:      fmt.Errorf("status %d remapped to not-found by notFoundCodes", resp.StatusCode),
		}
	}

	// If this verb tolerates the returned status code, short-circuit to a successful empty response
	// (e.g. an API that returns 404 for an optional sub-resource that is simply empty), skipping status
	// validation and body parsing. The caller's nil-body handling then treats the resource as up-to-date.
	if HasValidStatusCode(resp.StatusCode, opts.TolerateCodes...) {
		return Response{ResponseBody: nil, Headers: resp.Header, statusCode: resp.StatusCode}, nil
	}

	getDoc, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return Response{}, fmt.Errorf("operation not found: %s", httpMethod)
	}
	validStatusCodes, err := getValidResponseCode(getDoc.Responses.Codes)
	if err != nil {
		return Response{}, err
	}
	// Merge any per-verb successCodes declared on the RestDefinition, so an API returning a non-standard
	// success code the OAS does not document is accepted rather than rejected as an invalid status.
	validStatusCodes = append(validStatusCodes, opts.SuccessCodes...)

	if !HasValidStatusCode(resp.StatusCode, validStatusCodes...) {
		return Response{}, &StatusError{
			StatusCode: resp.StatusCode,
			Inner:      statusCodeError(resp.StatusCode),
			Header:     resp.Header,
			// The vendor's text goes on the field, NOT into Inner: Inner is what Error() renders and
			// therefore what reaches a condition message (#433). The body is still READ either way, so
			// connection reuse is unaffected -- what changed is where it is readable from.
			BodySnippet: redactSnippet(errorBodySnippet(resp.Body), opts.SensitiveValues),
		}
	}

	// Read the response body as we need to check its content length
	// Just checking if resp.Body is nil does not work, as it can be non-nil with a zero-length body.
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return Response{}, fmt.Errorf("failed to read response body: %w", err)
	}

	defer resp.Body.Close()

	// Re-wrap body otherwise it will be closed
	resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	// Allow empty body for success codes that may legitimately return no content, even if not common (no MUST NOT in RFCs, so we allow it):
	// - 200 OK: Common for DELETE, PUT, PATCH operations
	// - 201 Created: Some APIs return only Location header
	// - 202 Accepted: Common for async/fire-and-forget operations
	// - 203 Non-Authoritative Information: Transforming proxy responses
	// - 204 No Content: RFC mandates no body
	// - 205 Reset Content: RFC mandates no body
	// - 304 Not Modified: RFC mandates no body
	statusAllowsEmpty := resp.StatusCode == http.StatusOK ||
		resp.StatusCode == http.StatusCreated ||
		resp.StatusCode == http.StatusAccepted ||
		resp.StatusCode == http.StatusNonAuthoritativeInfo ||
		resp.StatusCode == http.StatusNoContent ||
		resp.StatusCode == http.StatusResetContent ||
		resp.StatusCode == http.StatusNotModified

	if len(bodyBytes) == 0 && !statusAllowsEmpty {
		return Response{}, fmt.Errorf("response body is empty for a status code which requires a body: %d", resp.StatusCode)
	}

	// For status codes that allow empty bodies, return nil directly, without going through handleResponse.
	// The headers are still surfaced so an async trigger returning 202 + Operation-Location with no body
	// can have its operation handle extracted from the header.
	if len(bodyBytes) == 0 && statusAllowsEmpty {
		return Response{
			ResponseBody: nil,
			Headers:      resp.Header,
			statusCode:   resp.StatusCode,
		}, nil
	}

	err = handleResponse(resp.Body, resp.Header.Get("Content-Type"), &response)
	if err != nil {
		return Response{}, fmt.Errorf("handling response: %w", err)
	}

	return Response{
		ResponseBody: response,
		Headers:      resp.Header,
		statusCode:   resp.StatusCode,
	}, nil
}

// FindBy locates a specific resource within an API response it retrieves.
// It serves as the primary orchestrator for the `FindBy` action of the Rest Dynamic Controller,
// delegating response parsing and item matching to helper functions: extractItemsFromResponse, findItemInList, and isItemMatch.
func (u *UnstructuredClient) FindBy(ctx context.Context, cli *http.Client, path string, opts *RequestConfiguration, findByAction *getter.VerbsDescription) (Response, error) {
	// MARKED HERE, AND ONLY HERE. FindBy is the single entry point for a collection read: it either
	// delegates to CallFindBySingle or runs the pagination loop, and both reach do() through this opts
	// pointer. Setting it at either destination would be two places to keep in step; setting it in the
	// generic Call would be wrong, since Call also serves get, create, update and delete (#566).
	//
	// Mutating the caller's struct is deliberate rather than incidental: opts describes THIS call, and the
	// flag is a property of the call being made, not a preference the caller expressed.
	if opts == nil {
		return Response{}, errNilRequestConfiguration
	}
	opts.CollectionRead = true

	// findByAction may legitimately be nil here (callers that do not have the verb to hand), in which
	// case there is no declared itemsPath and inference applies.
	var itemsPath string
	if findByAction != nil {
		itemsPath = findByAction.ItemsPath
	}

	if findByAction == nil || findByAction.Pagination == nil {
		// No pagination configured, perform a single call.
		return u.CallFindBySingle(ctx, cli, path, opts, itemsPath, findByAction)
	}

	// Set up debug transport once, before pagination starts

	// Create the paginator based on the configuration (e.g., continuation token).
	paginator, err := pagination.NewPaginator(findByAction.Pagination)
	if err != nil {
		return Response{}, fmt.Errorf("failed to create paginator: %w", err)
	}
	if paginator == nil {
		// Paginator factory returned nil, treat as no pagination.
		return u.CallFindBySingle(ctx, cli, path, opts, itemsPath, findByAction)
	}

	paginator.Init()

	// Bound the walk. This loop had no cap at all: its only exits were a match, a transport error, or
	// the paginator reporting done, so a findby over a large collection with no match walked every page,
	// and a paginator that never reports done walked forever (#119).
	//
	// This is a SAFETY BACKSTOP, not a policy knob. It exists to make a runaway terminate, and is set
	// high enough that no legitimate search reaches it.
	//
	// THE PER-DEFINITION BOUND EXISTS AND IS NOT A PROPOSAL. This note used to say that the bound an
	// author actually wants -- "scan at most N pages for this resource" -- "is the `maxPages` field
	// proposed in #119". #119 was closed COMPLETED, and `maxPages` shipped with it: it is a REQUIRED
	// field with no default on `pagination.pageNumber` (`PageNumberConfig.MaxPages`), present in the
	// published RestDefinition CRD, validated at construction (`pagination/paginator.go:67` refuses it
	// unset, and `:70` refuses a value above the ceiling below) and enforced per walk at
	// `pagination/page_number.go:83`. A reader following the old wording would conclude the only bound
	// is this constant and could reasonably add a knob that already exists, required, two packages over.
	//
	// THE ASYMMETRY NARROWED IN 0.73.0, and this note used to state the older shape. It said
	// `continuationToken` "has no author-set bound at all" and that this constant "is the ONLY cap" for
	// it. `ContinuationTokenConfig` now carries a `maxPages` -- OPTIONAL, unlike pageNumber's required
	// one, because this strategy's default end signal is token ABSENCE and that terminates a walk on its
	// own. Four live header-token findby kinds rely on exactly that, which is why requiring it was tried
	// and reverted before release.
	//
	// So the accurate statement is: for continuationToken an author bound is AVAILABLE and usually
	// unnecessary; where the vendor's cursor does not disappear on the last page (Zendesk signals the end
	// only through meta.has_more) the author declares `hasMorePath` and may declare `maxPages` too.
	//
	// WHAT IS STILL TRUE and is the point of this constant: it is the only cap that applies when NEITHER
	// a strategy bound nor a working vendor signal does. A continuationToken walk with no maxPages
	// against a cursor that never reports done is bounded here and nowhere else.
	return u.WalkPaginated(ctx, cli, path, opts, paginator, itemsPath, findByAction, "findby", u.findItemInList)
}

// PageMatchFunc is the per-page step of a paginated collection walk: it receives the page's items,
// already normalized into the CR's shape, and reports whether one of them is the item being sought.
type PageMatchFunc func(items []interface{}) (map[string]interface{}, bool, *OrMatchReport, error)

// WalkPaginated runs ONE paginated collection walk, shared by every caller that reads a collection
// page by page looking for a single item.
//
// EXTRACTED RATHER THAN COPIED, deliberately. This loop has needed, in order: a per-strategy author
// bound, a 1000-page hard backstop, and a three-valued verdict whose arms must never collapse into one
// another -- only Exhausted may become a 404, because the reconciler CREATES on 404. Every one of those
// was a defect before it was a feature, and the duplicate-create family that cost three consumers a
// week of measurement came from exactly such a collapse. A second copy of this loop would be a second
// place for each of them to drift.
//
// What varies between callers is small and is parameterised:
//
//   - verb:  whose responseTransform normalizes each item before the predicate sees it (#145). This is
//     also how a caller gets per-item transforms for free rather than reimplementing them.
//   - match: the predicate. findby matches declared identifiers; a dispatch correlation matches the
//     echoed token.
//   - label: what the caller is called, so the backstop error names it instead of always saying
//     "findby".
func (u *UnstructuredClient) WalkPaginated(
	ctx context.Context,
	cli *http.Client,
	path string,
	opts *RequestConfiguration,
	paginator pagination.Paginator,
	itemsPath string,
	verb *getter.VerbsDescription,
	label string,
	match PageMatchFunc,
) (Response, error) {
	pagesScanned := 0

	for {
		if pagesScanned >= pagination.MaxFindByPages {
			// NOT a 404. IsNotFoundError keys on a 404 StatusError, and the reconciler acts on not-found
			// by CREATING the resource -- so returning one here would tell it "this does not exist" when
			// the truth is "I stopped looking", and it would create a duplicate of something it never
			// finished searching for. "I scanned N pages and did not conclude" is a different answer
			// from "it is not there", and must stay one.
			return Response{}, fmt.Errorf(
				"%s stopped after scanning %d pages without finding a match or reaching the end of the collection; "+
					"this is a safety limit, not a conclusion that the resource is absent", label, pagination.MaxFindByPages)
		}
		pagesScanned++

		// Build and execute the request with the current paginator configuration (e.g., continuationToken).
		response, httpResp, err := u.CallForPagination(ctx, cli, path, opts, paginator)
		if err != nil {
			return Response{}, err
		}

		// Normalize the response to a list of items.
		itemList, err := ExtractItemsFromResponseFor(response.ResponseBody, itemsPath, u.IdentifierFields)
		if err != nil {
			// If extraction fails, we can't continue.
			return Response{}, err
		}

		// Put every item into the CR's shape BEFORE comparing against the CR (#145).
		normalized, nerr := normalizeItems(ctx, verb, itemList)
		if nerr != nil {
			return Response{}, nerr
		}

		// Search for a matching item in the current page's results.
		matchedItem, found, matchReport, merr := match(normalized)
		if merr != nil {
			return Response{}, merr
		}
		if found {
			// Found a match, return it immediately.
			// We do not continue pagination once a match is found.
			return Response{
				ResponseBody: matchedItem,
				Normalized:   verb != nil,
				MatchReport:  matchReport,
				statusCode:   response.statusCode,
			}, nil
		}

		// No match on this page. Ask the paginator what it makes of the page it just saw.
		//
		// The three outcomes below must stay distinct forever. Only Exhausted may become a 404, because
		// the reconciler CREATES on 404 -- so collapsing "I stopped early" into "it is not there" makes
		// the controller duplicate an external resource it never finished searching for (#119).
		bodyBytes, _ := json.Marshal(response.ResponseBody) // raw form, for path-based extraction
		verdict, err := paginator.Next(pagination.Page{
			Response: httpResp,
			Body:     bodyBytes,
			Items:    itemList,
			Index:    pagesScanned - 1, // pagesScanned was incremented for this page at the top
		})
		if err != nil {
			return Response{}, fmt.Errorf("determining whether more pages exist: %w", err)
		}

		switch verdict {
		case pagination.MorePages:
			continue
		case pagination.Exhausted:
			// The collection genuinely ended and nothing matched.
			//
			// Marked Synthesised, which REVISES the claim this comment used to make ("authoritative
			// absence"). Exhausted is authoritative about THE SCAN -- we saw every page, as opposed to
			// Indeterminate below where we could not tell. It is not authoritative about THE PREDICATE:
			// if the resource is present but our identifiers do not appear in the item shape, or the
			// envelope resolves to the wrong thing, no item matches a complete scan either.
			//
			// Those are different questions and only the first is the one pagination answers. For Observe
			// the distinction does not matter -- not-exists is the right conclusion and creating is the
			// intent. For the existence checker a wrong negative duplicates a live vendor resource, so it
			// must see that this 404 is ours (#371).
			return Response{}, &StatusError{
				StatusCode:  http.StatusNotFound,
				Inner:       fmt.Errorf("item not found after checking all %d page(s)", pagesScanned),
				Synthesised: true,
			}
		case pagination.Indeterminate:
			// The paginator could not tell whether more pages exist -- a declared signal was missing, or
			// unreadable. NOT a 404: concluding absence here is the bug this type exists to prevent.
			return Response{}, fmt.Errorf(
				"pagination could not determine whether more pages exist after %d page(s); "+
					"this is not a conclusion that the resource is absent", pagesScanned)
		default:
			return Response{}, fmt.Errorf("unknown pagination verdict %v", verdict)
		}
	}
}

// normalizeItems puts each raw list item into the CR's shape, by applying the findby verb's own
// responseTransform and response fieldMapping to it.
//
// This has to happen BEFORE matching, and that ordering is the whole fix. The match compares an
// identifier's value against spec.<field> / status.<field> with DeepEqual, so it is comparing API-domain
// data against CR-domain data -- and normalization is precisely the thing that bridges those two domains.
// Running it afterwards, on the already-matched item, meant a kind could not key a findby on any field
// whose shape differs between the list response and the spec: GitHub returns head/base as objects while
// spec.head is a branch string, so DeepEqual(string, object) was false for every item (#145).
//
// The consequence was not simply "findby does not work". A no-match returns not-found, and the reconciler
// acts on not-found by CREATING -- so a findby written against a shape-mismatched key does not fail, it
// re-creates a resource that already exists.
//
// This is a no-op for verbs with no declared transforms, so kinds that do not need it pay nothing.
func normalizeItems(ctx context.Context, findByAction *getter.VerbsDescription, items []interface{}) ([]interface{}, error) {
	if findByAction == nil || len(items) == 0 {
		return items, nil
	}
	verbs := []getter.VerbsDescription{*findByAction}
	if !fieldmapping.HasResponseTransforms(verbs, []string{findByAction.Action}) {
		// Nothing declared: return the items untouched rather than deep-copying every one of them.
		return items, nil
	}

	out := make([]interface{}, 0, len(items))
	for i, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			// Not an object -- findItemInList skips these anyway. Carry it through unchanged rather than
			// failing the whole search over an element nobody will look at.
			out = append(out, it)
			continue
		}
		// Copy before transforming: the transforms mutate in place, and the caller's slice is also the
		// paginator's view of the page.
		cp := deepCopyMap(m)
		if err := fieldmapping.NormalizeResponseBody(ctx, verbs, []string{findByAction.Action}, cp); err != nil {
			return nil, fmt.Errorf("normalizing findby item %d before matching: %w", i, err)
		}
		out = append(out, cp)
	}
	return out, nil
}

// deepCopyMap copies a decoded-JSON map. runtime.DeepCopyJSON would panic on a value type it does not
// expect, and a findby item is whatever the API sent, so this tolerates anything by leaving it shared --
// transforms only write to paths they resolve, and those are always JSON-typed.
func deepCopyMap(in map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		switch t := v.(type) {
		case map[string]interface{}:
			out[k] = deepCopyMap(t)
		case []interface{}:
			cp := make([]interface{}, len(t))
			for i, e := range t {
				if m, ok := e.(map[string]interface{}); ok {
					cp[i] = deepCopyMap(m)
				} else {
					cp[i] = e
				}
			}
			out[k] = cp
		default:
			out[k] = v
		}
	}
	return out
}

// CallFindBySingle executes a non-paginated FindBy operation.
// itemsPath names the envelope property holding the collection; empty means infer, which succeeds only
// when the inference is unambiguous. It is threaded in rather than re-derived because the GENERATOR used
// the same value to decide the item schema, and the two must agree (#110).
func (u *UnstructuredClient) CallFindBySingle(ctx context.Context, cli *http.Client, path string, opts *RequestConfiguration, itemsPath string, findByAction *getter.VerbsDescription) (Response, error) {
	response, err := u.Call(ctx, cli, path, opts)
	if err != nil {
		return Response{}, err
	}
	if response.ResponseBody == nil {
		return Response{}, &StatusError{StatusCode: http.StatusNotFound, Inner: fmt.Errorf("item not found"), Synthesised: true}
	}

	// Extract the list of items from the response.
	itemList, err := ExtractItemsFromResponseFor(response.ResponseBody, itemsPath, u.IdentifierFields)
	if err != nil {
		return Response{}, err
	}

	// Put every item into the CR's shape BEFORE comparing against the CR (#145).
	normalized, nerr := normalizeItems(ctx, findByAction, itemList)
	if nerr != nil {
		return Response{}, nerr
	}

	// Delegate the search logic to a dedicated helper function.
	matchedItem, found, matchReport, merr := u.findItemInList(normalized)
	if merr != nil {
		return Response{}, merr
	}
	if found {
		return Response{ResponseBody: matchedItem, Normalized: findByAction != nil, MatchReport: matchReport, statusCode: response.statusCode}, nil
	}

	// If no match is found after checking all items, return a Not Found error.
	return Response{}, &StatusError{StatusCode: http.StatusNotFound, Inner: fmt.Errorf("item not found"), Synthesised: true}
}

// CallForPagination builds an `http.Request`, lets the paginator update it, executes it, and returns the response.
// TODO: to be refactored to avoid code duplication with Call method.
// Prerequisite for refactor is to change the Response struct to wrap http.Response directly.
// Differences with Call are mainly the paginator usage and the removal of debug transport setup (otherwise it would be set incrementally on each paginated call).
func (u *UnstructuredClient) CallForPagination(ctx context.Context, cli *http.Client, path string, opts *RequestConfiguration, paginator pagination.Paginator) (Response, *http.Response, error) {
	// opts is REQUIRED; see Call.
	if opts == nil {
		return Response{}, nil, errNilRequestConfiguration
	}
	// Refuse a configuration that failed to assemble. See RequestConfiguration.BuildErr: a dropped path
	// parameter still produces a syntactically valid URL, which answers 404, which the reconciler acts on
	// by creating.
	if opts.BuildErr != nil {
		return Response{}, nil, opts.BuildErr
	}
	if u.DocScheme == nil {
		return Response{}, nil, fmt.Errorf("OpenAPI document scheme not initialized")
	}
	// A PLACEHOLDER THAT SURVIVED SUBSTITUTION MUST NOT REACH THE WIRE. buildPath replaces the parameters
	// it was given and silently leaves any it was not, so an absent value produces a request for the
	// literal template -- measured on a live mock as `GET /v2.1/flavors/%7Bid%7D`, twelve times, where
	// `%7Bid%7D` is `{id}` (#361).
	//
	// That is worse than a failure because a real API answers it plausibly: Nova returns 404 itemNotFound,
	// which is indistinguishable from "this resource does not exist", so the controller draws a conclusion
	// about existence from a URL it should never have built.
	//
	// Deliberately NOT keyed on the document. The declaration was correct in every observed case -- six
	// documents, all with `required: true` -- and was ignored for an unrelated reason, so a check that
	// consults the parameter block would have passed here. A leftover `{...}` is wrong whatever the vendor
	// declared.
	// THE VENDOR'S OWN DEFAULTS BEFORE ANYTHING READS THE MAPS, which is a correctness requirement and
	// not a style choice. This call used to sit just above ValidateRequest, and from there it could not
	// work: the path check below returns first, and buildPath consumes BOTH Parameters and Query to
	// construct the URI. A query default filled afterwards was worse than one never filled -- the URI was
	// already built without it while ValidateRequest, reading the map, then PASSED. A request reported
	// valid that does not carry the value is the one outcome worse than a loud refusal.
	//
	// Found by a consumer counting the affected parameters in their own corpus rather than taking my
	// word that there were none.
	u.ApplyVendorRequiredDefaults(string(opts.Method), path, opts.Parameters, opts.Query, opts.Headers, opts.Cookies)

	if missing := pathparsing.UnresolvedPathParams(path, opts.Parameters); len(missing) > 0 {
		return Response{}, nil, &UnresolvedPathError{Path: path, Missing: missing}
	}
	uri := buildPath(u.Server, path, opts.Parameters, opts.Query)
	if uri == nil {
		return Response{}, nil, fmt.Errorf("failed to build URI using server %s and path %s", u.Server, path)
	}

	// We must check if there is a server override for this specific operation
	// so we look it up in the OpenAPI.
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return Response{}, nil, fmt.Errorf("path not found: %s", path)
	}
	httpMethod := string(opts.Method)
	ops := pathItem.GetOperations()
	if ops != nil {
		op, ok := ops.Get(strings.ToLower(httpMethod))
		if !ok {
			return Response{}, nil, fmt.Errorf("operation not found for method %s at path %s", httpMethod, path)
		}

		if len(op.Servers) > 0 {
			server := op.Servers[0] // Use the first server defined for the operation (multiple servers per operation are not supported by Rest Dynamic Controller)
			// Changed the uri since we have a server override for this operation
			uri = buildPath(server.URL, path, opts.Parameters, opts.Query)
			if uri == nil {
				return Response{}, nil, fmt.Errorf("failed to build URI using server %s and path %s", server.URL, path)
			}
		}
	}

	err := u.ValidateRequest(httpMethod, path, opts.Parameters, opts.Query, opts.Headers, opts.Cookies)
	if err != nil {
		return Response{}, nil, err
	}

	var response any
	var payload []byte

	headers := make(http.Header)
	payload = nil
	// A JSON Patch body is a top-level ARRAY, so a map-only type assertion rejected it.
	//
	// ApplyRequestTransform returns `any` and happily emits a slice, so a requestTransform producing
	// RFC-6902 was reachable, documented, and non-functional: it died one layer later as
	// `invalid body type: []interface {}`. Confirmed against a real Ironic, whose PATCH accepts ONLY a
	// top-level array -- with this, `PATCH /v1/nodes/<id>` carrying
	// `[{"op":"replace","path":"/instance_info",...}]` returns 200 (#308).
	//
	// An EMPTY ARRAY is deliberately NOT treated like an empty map. `[]` is a well-formed no-op JSON Patch
	// and must reach the server; `{}` is the assembled-but-unset body this code declines to send. Folding
	// them together would make a legitimate no-op indistinguishable from "nothing to send".
	//
	// `default` still rejects genuinely wrong types, so this widens the accepted set by exactly one shape
	// rather than removing the guard.
	hasBody := false
	switch b := opts.Body.(type) {
	case nil:
	case map[string]any:
		hasBody = len(b) != 0
	case []any:
		hasBody = true
	default:
		return Response{}, nil, fmt.Errorf("invalid body type: %T", opts.Body)
	}
	if hasBody {
		jsonBody, err := json.Marshal(opts.Body)
		if err != nil {
			return Response{}, nil, err
		}
		payload = jsonBody
		// Derived from the OAS operation, not assumed. Falls back to application/json when the document
		// declares no resolvable media type, which is what this line did unconditionally before.
		//
		// Set BEFORE opts.Headers is applied below, deliberately: a verbsDescription[].headers entry naming
		// Content-Type must still win, because it is the author's explicit override for a document that
		// declares the wrong thing.
		mediaType := u.bodyMediaType(httpMethod, path)
		if mediaType == "" {
			mediaType = "application/json"
		}
		headers.Set("Content-Type", mediaType)
	}

	// ACCEPT, OUTSIDE THE HAS-A-BODY BRANCH ABOVE -- deliberately. The Content-Type block sits inside it,
	// and putting Accept there would skip every GET, which is the only shape that was failing: a
	// correlation.observe is a GET with no body, and Zendesk answers 415 to a missing Accept before it
	// checks auth. Measured on cluster 057 by zendesk-kog, 34+ events.
	//
	// Set BEFORE opts.Headers is applied below, for the reason already written above about Content-Type: a
	// verbsDescription[].headers entry naming Accept must still win, because it is the author's explicit
	// override for a document that declares the wrong thing. CorrelationObserve has no headers field, so
	// for the correlation walk this derived value is the ONLY way an Accept can be set at all.
	accept := u.acceptMediaType(httpMethod, path)
	if accept == "" {
		accept = "application/json"
	}
	headers.Set("Accept", accept)

	for k, v := range opts.Headers {
		headers.Set(k, v)
	}

	req := &http.Request{
		Method: httpMethod,
		URL:    uri,
		Proto:  "HTTP/1.1",
		Body:   io.NopCloser(bytes.NewReader(payload)),
		Header: headers,
		// Set explicitly, because this is a STRUCT LITERAL. http.NewRequest type-asserts the body to
		// *bytes.Reader/*bytes.Buffer/*strings.Reader and derives ContentLength from it; a struct literal
		// does not -- and io.NopCloser would defeat that assertion anyway, since it hides the reader
		// behind an opaque io.ReadCloser.
		//
		// Left unset, ContentLength is 0 with a non-nil Body, which net/http reads as "length unknown"
		// and sends Transfer-Encoding: chunked. That framing buys nothing for a body already fully
		// buffered in memory, and some HTTP front ends refuse it (#307).
		//
		// Safe because payload is assigned exactly twice -- nil at the top, then the marshalled body --
		// and nothing between that and here mutates it. GetBody below hands out a fresh reader over the
		// SAME payload, so the declared length and the bytes written cannot diverge. They must not: a
		// ContentLength that disagrees with the body makes net/http truncate the write or block waiting
		// for bytes that never arrive, which would present as a network fault rather than a client bug.
		ContentLength: int64(len(payload)),
	}
	// GetBody makes the body REPLAYABLE, which is what lets net/http follow a 307/308.
	//
	// Constructing http.Request as a struct literal leaves GetBody nil. http.Client will not follow a
	// redirect that preserves the method when it cannot reproduce the body, so it hands the 3xx back to
	// the caller instead -- where it fails the OAS status gate, because no sane document lists 307 as a
	// success for an update. The resource then never converges.
	//
	// Observed on a GitHub repository that had been RENAMED: GitHub serves the old name with a 307, which
	// every ordinary client follows, and this one did not -- so the CR sat ReconcileError forever on
	// "unexpected status: 307" (#132).
	//
	// Deliberately NOT fixed by adding 307 to successCodes: that would treat "this resource lives
	// somewhere else now" as success and silently stop reconciling the real object, which is worse than
	// failing loudly.
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(payload)), nil }
	// Carry the reconcile span on the request so the otelhttp transport emits a
	// child client span and injects a W3C traceparent (continuing the trace).
	req = req.WithContext(ctx)

	for k, v := range opts.Cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}

	// Ensure outbound calls are trace-instrumented. FindBy installs the debug
	// transport once before the pagination loop; wrap with otelhttp idempotently
	// so paginated pages don't stack transports. No-op when tracing is disabled.
	if _, ok := cli.Transport.(*otelhttp.Transport); !ok {
		cli.Transport = instrumentTransport(cli.Transport)
	}

	if u.SetAuth != nil {
		u.SetAuth(req)
	}

	// Let the paginator modify the request (e.g., add token).
	if err := paginator.UpdateRequest(req); err != nil {
		return Response{}, nil, fmt.Errorf("paginator failed to update request: %w", err)
	}

	start := time.Now()
	resp, err := u.do(cli, req, opts.SensitiveValues, opts.CollectionRead)
	if err != nil {
		recordOutboundCall(ctx, httpMethod, path, 0, start)
		return Response{}, nil, fmt.Errorf("making request: %w", err)
	}
	recordOutboundCall(ctx, httpMethod, path, resp.StatusCode, start)
	defer resp.Body.Close()

	getDoc, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return Response{}, nil, fmt.Errorf("operation not found: %s", httpMethod)
	}
	validStatusCodes, err := getValidResponseCode(getDoc.Responses.Codes)
	if err != nil {
		return Response{}, nil, err
	}
	// Merge any per-verb successCodes declared on the RestDefinition (see Call for rationale).
	validStatusCodes = append(validStatusCodes, opts.SuccessCodes...)

	if !HasValidStatusCode(resp.StatusCode, validStatusCodes...) {
		return Response{}, nil, &StatusError{
			StatusCode: resp.StatusCode,
			Inner:      statusCodeError(resp.StatusCode),
			Header:     resp.Header,
			// The vendor's text goes on the field, NOT into Inner: Inner is what Error() renders and
			// therefore what reaches a condition message (#433). The body is still READ either way, so
			// connection reuse is unaffected -- what changed is where it is readable from.
			BodySnippet: redactSnippet(errorBodySnippet(resp.Body), opts.SensitiveValues),
		}
	}

	// Read the response body as we need to check its content length
	// Just checking if resp.Body is nil does not work, as it can be non-nil with a zero-length body.
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return Response{}, nil, fmt.Errorf("failed to read response body: %w", err)
	}

	defer resp.Body.Close()

	// Re-wrap body otherwise it will be closed
	resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	// Allow empty body for success codes that may legitimately return no content, even if not common (no MUST NOT in RFCs, so we allow it):
	// - 200 OK: Common for DELETE, PUT, PATCH operations
	// - 201 Created: Some APIs return only Location header
	// - 202 Accepted: Common for async/fire-and-forget operations
	// - 203 Non-Authoritative Information: Transforming proxy responses
	// - 204 No Content: RFC mandates no body
	// - 205 Reset Content: RFC mandates no body
	// - 304 Not Modified: RFC mandates no body
	statusAllowsEmpty := resp.StatusCode == http.StatusOK ||
		resp.StatusCode == http.StatusCreated ||
		resp.StatusCode == http.StatusAccepted ||
		resp.StatusCode == http.StatusNonAuthoritativeInfo ||
		resp.StatusCode == http.StatusNoContent ||
		resp.StatusCode == http.StatusResetContent ||
		resp.StatusCode == http.StatusNotModified

	if len(bodyBytes) == 0 && !statusAllowsEmpty {
		return Response{}, nil, fmt.Errorf("response body is empty for a status code which requires a body: %d", resp.StatusCode)
	}

	// For status codes that allow empty bodies, return nil directly, without going through handleResponse
	if len(bodyBytes) == 0 && statusAllowsEmpty {
		return Response{
			ResponseBody: nil,
			statusCode:   resp.StatusCode,
		}, resp, nil
	}

	err = handleResponse(resp.Body, resp.Header.Get("Content-Type"), &response)
	if err != nil {
		return Response{}, nil, fmt.Errorf("handling response: %w", err)
	}

	return Response{
		ResponseBody: response,
		statusCode:   resp.StatusCode,
	}, resp, nil
}

// ExtractItemsFromResponse parses the body of an API response and extracts a list of items.
// It is designed to handle three common API response patterns for list operations:
// 1. A standard JSON array: `[{"id": 1}, {"id": 2}]`. Note: we take the first array we find in the object as we don't know the property name in advance.
// 2. An object wrapping the array: `{"items": [{"id": 1}, {"id": 2}]}`
// 3. A single object, for endpoints that don't use an array for single-item results: `{"id": 1}` (e.g. when the collection only has one item at the moment)
//
// It is a free function (not a method) because it does not depend on any UnstructuredClient state — this
// lets other packages reuse the same list-normalization logic FindBy
// uses, without needing a client instance.
// ExtractItemsFromResponse returns the collection a findby response carries.
//
// itemsPath, when non-empty, names the envelope property holding the collection (the same value the
// GENERATOR used to find the item's schema -- see oasgen-provider's unwrapFindByItems). The two must
// resolve to the same property or the CRD describes one list while this code searches another.
//
//	bare array            -> itself
//	itemsPath declared    -> that property
//	exactly one array, of scalars   -> the object itself, as a list of one: the array is a field OF the
//	                                   object (a list of tags), not the collection (#1223)
//	exactly one array, otherwise    -> decided by the DECLARED IDENTIFIERS (ExtractItemsFromResponseFor): when
//	                                   the object itself carries every one of them (and there is at least
//	                                   one) it IS the item, a list of one; else the array is the collection
//	two or more arrays    -> an error; never a guess
//	no array at all       -> the object itself, as a list of one
//
// This is the generator's unwrapFindByItems switch decided on the actual body. This entry point has no
// identifiers, so it applies only the scalar rule; findby callers use ExtractItemsFromResponseFor.
func ExtractItemsFromResponse(body interface{}, itemsPath string) ([]interface{}, error) {
	return ExtractItemsFromResponseFor(body, itemsPath, nil)
}

// ExtractItemsFromResponseFor is ExtractItemsFromResponse with the findby's declared identifiers, which decide
// the one-array-of-objects case: a resource that merely carries a child collection (a VPC and its subnets)
// is the item, and a wrapper that carries the items is not. With no identifiers there is no identity
// evidence and the array is unwrapped.
func ExtractItemsFromResponseFor(body interface{}, itemsPath string, identifiers []string) ([]interface{}, error) {
	// Case 1: The body is already a standard list (JSON array).
	if list, ok := body.([]interface{}); ok {
		return list, nil
	}

	// Case 2 and 3: The body is an object (map).
	if body == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	bodyMap, ok := body.(map[string]interface{})
	if !ok {
		// If the body is not a list or an object, it's an unexpected type.
		return nil, fmt.Errorf("unexpected response type: %T", body)
	}
	if len(bodyMap) == 0 {
		return []interface{}{}, nil
	}

	// A declared itemsPath is authoritative. If it does not resolve to an array, that is an error rather
	// than a reason to look elsewhere: the author stated where the collection is, and quietly searching
	// somewhere else would hide a wrong statement behind a plausible-looking result.
	if itemsPath != "" {
		raw, found, err := valueAtPath(bodyMap, itemsPath)
		if err != nil {
			return nil, fmt.Errorf("itemsPath %q: %w", itemsPath, err)
		}
		if !found {
			return nil, fmt.Errorf("itemsPath %q is not present in the findby response", itemsPath)
		}
		list, isList := raw.([]interface{})
		if !isList {
			return nil, fmt.Errorf("itemsPath %q resolves to %T, not an array", itemsPath, raw)
		}
		return list, nil
	}

	// Case 2: the body is an envelope carrying the collection in a property.
	//
	// This used to be "the first value that is a list" while ranging bodyMap -- and Go RANDOMISES map
	// iteration order, so an envelope with two arrays ({"data": [...], "included": [...]} is plain
	// JSON:API) searched a different one on different reconciles. It read as a sensible default and
	// behaved as a coin flip, and losing the toss means findby reports not-found, which the reconciler
	// acts on by CREATING a duplicate. One array is unambiguous; more than one is a question only the
	// author can answer (#110).
	var names []string
	for k, v := range bodyMap {
		if _, isList := v.([]interface{}); isList {
			names = append(names, k)
		}
	}
	sort.Strings(names) // stable message; map order is not an ordering
	switch len(names) {
	case 0:
		// Case 3: no list inside the object, so the object itself is the single item -- e.g. `{"id": 1}`.
		return []interface{}{bodyMap}, nil
	case 1:
		list := bodyMap[names[0]].([]interface{})
		if len(list) > 0 && allScalarItems(list) {
			return []interface{}{bodyMap}, nil
		}
		if bodyCarriesEveryIdentifier(bodyMap, identifiers) {
			return []interface{}{bodyMap}, nil
		}
		return list, nil
	default:
		return nil, fmt.Errorf(
			"findby response is an envelope with %d array properties (%s), so which one holds the collection "+
				"cannot be determined; declare itemsPath on the findby verb to say which",
			len(names), strings.Join(names, ", "))
	}
}

// allScalarItems reports whether no element is an object, an array or null.
func allScalarItems(list []interface{}) bool {
	for _, el := range list {
		switch el.(type) {
		case map[string]interface{}, []interface{}, nil:
			return false
		}
	}
	return true
}

// bodyCarriesEveryIdentifier reports whether every declared identifier resolves to a non-null value in body.
// False for an empty list: "every identifier is present" over nothing is vacuously true, and would claim the
// envelope for every identifier-less kind.
func bodyCarriesEveryIdentifier(body map[string]interface{}, identifiers []string) bool {
	if len(identifiers) == 0 {
		return false
	}
	for _, id := range identifiers {
		raw, found, err := valueAtPath(body, id)
		if err != nil || !found || raw == nil {
			return false
		}
	}
	return true
}

// valueAtPath resolves a dotted path in a decoded JSON object, using the same dialect as
// async.poll.statusPath, fieldMapping and the pagination body paths.
func valueAtPath(body map[string]interface{}, path string) (interface{}, bool, error) {
	segs, err := pathparsing.ParsePath(path)
	if err != nil || len(segs) == 0 {
		return nil, false, fmt.Errorf("not a valid path: %v", err)
	}
	raw, found, err := unstructured.NestedFieldNoCopy(body, segs...)
	if err != nil {
		return nil, false, err
	}
	return raw, found, nil
}

// findItemInList iterates through a slice of items and checks if any of them
// match the identifiers of the local resource.
//
// IT NO LONGER SWALLOWS A COMPARISON ERROR (#439). The previous body was:
//
//	isMatch, err := u.isItemMatch(itemMap)
//	if err != nil {
//	    // For now, we log the error and continue searching.
//	    // log.Printf("error matching item: %v", err) // Optional: for debugging
//	    continue
//	}
//
// The log the comment describes was commented out, so the error reached nothing at all -- not a log, not a
// condition, not the caller -- and the item silently counted as "not a match". isInResource does return
// errors, three of them (clienttools.go: a nil Resource, and a failed path lookup in spec or in status),
// all structural rather than data-dependent.
//
// WHY PROPAGATING IS SAFE FOR THE KINDS THAT RELY ON NEVER MATCHING, which is the reason the larger
// reclassification in #439 was withdrawn: an identifier merely ABSENT from a response item is not an
// error. It takes the `!found` path and `continue`s, exactly as before. A findby-only kind whose declared
// identifier is not a field on the listed items still never matches, still reports not-exists, and still
// gets its create -- because no error is produced on that path. Only a structurally broken lookup changes
// behaviour, and for that one "nothing matched" was never the truthful answer.
func (u *UnstructuredClient) findItemInList(items []interface{}) (map[string]interface{}, bool, *OrMatchReport, error) {
	// Accumulators rather than an early return: see the comment on the isMatch branch below.
	var first map[string]interface{}
	var firstReport *OrMatchReport
	matched := 0
	if len(items) == 0 {
		return nil, false, nil, nil
	}

	for _, item := range items {
		itemMap, ok := item.(map[string]interface{})
		if !ok {
			// Skip any elements in the list that are not JSON objects.
			continue
		}

		// Delegate the matching logic for a single item to a dedicated helper.
		//
		// report is the basis of THIS item's match and is kept only for the item actually returned: the
		// basis of a match that did not happen is not a diagnostic, and the items skipped before it were
		// rejected outright rather than adopted on a subset.
		isMatch, report, err := u.isItemMatch(itemMap)
		if err != nil {
			// Propagated, not discarded. A comparison that failed structurally did not establish that
			// this item is a different resource, and "nothing matched" is the one answer a caller may act
			// on by CREATING (#371).
			return nil, false, nil, fmt.Errorf("matching a list item against the resource's identifiers: %w", err)
		}

		// EVERY item is examined, because "exactly one matched" cannot be known from the first match.
		//
		// This loop used to return on the first match and never look further. That made the function
		// unable to express ambiguity at all: with two vendor items matching the declared identifiers,
		// item 1 was adopted, reported Synced=True, and DELETED with the CR -- which is #444, measured on
		// a live cluster on a resource the CR did not own.
		//
		// The caller that makes this load-bearing is the runtime's existence gate: it TRUSTS a true
		// answer, marks the create succeeded, and on a deleting object proceeds straight to Delete. So
		// "the first thing that looked right" is a delete authorisation.
		//
		// WHAT IS DELIBERATELY NOT CHANGED: which items match. The policy stays OR by default and
		// isItemMatch is untouched, so every list that matches exactly one item behaves exactly as before
		// -- that is every working configuration. Only the ambiguous case changes, and its current
		// behaviour is a coin flip between the right object and someone else's.
		if isMatch {
			matched++
			if matched > 1 {
				return nil, false, nil, fmt.Errorf("findby matched %d or more items on the declared identifiers (%v); "+
					"exactly one is required, because acting on a list that identifies several resources would adopt "+
					"and later delete one the resource does not own. If this appeared after an upgrade, an earlier "+
					"version could not match this kind at all and may have created a duplicate on each reconcile; "+
					"delete all but the intended one", matched, u.IdentifierFields)
			}
			first, firstReport = itemMap, report
		}
	}

	if matched == 1 {
		return first, true, firstReport, nil
	}

	// Return false if no match was found in the entire list.
	return nil, false, nil, nil
}

// OrMatchReport records that an adoption was decided by an OR identifier policy on a STRICT SUBSET of the
// declared identifiers.
//
// Under OR, isItemMatch returns on the FIRST identifier whose value agrees, so exactly one identifier is
// ever responsible for an adoption. With two or more identifiers declared, every OR match is therefore
// decided on a subset, and the identifiers declared after the matching one were never looked at. When one
// of those is the discriminating identifier -- the name, behind a shared non-unique field -- the controller
// adopts a DIFFERENT vendor object than the CR names, reports Synced=True against it, and then deletes it.
// That is measured, not hypothetical (#444).
//
// THIS IS DIAGNOSTIC OUTPUT ONLY. It describes a decision the matcher has already taken and does not
// influence which item is returned, or whether a match is reported, in any case. OR remains the default
// when identifiersMatchPolicy is omitted; making the narrow basis visible is the non-breaking half of
// #444, and flipping that default is not part of it.
type OrMatchReport struct {
	// MatchedIdentifier is the one identifier whose value agreed, and therefore the whole basis of the
	// adoption.
	MatchedIdentifier string
	// NotConsulted are the identifiers declared AFTER MatchedIdentifier. OR returned before reaching
	// them, so they were never compared at all: their agreement is UNKNOWN, not established. This is the
	// field that matters -- a disagreement hiding in here is the data-loss case.
	//
	// Empty when the match landed on the last declared identifier. That is still a subset match: the
	// earlier ones were consulted and did not agree.
	NotConsulted []string
	// AbsentFromItem are identifiers consulted before the match that the response item did not carry (or
	// whose lookup ran into a non-object on the way, which the matcher treats identically). Free to
	// record, since the OR loop already separates this branch from the next one.
	AbsentFromItem []string
	// PresentButDiffering are identifiers consulted before the match that the item did carry, with a value
	// that disagreed with the CR's.
	PresentButDiffering []string
	// Unparseable are identifiers whose declared path does not parse. The matcher skips them without
	// comparing anything, so they are neither absent nor differing; kept apart rather than misfiled into
	// one of those, which would make that field's claim false.
	Unparseable []string
}

// Declared is the number of identifiers the CR declared, which is the denominator the matched identifier
// is one of.
func (r *OrMatchReport) Declared() int {
	if r == nil {
		return 0
	}
	return 1 + len(r.NotConsulted) + len(r.AbsentFromItem) + len(r.PresentButDiffering) + len(r.Unparseable)
}

// isItemMatch checks if a single item (from an API response) matches the local resource
// by comparing all configured identifier fields.
// The match logic can be either "AND" (all identifiers must match) or "OR" (any identifier matches).
// Default is "OR" if not specified.
// The second return value is an OrMatchReport, non-nil ONLY for an OR match over a strict subset. It is
// diagnostic and carries no control-flow meaning: the bool and the error are exactly what they were.
func (u *UnstructuredClient) isItemMatch(itemMap map[string]interface{}) (bool, *OrMatchReport, error) {
	// An INVALID value cannot actually arrive here: identifiersMatchPolicy is declared with a kubebuilder
	// Enum=AND;OR validation (oasgen-provider apis/restdefinitions/v1alpha1/types.go -- the marker form is
	// deliberately not spelled out, so a grep for API markers does not get a false hit from this module,
	// which carries none), and that enum reaches both the generated CRD and the chart's copy, so the
	// apiserver rejects anything but AND or OR at admission. The `default:` branch at the bottom of the switch is therefore
	// UNREACHABLE, and its error message names a case that cannot occur -- do not read it as evidence
	// that a typo'd policy silently becomes OR. It cannot: the manifest is refused.
	//
	// The normalization stays as defence in depth, for a value arriving from somewhere that is not the
	// apiserver. It is just not a path anyone can currently drive. Two readers reached the opposite
	// conclusion from this code in one day, which is why it says so here.
	policy := strings.ToLower(u.IdentifiersMatchPolicy)
	if policy == "" || (policy != "and" && policy != "or") {
		policy = "or" // Default to "or" if not specified or invalid
	}

	// If no identifiers are specified, no match is possible.
	if len(u.IdentifierFields) == 0 {
		// TODO: probably warning or error log
		return false, nil, nil
	}

	switch policy {
	case "and":
		// AND Logic: Return false on the first failed match.
		for _, ide := range u.IdentifierFields {
			pathSegments, err := pathparsing.ParsePath(ide)
			if err != nil || len(pathSegments) == 0 {
				continue
			}

			val, found, err := unstructured.NestedFieldNoCopy(itemMap, pathSegments...)
			if err != nil || !found {
				// If any identifier is missing, it's not an AND match.
				return false, nil, nil
			}

			ok, err := u.isInResource(u.IdentifierComparison, val, pathSegments...)
			if err != nil {
				// A hard error during comparison should be propagated up.
				return false, nil, err
			}
			if !ok {
				// If any identifier does not match, it's not an AND match.
				return false, nil, nil
			}
		}

		// If the loop completes, it means all identifiers matched (AND logic succeeded). NO report: an AND
		// match consulted every declared identifier by construction, so its basis is never a subset.
		return true, nil, nil
	case "or":
		// OR Logic (default): Return true on the first successful identifier match.
		//
		// THE CONTROL FLOW BELOW IS UNCHANGED. Every append is on a branch the loop already took, the
		// `continue`s still continue, and the return on the first agreement is still the first agreement.
		// report is write-only here and is read by no condition in this function.
		report := &OrMatchReport{}
		for i, ide := range u.IdentifierFields {

			pathSegments, err := pathparsing.ParsePath(ide)
			if err != nil || len(pathSegments) == 0 {
				report.Unparseable = append(report.Unparseable, ide)
				continue
			}

			val, found, err := unstructured.NestedFieldNoCopy(itemMap, pathSegments...)
			if err != nil || !found {
				// If field is not found or there is an error, it's not a match for this identifier, so we continue.
				report.AbsentFromItem = append(report.AbsentFromItem, ide)
				continue
			}

			ok, err := u.isInResource(u.IdentifierComparison, val, pathSegments...)
			if err != nil {
				// A hard error during comparison should be propagated up. // TODO: is this the desired behavior for OR logic?
				return false, nil, err
			}

			if ok {
				// On the first match, we can return true.
				//
				// Which identifier that was, and which ones this return is about to skip, is the whole
				// content of the report: indices above i are never reached, so their agreement is
				// unknown rather than established (#444).
				if len(u.IdentifierFields) == 1 {
					// Nothing can have gone unconsulted and the basis was the full declared set, so there
					// is no subset to report.
					return true, nil, nil
				}
				report.MatchedIdentifier = ide
				report.NotConsulted = append(report.NotConsulted, u.IdentifierFields[i+1:]...)
				return true, report, nil
			}
			report.PresentButDiffering = append(report.PresentButDiffering, ide)
		}

		// If the loop completes, no identifiers matched (OR logic failed). No match, so no adoption, so
		// nothing was decided on a subset.
		return false, nil, nil
	default:
		return false, nil, fmt.Errorf("unknown identifier match policy: %s", u.IdentifiersMatchPolicy)
	}
}

// describeContentType renders the header for a human, truncated but NOT normalised.
//
// An ABSENT header is its own fact and gets its own words: a server that sent no Content-Type at all is a
// different situation from one that sent the wrong type, and "" in the middle of a sentence reads as a
// formatting bug rather than as information.
func describeContentType(contentType string) string {
	if strings.TrimSpace(contentType) == "" {
		return "(none sent)"
	}
	const max = 120
	if len(contentType) > max {
		return contentType[:max] + "...(truncated)"
	}
	return contentType
}

func jsonToYAML(jsonData []byte) ([]byte, error) {
	// First unmarshal JSON into a generic interface
	var obj interface{}
	if err := json.Unmarshal(jsonData, &obj); err != nil {
		return nil, err
	}

	// Then marshal to YAML
	yamlData, err := rawyaml.Marshal(obj)
	if err != nil {
		return nil, err
	}

	return yamlData, nil
}

// response should be a pointer to the object where the response will be unmarshalled.
// contentType is what the SERVER labelled the body, passed in verbatim rather than parsed (issue 894).
//
// WHY IT IS A PARAMETER AND NOT PARSED HERE. A gateway's `text/html; charset=utf-8` and an API's
// `application/json;charset=UTF-8` read differently to a human, and the charset oddity -- or a missing
// space after the semicolon -- is sometimes what identifies the intermediary. Normalising to a bare media
// type throws away the part that names the culprit.
//
// DIAGNOSTIC ONLY. Nothing here rejects a body because of this header. Plenty of gateways and some
// deployments label a perfectly parseable JSON body text/plain or omit the charset, so refusing on the
// header would break working resources in order to improve an error message. A wrong guess in a message
// costs nothing; a wrong guess in a parse decision breaks a live resource.
func handleResponse(rc io.ReadCloser, contentType string, response any) error {
	if rc == nil {
		return nil
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}

	yamlData, err := jsonToYAML(data)
	if err != nil {
		// "converting JSON to YAML" NAMED THE WRONG OPERATION: the body was never JSON, so nothing was
		// converting anything. What the reader needs is what the server actually sent, which until #894
		// was available on the response and never read.
		return fmt.Errorf("the server returned Content-Type: %s, and the body did not parse as JSON: %w",
			describeContentType(contentType), err)
	}

	err = rawyaml.Unmarshal(yamlData, response)
	if err != nil {
		return fmt.Errorf("unmarshalling YAML response: %w", err)
	}
	return nil
}

type debuggingRoundTripper struct {
	Transport  http.RoundTripper
	Out        io.Writer
	PrettyJSON bool
	// RedactValues are resolved sensitive values (e.g. a secretRef-resolved secret) that must never reach
	// Out in cleartext. Every occurrence of each is replaced before writing, in BOTH directions.
	//
	// It used to be the request only. The response was dumped verbatim, so a vendor that echoes a secret
	// back put it in the log in cleartext -- measured on 0.56.0 against Keycloak, where the resource's own
	// resolved client secret appeared in a findby response (#566).
	RedactValues []string
	// SuppressResponseBody omits the response BODY from the dump, keeping the status line and the
	// (redacted) headers.
	//
	// For a collection read, redaction cannot be enough: the other items' secrets were never resolved by
	// anything, so they are not in RedactValues and no value-based rule can match them. The body is
	// therefore not written at all. See RequestConfiguration.CollectionRead.
	SuppressResponseBody bool
}

func (d *debuggingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	b, err := httputil.DumpRequestOut(req, true)
	if err != nil {
		return nil, err
	}
	b = redact(b, d.RedactValues)

	d.Out.Write(b)
	d.Out.Write([]byte{'\n'})

	if d.Transport == nil {
		d.Transport = http.DefaultTransport
	}

	resp, err := d.Transport.RoundTrip(req)
	if err != nil {
		return resp, err
	}

	// Dump the response. BOTH branches redact, and both honour SuppressResponseBody: a fix applied to
	// only one of them would close the reported case while leaving the other half leaking, and an operator
	// who turned PrettyJSON off would be no safer. The two were measured separately for that reason.
	dumpBody := req.URL.Query().Get("watch") != "true" && !d.SuppressResponseBody
	if d.PrettyJSON {
		err = d.dumpResponseWithPrettyJSON(resp, dumpBody)
		if err != nil {
			return nil, err
		}
	} else {
		b, err := httputil.DumpResponse(resp, dumpBody)
		if err != nil {
			return nil, err
		}
		// redact covers the response HEADERS too, which were previously emitted raw -- a Set-Cookie
		// session token or an echoed credential header reached the log untouched.
		b = redact(b, d.RedactValues)
		if !dumpBody && d.SuppressResponseBody {
			b = append(b, suppressedBodyNotice...)
		}
		d.Out.Write(b)
		d.Out.Write([]byte{'\n'})
	}

	return resp, nil
}

// redact replaces every occurrence of each non-empty value in values with a fixed-width placeholder, so a
// redacted dump never leaks the original length. Used to keep secretRef-resolved values out of
// verbose/debug request dumps even though they are legitimately sent to the external API.
// do sends a request under the host policy, and is the ONLY place either twin reaches the network.
//
// WHY HERE AND NOT AT THE BUILDER. The obvious place looks like APICallBuilder, which every verb goes
// through -- except that four sites call cli.Call DIRECTLY, bypassing it entirely
// (async_handler.go:74, async_requeue.go:157, dispatch.go:200, lookup_runner.go:176). A guard at the
// builder protects the paths that use the builder, which is a different set from "all paths", and
// nothing tells you when the two diverge. Enforcing at Do makes the set of guarded paths identical to
// the set of paths that send a request, by construction.
//
// WHY NOT AT THE 14 CLIENT CONSTRUCTION SITES. Fourteen edits, and site fifteen would be silently
// unguarded -- an unguarded credentialed request SUCCEEDS, so nothing would surface it. Also unnecessary:
// SetAuth fires inside these same two functions, Call and CallForPagination, so credential attachment and
// enforcement are already the same two lines apart and cannot drift.
//
// TWO CHECKS, NOT ONE. PermitsURL answers about the host the caller intends; the dialer answers about the
// address actually connected, after resolution, which is the only one a rebinding attempt cannot move. The
// first gives a clear error naming the host; the second is the guarantee.
//
// The caller's *http.Client is COPIED rather than mutated: callers construct their own and would not
// expect this to reach into it. Its Timeout is preserved; its Transport and CheckRedirect are replaced,
// because a caller-supplied Transport would bypass the dialer and is never set at any of the 14 sites.
func (u *UnstructuredClient) do(cli *http.Client, req *http.Request, sensitive []string, collectionRead bool) (*http.Response, error) {
	if err := u.HostPolicy.PermitsURL(req.URL); err != nil {
		return nil, err
	}
	timeout := DefaultRequestTimeout
	if cli != nil && cli.Timeout > 0 {
		timeout = cli.Timeout
	}

	// THE WHOLE TRANSPORT STACK IS COMPOSED HERE, and it has to be, because the alternative was a hole.
	//
	// The debug round-tripper used to wrap the CALLER's transport in Call and FindBy and assign it back
	// onto the caller's client. That made cli.Transport non-nil, so the request went out on it instead of
	// on the policy's -- and enabling krateo.io/connector-verbose silently bypassed the resolved-address
	// and per-hop redirect checks. In the one configuration an operator turns on when something is
	// already wrong. Both wrapping sites are gone and the layering lives here instead.
	//
	// Base: the policy's guarded transport. A caller-supplied one replaces it ONLY because that means a
	// test mock, which never dials -- guarding a request that never leaves the process is pointless, while
	// replacing the mock would break a legitimate technique. The URL check above runs either way, and a
	// test asserts no production site supplies one.
	base := u.HostPolicy.Transport()
	if cli != nil && cli.Transport != nil {
		base = cli.Transport
	}
	if u.Debug {
		// Wrapping the base, so the dialer stays underneath whatever is printing.
		base = &debuggingRoundTripper{
			Transport:            base,
			Out:                  os.Stdout,
			PrettyJSON:           u.PrettyJSON,
			RedactValues:         sensitive,
			SuppressResponseBody: collectionRead,
		}
	}

	// The caller's client is COPIED, never mutated: callers construct their own at all 14 sites and would
	// not expect this to reach into one. Only the Timeout is taken from it.
	return (&http.Client{
		Timeout:       timeout,
		Transport:     base,
		CheckRedirect: u.HostPolicy.CheckRedirect,
	}).Do(req)
}

// DefaultRequestTimeout bounds every external request whose caller did not set its own Timeout, which
// is every CRUD and dispatch call site: they all construct a bare &http.Client{}, so this is the
// effective timeout for create, update, delete, get, findby and dispatch.
//
// SETTABLE, and the reason it had to become settable is a test nobody could run. A consumer wanting to
// measure what happens when a vendor COMMITS a create and the response never arrives had no way to
// produce that state without inventing a proxy or a sidecar -- the 30s default is far longer than any
// real POST, and nothing could shorten it. A timeout below the vendor's latency is the one injection
// point that needs no new component, and refusing to provide it would have left the measurement to
// something hand-built and unreviewable.
//
// A CALLER'S OWN Timeout STILL WINS, which is why this is a default rather than a cap. The async poll
// (async.RequestTimeout) and the lookup runner (lookupRequestTimeout) set their own deliberately, and
// a cap would silently shorten them.
//
// A PACKAGE VAR, SET ONCE AT STARTUP, and the alternative is worth stating rather than leaving implied.
// The tidy shape would be a field on UnstructuredClient threaded from main through NewHandler,
// newClientSet and five call sites -- which is how prettyJSONDebug and hostPolicyCfg are carried. It is
// not done that way because this value is a single process-wide operator setting with no per-client
// meaning, and the two existing timeouts it sits beside (async.RequestTimeout, lookupRequestTimeout)
// are already package-level. It is assigned in main() before any client exists and never again; a
// second writer would be a data race and there is no legitimate reason for one.
var DefaultRequestTimeout = 30 * time.Second

// credentialHeaders are redacted from a verbose dump BY NAME, whatever their value.
//
// Value-based redaction can only hide values it was told about, and RedactValues is populated solely
// from secretRef-resolved fields. A bearer token supplied through the resource's own Configuration is
// applied straight to the request by SetAuth and never registered, so `Authorization: Bearer <token>`
// was written to pod logs in cleartext whenever krateo.io/connector-verbose was on -- handing the
// configuration's credential to anyone who can read logs. Reported from a live cluster.
//
// A header whose job is to carry a credential does not need to be recognised by value to be known
// dangerous. Redact it structurally, so a credential nobody registered is still covered.
// IsCredentialHeader reports whether name is one of the headers whose JOB is to carry a credential,
// case-insensitively.
//
// It reads the SAME list that drives log redaction, deliberately. The list and the refusal cannot drift
// apart if there is only one list -- and if a tenth credential header is ever added for redaction, the
// refusal gains it in the same commit.
//
// The caller that needs this is processFields, which populates a header from the CR spec (#305). Without
// the check, a credential could be written into the main CR spec in cleartext: measured against a test
// server with the refusal removed, `server saw X-Api-Key="s3cret" from the CR SPEC`. That is WIDER read
// access than a Secret -- anyone with get on the CR -- and RedactValues does not cover it, since that is
// populated solely from secretRef, so only this by-name list catches it in a verbose dump.
//
// `Authorization` itself is covered twice over already (the generator skips *authorization* header
// params, and SetAuth overwrites after opts.Headers) -- but the generator's skip matches only
// *authorization* and not the other eight names, and RDC must not trust the CRD it is handed.
func IsCredentialHeader(name string) bool {
	for _, h := range credentialHeaders {
		if strings.EqualFold(name, h) {
			return true
		}
	}
	return false
}

var credentialHeaders = []string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"Set-Cookie",
	"X-Api-Key",
	"Api-Key",
	"X-Auth-Token",
	"X-Amz-Security-Token",
	"Private-Token",
}

// credentialHeaderRe matches "<Header-Name>: <rest of line>", case-insensitively and per line.
var credentialHeaderRe = regexp.MustCompile(`(?im)^(` + strings.Join(credentialHeaders, "|") + `):[ \t]*.*$`)

// wireForms returns v together with every form v takes once something on the way to the wire has
// encoded it.
//
// redact compares TEXT, so the text it is given must be the text that will be in the dump. A value is
// not always dumped as it was resolved: whatever encodes it on the way to the wire decides its final
// bytes, and a comparison against the pre-encoding form cannot match them. A value made only of
// characters no encoder touches is its own encoded form, so that case needs nothing extra -- the forms
// below are what the remaining values become.
//
// The rule is not new, only newly applied one layer lower. builder.TestTransformedSecretIsStillRedacted
// already requires the jq-TRANSFORMED value to be registered next to the raw one, on the grounds that
// "the TRANSFORMED secret is what goes on the wire, so it must be redacted too -- otherwise logging
// hides the credential and prints its encoding, which is worse than not redacting at all". Encoding is
// simply the last transform before the wire, and the only one that rule had never been extended to.
//
// What stands between a resolved value and a dumped request or response:
//
//   - a JSON string encoder, for every body. A value whose own text is JSON --
//     {"value":"...","salt":"..."} -- is carried as a JSON string INSIDE JSON, so each of its quotes
//     arrives backslash-escaped. Which encoder depends on the direction, and they disagree; see the
//     loop below. strconv.Quote is not one of them: it escapes by Go's rules, not JSON's.
//   - url.PathEscape, for an inPath parameter.
//   - url.QueryEscape, reached through url.Values.Encode, for an inQuery parameter.
//
// A value needing no encoding yields only itself, so the common case adds no comparisons at all.
//
// This is not closed-ended in the response direction, and it cannot be: the forms below are the
// conventions real encoders use, not a proof that no encoder produces another (one that escapes every
// non-ASCII rune as \uXXXX would need a further form). Enumerating a value's encodings is the right
// answer for the REQUEST direction, where we own the encoder. For a value a vendor echoes back, the
// structural answer is not to dump the body at all -- see SuppressResponseBody, which is what a
// collection read already does for exactly this reason.
func wireForms(v string) []string {
	if v == "" {
		return nil
	}
	out := []string{v}
	add := func(s string) {
		if s == "" {
			return
		}
		for _, have := range out {
			if have == s {
				return
			}
		}
		out = append(out, s)
	}
	// Both JSON escapings, and each with an escaped solidus.
	//
	// The two directions are encoded by different programs. A REQUEST body is written by encoding/json
	// here, which escapes <, > and & as \u003c, \u003e and \u0026. A RESPONSE body is written by the
	// VENDOR, and most encoders do not do that: Jackson leaves those three alone, and several emit "/"
	// as "\/", which is legal JSON and far from exotic -- base64 is full of slashes, so a salt or a hash
	// very often contains one. redact reads both directions through this one function, so both
	// conventions must be covered or a value echoed back by the vendor still passes.
	for _, htmlEscape := range []bool{true, false} {
		e, ok := jsonStringBody(v, htmlEscape)
		if !ok {
			continue
		}
		add(e)
		add(strings.ReplaceAll(e, "/", `\/`))
	}
	add(url.PathEscape(v))
	add(url.QueryEscape(v))
	return out
}

// jsonStringBody encodes v as a JSON string and returns it WITHOUT the surrounding quotes, because a
// body carries the escaped text, not the quoted literal.
//
// htmlEscape selects between the two conventions described in wireForms. json.Marshal is not used
// because it cannot be asked to leave <, > and & alone.
func jsonStringBody(v string, htmlEscape bool) (string, bool) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(htmlEscape)
	if err := enc.Encode(v); err != nil {
		return "", false
	}
	s := strings.TrimRight(buf.String(), "\n") // Encode appends a newline
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", false
	}
	return s[1 : len(s)-1], true
}

func redact(b []byte, values []string) []byte {
	forms := make([]string, 0, len(values))
	for _, v := range values {
		forms = append(forms, wireForms(v)...)
	}
	// Longest first. An encoded form usually CONTAINS the raw value or shares a prefix with it, so
	// replacing a shorter form first can cut a longer one apart and leave the remainder behind, while
	// the marker it left in the log reads as though the replacement had succeeded.
	sort.SliceStable(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) })
	for _, f := range forms {
		if f == "" {
			continue
		}
		b = bytes.ReplaceAll(b, []byte(f), []byte("***REDACTED***"))
	}
	// Then by header name. Value-based redaction above still matters: it reaches secrets in a BODY,
	// which no header rule can.
	b = credentialHeaderRe.ReplaceAll(b, []byte("$1: ***REDACTED***"))
	return b
}

// dumpResponseWithPrettyJSON dumps the HTTP response with pretty-printed JSON body if applicable
func (d *debuggingRoundTripper) dumpResponseWithPrettyJSON(resp *http.Response, dumpBody bool) error {
	if resp == nil {
		return fmt.Errorf("response is nil")
	}

	// Dump status line and headers first
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s\r\n", resp.Proto, resp.Status)
	resp.Header.Write(&b)
	b.WriteString("\r\n")

	if !dumpBody || resp.Body == nil {
		// No body to dump. The headers still go through redact.
		out := redact(b.Bytes(), d.RedactValues)
		if d.SuppressResponseBody {
			out = append(out, suppressedBodyNotice...)
		}
		d.Out.Write(out)
		d.Out.Write([]byte{'\n'})
		return nil
	}

	// Read the body
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response body: %w", err)
	}

	// Close the original body and replace it with a new reader so the response can still be read
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

	// Check if the body is JSON and pretty-print it
	prettyBody, isJSON := tryPrettyPrintJSON(bodyBytes)
	if isJSON {
		b.Write(prettyBody)
	} else { // Fallback
		// Not JSON or invalid JSON, write as-is
		b.Write(bodyBytes)
	}

	b.WriteString("\r\n")
	d.Out.Write(redact(b.Bytes(), d.RedactValues))
	d.Out.Write([]byte{'\n'})

	return nil
}

// suppressedBodyNotice replaces a collection response's body in a verbose dump. It states the REASON
// rather than only the fact: a reader who finds a body missing and no explanation will reasonably assume
// the response was empty, which is a different and misleading diagnosis.
var suppressedBodyNotice = []byte("<body omitted: this is a collection read, and a collection response " +
	"may carry other objects' secrets that no value-based redaction can match -- see issue 566>\r\n")

// tryPrettyPrintJSON attempts to pretty-print JSON. Returns the formatted bytes and true if successful.
func tryPrettyPrintJSON(data []byte) ([]byte, bool) {
	// Quick check: if empty or doesn't start with { or [, it's not JSON
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		// Empty body
		return data, false
	}

	firstChar := trimmed[0]
	if firstChar != '{' && firstChar != '[' {
		// Not JSON
		return data, false
	}

	// Try to unmarshal to verify it's valid JSON
	var jsonData interface{}
	if err := json.Unmarshal(data, &jsonData); err != nil {
		// Not valid JSON
		return data, false
	}

	// Pretty-print with 2-space indentation
	prettyJSON, err := json.MarshalIndent(jsonData, "", "  ")
	if err != nil {
		// Marshaling failed (shouldn't happen if unmarshal succeeded, but be safe)
		return data, false
	}

	return prettyJSON, true
}

// TODO: to be re-enabled when libopenapi-validator is stable
// Validate delegates the request validation to the underlying validator.
//func (u *UnstructuredClient) Validate(req *http.Request) (bool, []error) {
//	if u.Validator == nil {
//		// If no validator is configured, assume the request is valid.
//		return true, nil
//	}
//	return u.Validator.ValidateRequest(req)
//}
