package restclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	pathutil "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	stringset "github.com/krateo-platformops/rest-dynamic-controller/internal/text"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	fgetter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/filegetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pagination"
	"github.com/pb33f/libopenapi"
	"github.com/pb33f/libopenapi/datamodel/high/base"
	v3 "github.com/pb33f/libopenapi/datamodel/high/v3"
	orderedmap "github.com/pb33f/libopenapi/orderedmap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// TODO: to be re-enabled when libopenapi-validator is stable
// Validator defines the interface for request validation.
//type Validator interface {
//	ValidateRequest(req *http.Request) (bool, []error)
//}

type APICallType string

// buildPath assembles the request URL from the server base URL, the OAS path template, the path
// parameters and the query parameters. Every caller (see builder.BuildCallConfig) supplies RAW values —
// straight out of the CR spec/status, a fieldMapping or a static per-verb query — so this function owns
// percent-encoding, and must apply it EXACTLY ONCE.
//
// Path parameters are escaped here, with url.PathEscape; the later url.Parse(parsed.String())
// round-trip preserves that escaped form in RawPath rather than re-encoding it, so one pass is all
// they get. Query parameters are NOT escaped here: url.Values.Encode() below escapes both key and
// value. Escaping them here as well would percent-encode the '%' of the first pass, so a git ref
// "builder/sock-shop" would leave as "builder%252Fsock-shop" and the upstream API would look up a
// ref literally named "builder%2Fsock-shop" and 404.
// tempDirPrefix names the per-call temp directory BuildClient creates and removes. It is a named constant
// so that a rename is a COMPILE error in the test that counts these directories -- that test previously
// duplicated the literal, and a mutation showed the duplicate made its own control unable to notice a
// rename: the control created its probe directory with the same copy it was checking (#1063).
const tempDirPrefix = "rest-dynamic-controller-"

func buildPath(baseUrl string, path string, parameters map[string]string, query map[string]string) *url.URL {
	for key, param := range parameters {
		param = url.PathEscape(param)
		path = strings.Replace(path, fmt.Sprintf("{%s}", key), param, 1)
	}

	params := url.Values{}
	for key, param := range query {
		params.Add(key, param) // raw: params.Encode() below does the single escaping pass
	}

	parsed, err := url.Parse(baseUrl)
	if err != nil {
		return nil
	}

	// Remove trailing slash from base path if present
	parsed.Opaque = "//" + pathutil.Join(parsed.Host, parsed.Path, path)
	parsed.RawQuery = params.Encode()
	parsed, err = url.Parse(parsed.String())
	if err != nil {
		return nil
	}
	return parsed
}

func getValidResponseCode(codes *orderedmap.Map[string, *v3.Response]) ([]int, error) {
	var validCodes []int
	for code := codes.First(); code != nil; code = code.Next() {
		icode, err := strconv.Atoi(code.Key())
		if err != nil {
			return nil, fmt.Errorf("invalid response code: %s", code.Key())
		}
		if icode >= 200 && icode < 300 {
			validCodes = append(validCodes, icode)
			// return icode, nil
		}
	}
	return validCodes, nil
}

type UnstructuredClientInterface interface {
	ValidateRequest(httpMethod string, path string, parameters map[string]string, query map[string]string, headers map[string]string, cookies map[string]string) error
	// ApplyVendorRequiredDefaults fills a parameter the vendor declared `required` WITH a `default` that
	// nothing else supplied. On the contract rather than the concrete type because the dry-run
	// addressability check holds this interface, and a dry run that skipped the defaults would answer a
	// different question from the request it is predicting.
	ApplyVendorRequiredDefaults(httpMethod, path string, parameters, query, headers, cookies map[string]string) []AppliedDefault
	RequestedBody(httpMethod string, path string) (bodys stringset.StringSet, err error)
	RequestedParams(httpMethod string, path string) (parameters, query, headers, cookies stringset.StringSet, err error)
	// UpdatableBodyPaths belongs here with its siblings above: it is document introspection, and a caller
	// holding the interface needs it for compareScope "updatable". It was reachable only through the
	// concrete type, which forced Observe to hold one, which is what stood in the way of resolving a
	// client per verb (#220).
	UpdatableBodyPaths(httpMethod string, path string) ([]string, error)
	// SetTypedArrayPaths belongs here for exactly the reason UpdatableBodyPaths does: it is document
	// introspection that a caller holding the interface needs, in this case to know which arrays the
	// document declares as sets so the drift comparison does not report a reordered set as drift (#617).
	SetTypedArrayPaths(httpMethod string, path string) ([]string, error)
	// ListMapKeyPaths is here for the same reason: it answers a question about the DOCUMENT, and the
	// comparison needs it at the same moment it needs the set-typed paths.
	ListMapKeyPaths(httpMethod string, path string) (map[string][]string, error)
	// ExactMapPaths is the third of this family and is read the same way: the dot-notation paths of
	// maps the document declares as wholly owned by the custom resource, so a remote key the CR does
	// not name is drift (issue 1305).
	ExactMapPaths(httpMethod string, path string) ([]string, error)
	FindBy(ctx context.Context, cli *http.Client, path string, conf *RequestConfiguration, findByAction *getter.VerbsDescription) (Response, error)
	Call(ctx context.Context, cli *http.Client, path string, conf *RequestConfiguration) (Response, error)
	// WalkPaginated is here because a caller holding the interface needs it: the dispatch correlation
	// observe reads a collection page by page looking for one item, which is the same walk FindBy runs
	// with a different predicate. Reachable only through the concrete type, it would have forced a second
	// copy of the loop -- and this loop's three-valued verdict must never collapse, because only
	// Exhausted may become a 404 and the reconciler creates on 404.
	WalkPaginated(ctx context.Context, cli *http.Client, path string, opts *RequestConfiguration, paginator pagination.Paginator, itemsPath string, verb *getter.VerbsDescription, label string, match PageMatchFunc) (Response, error)

	// CollectPaginated reads EVERY page of a collection and returns the pages joined into one body, for a
	// 'get' that mirrors a collection. It is deliberately NOT a mode of WalkPaginated: the two disagree at
	// every terminal point -- a findby stops at the first match and turns the end of the collection into a
	// synthesised 404, where this one reads on and treats the end as success, zero items included.
	CollectPaginated(ctx context.Context, cli *http.Client, path string, opts *RequestConfiguration, getAction *getter.VerbsDescription) (Response, error)
	// ServerURL is the EXTERNAL endpoint this client calls -- the document's servers[0].url. Here for the
	// same reason UpdatableBodyPaths is: it was reachable only through the concrete type, and the C8
	// audit emitter needs it from a caller holding the interface (#253).
	//
	// It must identify the VENDOR, not the document: clientInfo.URL is a configmap:// path and names
	// nothing reachable, so it would be the wrong value for server.address even though it is the one
	// closest to hand.
	//
	// Returns the full URL. audit.Emit reduces it to host[:port], dropping scheme, userinfo, path, query
	// and fragment -- centrally, so no caller has to remember that a vendor path routinely carries an
	// identifier and at least one carries a token-shaped segment.
	ServerURL() string
	// PolicyDigest fingerprints the effective endpoint host policy of THIS client (operator allowlist plus
	// this document's hosts). A recorded create refusal is stamped with it so Observe can tell that the
	// policy has since changed (#1115).
	PolicyDigest() string
	//Validate(req *http.Request) (bool, []error) // TODO: to be re-enabled when libopenapi-validator is stable (to be renamed to ValidateRequest)
}

// IdentifierComparisonCaseFold is the identifierComparison value that makes findby match identifier
// strings case-insensitively. Anything else, including empty, is the exact comparison.
const IdentifierComparisonCaseFold = "caseFold"

type UnstructuredClient struct {
	IdentifierFields       []string
	IdentifiersMatchPolicy string
	// IdentifierComparison is the findby verb's identifierComparison: "caseFold" or empty/"exact". It is
	// carried here only because isItemMatch has no other way to receive it (the same reason as
	// IdentifiersMatchPolicy); isItemMatch passes it to isInResource as an explicit argument.
	IdentifierComparison string
	Resource             *unstructured.Unstructured
	//Doc                   libopenapi.Document         // Parsed OpenAPI document by libopenapi, needed for http request validation. TODO: to be re-enabled when libopenapi-validator is stable
	DocScheme  *libopenapi.DocumentModel[v3.Document] // OpenAPI document model (high-level)
	Server     string
	Debug      bool
	PrettyJSON bool
	SetAuth    func(req *http.Request)
	// HostPolicy decides whether a CREDENTIALED request may reach its destination (#379). Never nil
	// after BuildClient, and a nil one REFUSES rather than permits -- an unguarded credentialed request
	// succeeds, so failing open would be invisible.
	HostPolicy *hostpolicy.Policy
	// DiscardedServerURLs holds the document server URLs that could not be parsed and are therefore
	// ABSENT from HostPolicy's permitted set. Non-fatal by design -- one malformed `servers:` entry must
	// not make a whole kind unreconcilable -- but it must not be silent either, which is what it was
	// until #403. The layer that has a logger reads this and says so; nothing in this package logs.
	DiscardedServerURLs []hostpolicy.Discarded
	//Validator             Validator 				    // Validator for request validation. TODO: to be re-enabled when libopenapi-validator is stable
}

type RequestConfiguration struct {
	// BuildErr records a failure that occurred while ASSEMBLING this configuration -- e.g. a
	// request-direction jq valueMapping that did not compile, failed, or returned something that cannot
	// address a URL.
	//
	// It is carried here rather than returned from BuildCallConfig because that function has nine callers,
	// and an error return is nine chances to ignore it. Every request instead passes through Call /
	// CallForPagination, which refuse outright when this is set -- one choke point that cannot be
	// forgotten. Silently sending a request whose path parameter was dropped is the failure mode this
	// exists to prevent: the URL is still syntactically valid, so the API answers 404, and the reconciler
	// acts on not-found by CREATING (#117).
	BuildErr error

	// Pruned records what the update-body prune removed while this configuration was assembled (issue 972).
	// Carried here for the same reason as BuildErr: BuildCallConfig has nine callers and a second return
	// value is nine edits. It is information for the caller that announces it; nothing on the request path
	// consults it, so it cannot change what is sent. Zero when nothing was pruned.
	Pruned PruneReport

	// Unsendable names the top-level spec fields the update has no destination for (issue 1213). Same
	// carriage and same rule as Pruned: information for the announcer, never consulted on the request path.
	Unsendable UnsendableReport

	// FindByQueryNotFilled names the query parameters a findby verb declares that a spec or status field of
	// the same name would have filled before issue 1090, and that were NOT filled because nothing supplied
	// them explicitly. Sorted; nil when none. Information for the caller that announces it: nothing on the
	// request path consults it. Carried here for the same reason as BuildErr and Pruned.
	FindByQueryNotFilled []string

	Parameters map[string]string // Path parameters
	Query      map[string]string
	Headers    map[string]string
	Cookies    map[string]string
	Body       any
	Method     string
	// SuccessCodes are additional HTTP status codes to accept as success for this call, merged with the
	// OAS-derived 2xx codes during response validation.
	SuccessCodes []int
	// TolerateCodes are HTTP status codes to treat as a successful empty response instead of an error.
	TolerateCodes []int
	// NotFoundCodes are HTTP status codes remapped to a not-found result (StatusError 404).
	NotFoundCodes []int
	// SensitiveValues are resolved values (e.g. a secretRef-resolved secret) that must never appear in
	// verbose/debug request-dump output, even though they are sent to the external API. Call/FindBy redact
	// every occurrence of these strings before writing a debug dump.
	SensitiveValues []string
	// CollectionRead marks a read that returns a COLLECTION of objects rather than the one being
	// reconciled, which makes its response body unsafe to write to a log.
	//
	// A verbose dump redacts SensitiveValues, and that covers the reconciled resource's own
	// secretRef-resolved values because they are known strings. The other items in a collection are not:
	// a findby against a list endpoint returns every object the vendor will show, and a vendor that
	// echoes secrets (Keycloak's admin client list returns every confidential client's `secret` in
	// plaintext) puts all of them in the log. No value-based redaction can reach them, because nothing
	// ever resolved them (#566).
	//
	// Set by FindBy rather than by a caller, so no call site has to remember it.
	CollectionRead bool
}

// isInResource is a method used during a "FindBy" operation.
// It compares a value from an API response with the corresponding value in the local Unstructured resource.
// It checks for the identifier's presence and correctness in 'spec' first, then falls back to checking 'status'.
// TODO: to be re-evaluated and possibly modified for potential addition of `ResponseFieldMapping` (possibly in future versions).
//
// cmpMode selects the identifier comparison and applies to BOTH the spec and the status check below. It is
// a parameter rather than read from the client so the choice is visible at each call site.
func (u *UnstructuredClient) isInResource(cmpMode string, responseValue interface{}, fieldPath ...string) (bool, error) {
	equal := comparison.DeepEqual
	if cmpMode == IdentifierComparisonCaseFold {
		equal = comparison.IdentifierEqualFold
	}
	if u.Resource == nil {
		return false, fmt.Errorf("resource is nil")
	}

	// Check 1: Look for the identifier in 'spec'.
	specPath := append([]string{"spec"}, fieldPath...)
	localValue, found, err := unstructured.NestedFieldNoCopy(u.Resource.Object, specPath...)
	if err != nil {
		return false, fmt.Errorf("error searching for identifier in spec: %w", err)
	}
	// If the field is found in the spec, we compare it.
	// If it matches, we have a definitive match and can return true.
	if found && equal(localValue, responseValue) {
		return true, nil
	}

	// Check 2: If the identifier was not found in 'spec', or if it was found but did not match,
	// we proceed to check the 'status'. This is common for server-assigned identifiers
	// and not with identifiers normally used for a findby operation.
	// Last resort check, even if it makes less sense to search for findby identifiers in 'status'.
	statusPath := append([]string{"status"}, fieldPath...)
	localValue, found, err = unstructured.NestedFieldNoCopy(u.Resource.Object, statusPath...)
	if err != nil {
		return false, fmt.Errorf("error searching for identifier in status: %w", err)
	}
	// If found in status, we compare it. This is the last chance for a match.
	if found && equal(localValue, responseValue) {
		return true, nil
	}

	// No match.
	return false, nil
}

// ValidateRequest is a method that validates the request parameters, query, headers, and cookies against the OpenAPI document.
// It checks if the required parameters are present and returns an error if any required parameter is missing.
// ServerURL implements UnstructuredClientInterface.
func (u *UnstructuredClient) ServerURL() string { return u.Server }

// PolicyDigest implements UnstructuredClientInterface.
func (u *UnstructuredClient) PolicyDigest() string { return u.HostPolicy.Digest() }

// mergeParameters returns the effective parameter set for an operation: the path item's parameters, with
// the operation's own entries overriding any that match on both `name` and `in`.
//
// Both halves of the key matter. The OpenAPI specification keys parameter identity on the pair, so a path
// item declaring `id` in `path` and an operation declaring `id` in `query` are two distinct parameters and
// neither should displace the other.
//
// A nil or empty inherited set makes this the operation's own list, so the behaviour for documents that
// declare everything at the operation level is unchanged.
func mergeParameters(inherited, own []*v3.Parameter) []*v3.Parameter {
	if len(inherited) == 0 {
		return own
	}
	type key struct{ name, in string }
	overridden := make(map[key]bool, len(own))
	for _, p := range own {
		if p != nil {
			overridden[key{p.Name, p.In}] = true
		}
	}
	merged := make([]*v3.Parameter, 0, len(inherited)+len(own))
	for _, p := range inherited {
		if p != nil && !overridden[key{p.Name, p.In}] {
			merged = append(merged, p)
		}
	}
	return append(merged, own...)
}

func (u *UnstructuredClient) ValidateRequest(httpMethod string, path string, parameters map[string]string, query map[string]string, headers map[string]string, cookies map[string]string) error {
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return fmt.Errorf("path not found: %s", path)
	}
	getDoc, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return fmt.Errorf("operation not found: %s", httpMethod)
	}
	// PATH-LEVEL PARAMETERS APPLY TO EVERY OPERATION IN THE ITEM, and we were ignoring them: pathItem was
	// fetched and then discarded, so only the operation's own block was ever examined. A document that
	// factors shared parameters up to the path item -- the idiomatic form -- presented ZERO parameters to
	// this validation, and its correct `required: true` was silently unused (#361).
	//
	// Six documents were observed in that shape, all declaring `required: true` on the path parameter, all
	// unchecked. The first diagnosis blamed vendor hygiene; the declarations were in fact present and
	// correct, and this was the reason.
	//
	// Per the specification an operation-level entry OVERRIDES an inherited one when `name` and `in` both
	// match, so the inherited set is applied first and the operation's own entries replace it.
	//
	// This is not only about {placeholders}: a `required` QUERY or HEADER parameter declared at the path
	// level was equally unvalidated.
	for _, param := range mergeParameters(pathItem.Parameters, getDoc.Parameters) {
		if param.Required != nil && *param.Required {
			if param.In == "path" {
				if _, ok := parameters[param.Name]; !ok {
					return fmt.Errorf("missing path parameter: %s", param.Name)
				}
			}
			if param.In == "query" {
				if _, ok := query[param.Name]; !ok {
					return fmt.Errorf("missing query parameter: %s", param.Name)
				}
			}
			if param.In == "header" {
				if _, ok := headers[param.Name]; !ok && !suppliedAfterValidation(param.Name) {
					return fmt.Errorf("missing header: %s", param.Name)
				}
			}
			if param.In == "cookie" {
				// A credential can be declared `in: cookie`, and this branch had NO exemption at all,
				// so such a document was refused with no escape whatsoever (#391).
				if _, ok := cookies[param.Name]; !ok && !suppliedAfterValidation(param.Name) {
					return fmt.Errorf("missing cookie: %s", param.Name)
				}
			}
		}
	}
	return nil
}

// RequestedBody is a method that returns the body parameters for a given HTTP method and path.
// resolveRequestBodyMedia picks the media type whose schema describes an operation's request body, and
// reports when it cannot.
//
// `application/json` was hardcoded at both call sites, and a miss returned a zero value with a nil error
// (#288). A document declaring `application/json-patch+json`, `application/merge-patch+json` or anything
// else therefore lost its body schema SILENTLY: no body fields were reported, the builder composed
// against nothing, compareScope "updatable" degraded -- and the request was still sent. The symptom is a
// write that succeeds while carrying a subset of what the CR asked for, which is worse than a 415.
//
// Preference order, and the reason for it:
//
//  1. `application/json` exactly -- overwhelmingly the common case, and preferring it keeps every existing
//     document resolving to precisely the schema it did before.
//  2. the SINGLE declared entry, whatever it is -- a document declaring one media type has stated
//     unambiguously which schema describes its body, so honouring it requires no guess.
//
// Deliberately NOT third: picking one of several non-JSON entries. With two or more and no JSON, which
// schema applies depends on what the caller will actually send, which this layer does not know. Guessing
// there would reintroduce exactly the silent-wrong-schema failure this function exists to remove, so it
// returns an error and lets the caller say so out loud.
func resolveRequestBodyMedia(body *v3.RequestBody) (*v3.MediaType, string, error) {
	if body == nil || body.Content == nil {
		return nil, "", nil
	}
	// A media type entry with no schema is NOT a usable answer. The previous code reached
	// bodySchema.Schema.BuildSchema() directly, and a nil Schema panics inside libopenapi -- so a
	// document declaring a body with no schema was only ever safe because the hardcoded
	// Get("application/json") happened to miss it. Surfacing that as a panic would be worse than the
	// silent return it replaced, so a schema-less entry is treated as unresolved and reported.
	hasSchema := func(mt *v3.MediaType) bool { return mt != nil && mt.Schema != nil }

	if mt, ok := body.Content.Get("application/json"); ok && hasSchema(mt) {
		return mt, "application/json", nil
	}

	var only *v3.MediaType
	var onlyName string
	n := 0
	for pair := body.Content.First(); pair != nil; pair = pair.Next() {
		n++
		only, onlyName = pair.Value(), pair.Key()
	}
	switch n {
	case 0:
		return nil, "", nil
	case 1:
		if !hasSchema(only) {
			return nil, "", nil
		}
		return only, onlyName, nil
	default:
		names := make([]string, 0, n)
		for pair := body.Content.First(); pair != nil; pair = pair.Next() {
			names = append(names, pair.Key())
		}
		sort.Strings(names)
		return nil, "", fmt.Errorf("request body declares %d media types and none is application/json (%s): "+
			"cannot determine which schema describes the body", n, strings.Join(names, ", "))
	}
}

// bodyMediaType is the media type to label a request body with, derived from the OAS operation rather than
// assumed.
//
// Both request paths previously hardcoded `Content-Type: application/json`. 0.42.0 fixed the other half of
// that pair -- resolveRequestBodyMedia made the body SCHEMA come from the declared media type instead of
// assuming JSON -- and left the header alone, which produced a state the original issue had warned about
// from the opposite direction: for a document declaring application/json-patch+json, RDC built a body that
// correctly matched the patch schema and then labelled it application/json. A strict server answers 415; a
// lenient one accepts a patch document as a plain object. Right body, wrong label, and it looks correct at
// every layer this repo can see (#288).
//
// Fixing one of a matched pair is what makes the asymmetry dangerous, regardless of which one you fix first.
//
// Returns "" when the operation declares no body, no resolvable media type, or the document cannot be read.
// The caller then falls back to application/json, which is what it did unconditionally before: an
// undiscoverable media type must not make a request unsendable, and this function is not where a malformed
// document should be reported -- RequestedBody already errors on it with the same resolver.
func (u *UnstructuredClient) bodyMediaType(httpMethod string, path string) string {
	if u.DocScheme == nil || u.DocScheme.Model.Paths == nil {
		return ""
	}
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return ""
	}
	op, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok || op.RequestBody == nil {
		return ""
	}
	_, mediaType, err := resolveRequestBodyMedia(op.RequestBody)
	if err != nil {
		return ""
	}
	return mediaType
}

// acceptMediaType is the media type to ASK FOR, derived from the OAS operation's declared 2xx responses.
//
// THE OTHER HALF OF #288, and bodyMediaType's own comment above predicted it: "fixing one of a matched pair
// is what makes the asymmetry dangerous, regardless of which one you fix first." Content-Type was the half
// that got fixed. Nothing ever set Accept, and net/http sends none by default, so RDC put a request on the
// wire with no Accept at all -- which Zendesk answers 415 to BEFORE it checks auth. Measured by zendesk-kog
// on cluster 057: every correlation.observe failing with "unexpected status: 415", 34+ events.
//
// WHY THIS IS NOT JUST THE DECLARED TYPE. Accept states what the CLIENT can parse; the OAS response media
// type states what the SERVER produces. Copying the declaration across would make RDC send
// `Accept: application/xml` for a document that declares XML -- and zendesk-kog measured Zendesk answering
// 415 to exactly that, so the unconditional rule would have created the same break on another API. RDC
// parses JSON into unstructured objects and can consume nothing else, so a non-JSON declaration is a type
// this client cannot honour, whatever the vendor says it serves.
//
// Returns "" when no 2xx response declares a JSON-compatible type, or the document cannot be read. The
// caller then falls back to application/json -- the type RDC actually parses.
func (u *UnstructuredClient) acceptMediaType(httpMethod string, path string) string {
	if u.DocScheme == nil || u.DocScheme.Model.Paths == nil {
		return ""
	}
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return ""
	}
	op, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok || op.Responses == nil || op.Responses.Codes == nil {
		return ""
	}
	// LOWEST 2xx WINS, so a document declaring both 200 and 201 is read deterministically rather than in
	// whatever order the map yields. A non-numeric key such as `default` is SKIPPED, not an error: this is
	// best-effort and an undiscoverable media type must not make a request unsendable.
	best, bestCode := "", 0
	for pair := op.Responses.Codes.First(); pair != nil; pair = pair.Next() {
		code, err := strconv.Atoi(pair.Key())
		if err != nil || code < 200 || code >= 300 {
			continue
		}
		resp := pair.Value()
		if resp == nil || resp.Content == nil {
			continue
		}
		for c := resp.Content.First(); c != nil; c = c.Next() {
			if !isAcceptableMediaType(c.Key()) {
				continue
			}
			if best == "" || code < bestCode {
				best, bestCode = c.Key(), code
			}
			break
		}
	}
	return best
}

// isAcceptableMediaType reports whether RDC can parse what this media type names.
//
// THE RULE zendesk-kog MEASURED against 11 Zendesk responses: drop parameters, then accept `*/*` or any
// type containing "json". That keeps vendor JSON -- application/vnd.github+json, application/json-patch+json
// -- which a strict equality check against "application/json" would throw away, and those are exactly the
// documents #288 was filed about.
func isAcceptableMediaType(mediaType string) bool {
	base := strings.ToLower(strings.TrimSpace(strings.SplitN(mediaType, ";", 2)[0]))
	return base == "*/*" || strings.Contains(base, "json")
}

func (u *UnstructuredClient) RequestedBody(httpMethod string, path string) (bodyParams stringset.StringSet, err error) {
	if u.DocScheme == nil || u.DocScheme.Model.Paths == nil {
		return nil, fmt.Errorf("document scheme or model is nil")
	}

	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return nil, fmt.Errorf("path not found: %s", path)
	}
	getDoc, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return nil, fmt.Errorf("operation not found: %s", httpMethod)
	}
	bodyParams = stringset.NewStringSet()
	if getDoc.RequestBody == nil {
		return nil, nil
	}
	bodySchema, _, mErr := resolveRequestBodyMedia(getDoc.RequestBody)
	if mErr != nil {
		return nil, fmt.Errorf("resolving request body media type for %s %s: %w", httpMethod, path, mErr)
	}
	if bodySchema == nil {
		// No media type carries a schema -- e.g. a text/plain body. There are genuinely no JSON fields to
		// enumerate, so an empty set is the right answer and not a silent drop. The #288 defect was a
		// schema that EXISTS under a non-JSON media type, which resolveRequestBodyMedia now returns; real
		// ambiguity comes back as an error above.
		return bodyParams, nil
	}
	schema, err := bodySchema.Schema.BuildSchema()
	if err != nil {
		return nil, fmt.Errorf("building schema for %s: %w", path, err)
	}
	populateFromAllOf(schema)

	for sch := schema.Properties.First(); sch != nil; sch = sch.Next() {
		bodyParams.Add(sch.Key())
	}

	return bodyParams, nil
}

// UpdatableBodyPaths returns the dot-notation LEAF paths that the given operation's
// application/json request body can express, e.g. ["metadata.name", "properties.default"].
//
// It exists for drift comparison. A spec field is only FIXABLE if the update verb's body
// can carry it, so comparing a field outside this set can only produce noise: the
// controller sees a difference, issues an update that cannot possibly contain the field,
// nothing changes, and the same difference is found again on the next reconcile — forever.
//
// Real example (Aruba Cloud Subnet), where the two schemas are deliberately asymmetric:
//
//	create  SubnetPropertiesDto        type, default, network, dhcp
//	update  SubnetUpdatePropertiesDto  default ONLY
//
// The server also assigns the CIDR itself for a Basic subnet, so spec.properties.network
// virtually always differs from the response — and no update can ever reconcile it.
//
// Leaf paths (not intermediate ones) are returned so the projection is precise:
// "properties.default" must be comparable while its sibling "properties.network" is not.
// Returns nil when the operation declares no JSON body, which callers must treat as
// "nothing is updatable" rather than "everything is".
func (u *UnstructuredClient) UpdatableBodyPaths(httpMethod string, path string) ([]string, error) {
	if u.DocScheme == nil || u.DocScheme.Model.Paths == nil {
		return nil, fmt.Errorf("document scheme or model is nil")
	}
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return nil, fmt.Errorf("path not found: %s", path)
	}
	op, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return nil, fmt.Errorf("operation not found: %s", httpMethod)
	}
	if op.RequestBody == nil || op.RequestBody.Content == nil {
		return nil, nil
	}
	bodySchema, _, mErr := resolveRequestBodyMedia(op.RequestBody)
	if mErr != nil {
		return nil, fmt.Errorf("resolving request body media type for %s %s: %w", httpMethod, path, mErr)
	}
	if bodySchema == nil {
		// As in RequestedBody: no schema under any media type means there are no updatable JSON paths to
		// collect, which is a true answer rather than a dropped one.
		return nil, nil
	}
	schema, err := bodySchema.Schema.BuildSchema()
	if err != nil {
		return nil, fmt.Errorf("building schema for %s: %w", path, err)
	}
	var out []string
	collectLeafPaths(schema, "", &out, 0)
	return out, nil
}

// SetTypedArrayPaths returns the dot-notation paths, within the given operation's request body, of every
// array whose schema declares `uniqueItems: true` with SCALAR items.
//
// Those arrays are sets, and a set returned by a vendor in an arbitrary order is not drift. The drift
// comparison uses this to compare exactly those arrays as multisets; every other array stays positional
// (#617). Keycloak stores a realm's `enabledEventTypes` as a Java Set and returns it in hash order, so 23
// unchanged names were reported as drift on every resync and the realm was re-PUT every three minutes.
//
// SCALAR ITEMS ONLY, because that is what can be matched by value. An array of OBJECTS needs a key to
// match elements by, which is ListMapKeyPaths below (#650) -- NOT identifiersMatchPolicy, which this
// comment used to name and which governs findby matching rather than array elements.
//
// It also matches where the CRD lands: plumbing's crdgen turns `uniqueItems` plus scalar items into
// `x-kubernetes-list-type: set`. A non-scalar array used to get only a CEL rule, which is why this
// comment once said the scalar arm was the only one declared on both sides; since #658 a document can
// declare `x-kubernetes-list-type: map` on an array of objects and have it reach the CRD, so the two
// arms are now symmetric.
//
// Mirrors UpdatableBodyPaths deliberately -- same document resolution, same media-type handling, same
// "no schema is a true answer rather than a dropped one" -- so the two cannot drift apart in how they
// find an operation's body.
func (u *UnstructuredClient) SetTypedArrayPaths(httpMethod string, path string) ([]string, error) {
	if u.DocScheme == nil || u.DocScheme.Model.Paths == nil {
		return nil, fmt.Errorf("document scheme or model is nil")
	}
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return nil, fmt.Errorf("path not found: %s", path)
	}
	op, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return nil, fmt.Errorf("operation not found: %s", httpMethod)
	}
	if op.RequestBody == nil || op.RequestBody.Content == nil {
		return nil, nil
	}
	bodySchema, _, mErr := resolveRequestBodyMedia(op.RequestBody)
	if mErr != nil {
		return nil, fmt.Errorf("resolving request body media type for %s %s: %w", httpMethod, path, mErr)
	}
	if bodySchema == nil {
		return nil, nil
	}
	schema, err := bodySchema.Schema.BuildSchema()
	if err != nil {
		return nil, fmt.Errorf("building schema for %s: %w", path, err)
	}
	var out []string
	collectSetTypedArrayPaths(schema, "", &out, 0)
	return out, nil
}

// ListMapKeyPaths returns, for every declared map-list within the given operation's request body, the
// dot-notation path of the array and the key names its elements are identified by (#650).
//
// THE TWIN OF SetTypedArrayPaths, and deliberately a mirror of it: same document resolution, same
// media-type handling, same "an operation with no request body schema is a true empty answer rather
// than a dropped one". Those three are the things that must not drift between the two, because a
// third sibling resolving operations its own way is how they come to disagree about which operation
// they are even looking at.
//
// BOTH EXTENSIONS ARE REQUIRED. `x-kubernetes-list-map-keys` without `x-kubernetes-list-type: map` is
// not a declared map-list, and honouring the keys anyway would give a half-declared document
// different comparison semantics with nothing saying so. The generator side already refuses to emit a
// malformed value rather than silently passing it through; this is the same choice at the other end.
func (u *UnstructuredClient) ListMapKeyPaths(httpMethod string, path string) (map[string][]string, error) {
	if u.DocScheme == nil || u.DocScheme.Model.Paths == nil {
		return nil, fmt.Errorf("document scheme or model is nil")
	}
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return nil, fmt.Errorf("path not found: %s", path)
	}
	op, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return nil, fmt.Errorf("operation not found: %s", httpMethod)
	}
	if op.RequestBody == nil || op.RequestBody.Content == nil {
		return nil, nil
	}
	bodySchema, _, mErr := resolveRequestBodyMedia(op.RequestBody)
	if mErr != nil {
		return nil, fmt.Errorf("resolving request body media type for %s %s: %w", httpMethod, path, mErr)
	}
	if bodySchema == nil {
		return nil, nil
	}
	schema, err := bodySchema.Schema.BuildSchema()
	if err != nil {
		return nil, fmt.Errorf("building schema for %s: %w", path, err)
	}
	out := map[string][]string{}
	collectListMapKeyPaths(schema, "", out, 0)
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// listMapKeysOf reads the two extensions off one array schema and returns the declared key names, or
// nil when this array is not a declared map-list.
//
// A BARE SCALAR IS LIFTED into a single-element list, matching what the generator does: a document
// writing `x-kubernetes-list-map-keys: name` rather than a sequence is a plausible authoring mistake,
// and the generator already normalises it rather than emitting something the apiserver would refuse.
// The two ends must agree about what that document means, or the CRD says one thing and the
// comparison does another.
func listMapKeysOf(schema *base.Schema) []string {
	if schema == nil || schema.Extensions == nil {
		return nil
	}
	typeNode := schema.Extensions.GetOrZero("x-kubernetes-list-type")
	if typeNode == nil {
		return nil
	}
	var listType string
	if err := typeNode.Decode(&listType); err != nil || listType != "map" {
		return nil
	}
	keysNode := schema.Extensions.GetOrZero("x-kubernetes-list-map-keys")
	if keysNode == nil {
		return nil
	}
	var keys []string
	if err := keysNode.Decode(&keys); err == nil && len(keys) > 0 {
		return keys
	}
	var single string
	if err := keysNode.Decode(&single); err == nil && single != "" {
		return []string{single}
	}
	return nil
}

// collectListMapKeyPaths walks a request-body schema and records every declared map-list.
//
// Shaped like collectSetTypedArrayPaths: allOf flattened at each level, depth bounded so a
// self-referential schema cannot loop, descending INTO array items so a map-list nested inside an
// array of objects is found, and emitting item paths with NO index segment because the comparison
// strips numeric segments from the runtime path before looking one up.
func collectListMapKeyPaths(schema *base.Schema, prefix string, out map[string][]string, depth int) {
	if schema == nil || depth > 20 {
		return
	}
	populateFromAllOf(schema)

	if len(schema.Type) > 0 && schema.Type[0] == "array" {
		if schema.Items == nil || schema.Items.N != 0 {
			return
		}
		items, err := schema.Items.A.BuildSchema()
		if err != nil || items == nil {
			return
		}
		// The declaration lives on the ARRAY, not on its items, which is where Kubernetes puts it.
		if prefix != "" && !isScalarSchema(items) {
			if keys := listMapKeysOf(schema); len(keys) > 0 {
				out[prefix] = keys
			}
		}
		// Descend regardless, so a map-list declared inside these items is found too.
		collectListMapKeyPaths(items, prefix, out, depth+1)
		return
	}

	if schema.Properties == nil || schema.Properties.Len() == 0 {
		return
	}
	for prop := schema.Properties.First(); prop != nil; prop = prop.Next() {
		child, err := prop.Value().BuildSchema()
		if err != nil {
			continue
		}
		next := prop.Key()
		if prefix != "" {
			next = prefix + "." + prop.Key()
		}
		collectListMapKeyPaths(child, next, out, depth+1)
	}
}

// ExactMapPaths returns the dot-notation paths, within the given operation's request body, of every
// map the document declares as EXACTLY owned by the custom resource: one marked
// `x-kubernetes-map-type: atomic` (issue 1305).
//
// THE THIRD SIBLING OF SetTypedArrayPaths AND ListMapKeyPaths, and a deliberate mirror of both: same
// document resolution, same media-type handling, same "an operation with no request body schema is a
// true empty answer rather than a dropped one". Those are the three things that must not drift between
// them, because a sibling resolving operations its own way is how they come to disagree about which
// operation they are even looking at.
//
// WHY x-kubernetes-map-type RATHER THAN A NEW VENDOR EXTENSION. It is the map counterpart of
// `x-kubernetes-list-type`, which this file already reads, and it already means what this feature
// needs: `atomic` is "one applier owns this whole map", `granular` (the default) is "keys may be owned
// separately". A map whose keys may be owned separately is exactly the map whose extra remote keys must
// NOT be drift, which is today's behaviour and stays the default. So the opt-in is a declaration the
// ecosystem already defines rather than one this project invents.
func (u *UnstructuredClient) ExactMapPaths(httpMethod string, path string) ([]string, error) {
	if u.DocScheme == nil || u.DocScheme.Model.Paths == nil {
		return nil, fmt.Errorf("document scheme or model is nil")
	}
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return nil, fmt.Errorf("path not found: %s", path)
	}
	op, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return nil, fmt.Errorf("operation not found: %s", httpMethod)
	}
	if op.RequestBody == nil || op.RequestBody.Content == nil {
		return nil, nil
	}
	bodySchema, _, mErr := resolveRequestBodyMedia(op.RequestBody)
	if mErr != nil {
		return nil, fmt.Errorf("resolving request body media type for %s %s: %w", httpMethod, path, mErr)
	}
	if bodySchema == nil {
		return nil, nil
	}
	schema, err := bodySchema.Schema.BuildSchema()
	if err != nil {
		return nil, fmt.Errorf("building schema for %s: %w", path, err)
	}
	var out []string
	collectExactMapPaths(schema, "", &out, 0)
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// isExactMapSchema reports whether this schema is a MAP declared atomic.
//
// BOTH HALVES ARE REQUIRED, and the map half is the safety-critical one. `x-kubernetes-map-type:
// atomic` is legal on a STRUCT too -- an object with declared properties -- and there "a remote key the
// CR does not name" means a field the vendor declares and the CR simply does not set. Treating those as
// drift would make every kind with an optional field drift for ever. So only an object whose keys are
// open (additionalProperties) and which declares no properties of its own qualifies: that is a map and
// nothing else is.
func isExactMapSchema(schema *base.Schema) bool {
	if schema == nil || schema.Extensions == nil {
		return false
	}
	node := schema.Extensions.GetOrZero("x-kubernetes-map-type")
	if node == nil {
		return false
	}
	var mapType string
	if err := node.Decode(&mapType); err != nil || mapType != "atomic" {
		return false
	}
	if schema.Properties != nil && schema.Properties.Len() > 0 {
		return false
	}
	ap := schema.AdditionalProperties
	if ap == nil {
		return false
	}
	return ap.IsA() || (ap.IsB() && ap.B)
}

// collectExactMapPaths walks a request-body schema and appends the path of every atomic map.
//
// Shaped like its two siblings: allOf flattened at each level, depth bounded so a self-referential
// schema cannot loop, descending into array items so a map inside an array of objects is found, and
// emitting item paths with NO index segment because the comparison strips numeric segments from the
// runtime path before looking one up.
//
// IT ALSO DESCENDS INTO additionalProperties, which neither sibling does, because a map is the one
// place this feature can nest inside: a map of objects each holding their own atomic map. The value
// schema is reached without an extra path segment for the same reason array items are -- the key is
// data, not schema, so there is no segment a schema could name. A marked map therefore applies at its
// OWN path only, never to its children, which is what makes the nested case decidable.
func collectExactMapPaths(schema *base.Schema, prefix string, out *[]string, depth int) {
	if schema == nil || depth > 20 {
		return
	}
	populateFromAllOf(schema)

	if len(schema.Type) > 0 && schema.Type[0] == "array" {
		if schema.Items == nil || schema.Items.N != 0 {
			return
		}
		items, err := schema.Items.A.BuildSchema()
		if err != nil || items == nil {
			return
		}
		collectExactMapPaths(items, prefix, out, depth+1)
		return
	}

	if prefix != "" && isExactMapSchema(schema) {
		*out = append(*out, prefix)
	}

	if ap := schema.AdditionalProperties; ap != nil && ap.IsA() {
		if values, err := ap.A.BuildSchema(); err == nil && values != nil {
			collectExactMapPaths(values, prefix, out, depth+1)
		}
	}

	if schema.Properties == nil || schema.Properties.Len() == 0 {
		return
	}
	for prop := schema.Properties.First(); prop != nil; prop = prop.Next() {
		child, err := prop.Value().BuildSchema()
		if err != nil {
			continue
		}
		next := prop.Key()
		if prefix != "" {
			next = prefix + "." + prop.Key()
		}
		collectExactMapPaths(child, next, out, depth+1)
	}
}

// collectSetTypedArrayPaths walks a request-body schema and appends the dot-notation path of every
// set-typed scalar array. allOf is flattened at each level via populateFromAllOf, as everywhere else in
// this package, and depth bounds the walk so a self-referential schema cannot loop.
//
// IT DESCENDS INTO ARRAY ITEMS, which collectLeafPaths does not. That is the one deliberate difference
// and it is required rather than tidy: collectLeafPaths treats any array as a leaf, so a set nested
// inside an array of objects -- `rules[].types` -- would be invisible to a straight mirror of it, and
// that is a shape real documents have.
//
// Item paths carry NO index segment. `rules[].types` is emitted as `rules.types`, and the comparison
// strips numeric segments from the runtime path before looking it up, so the two representations meet.
// Emitting an index here instead would require knowing element counts at schema time, which is not a
// thing a schema knows.
func collectSetTypedArrayPaths(schema *base.Schema, prefix string, out *[]string, depth int) {
	if schema == nil || depth > 20 {
		return
	}
	populateFromAllOf(schema)

	if len(schema.Type) > 0 && schema.Type[0] == "array" {
		if schema.Items == nil || schema.Items.N != 0 {
			// Items.N != 0 is the boolean form (`items: true/false`), which declares no element schema,
			// so there is nothing to call scalar or otherwise.
			return
		}
		items, err := schema.Items.A.BuildSchema()
		if err != nil || items == nil {
			return
		}
		if isScalarSchema(items) {
			if prefix != "" && schema.UniqueItems != nil && *schema.UniqueItems {
				*out = append(*out, prefix)
			}
			return
		}
		// Object (or deeper) items: keep the prefix and descend, so a set declared inside them is found.
		collectSetTypedArrayPaths(items, prefix, out, depth+1)
		return
	}

	if schema.Properties == nil || schema.Properties.Len() == 0 {
		// A scalar, or an object with no declared properties. Neither can be a set-typed array.
		return
	}
	for prop := schema.Properties.First(); prop != nil; prop = prop.Next() {
		child, err := prop.Value().BuildSchema()
		if err != nil {
			continue
		}
		next := prop.Key()
		if prefix != "" {
			next = prefix + "." + prop.Key()
		}
		collectSetTypedArrayPaths(child, next, out, depth+1)
	}
}

// isScalarSchema reports whether a schema describes a value that can be compared by value alone.
//
// The same four types plumbing's crdgen accepts for `x-kubernetes-list-type: set`, so a document that
// generates a native Kubernetes set here produces a multiset comparison there, and the two agree about
// which arrays are sets.
func isScalarSchema(schema *base.Schema) bool {
	if schema == nil || len(schema.Type) == 0 {
		return false
	}
	switch schema.Type[0] {
	case "string", "integer", "number", "boolean":
		return true
	default:
		return false
	}
}

// collectLeafPaths walks a request-body schema and appends the dot-notation path of every
// leaf property to out. allOf is flattened at each level via populateFromAllOf, matching how
// the rest of this package reads bodies. depth bounds the walk so a self-referential schema
// cannot loop.
func collectLeafPaths(schema *base.Schema, prefix string, out *[]string, depth int) {
	if schema == nil || depth > 20 {
		return
	}
	populateFromAllOf(schema)
	if schema.Properties == nil || schema.Properties.Len() == 0 {
		// A leaf: a scalar, an array, or an object with no declared properties (a free-form
		// map). Free-form maps are compared wholesale, which is correct — the update body
		// can carry them in their entirety.
		if prefix != "" {
			*out = append(*out, prefix)
		}
		return
	}
	for prop := schema.Properties.First(); prop != nil; prop = prop.Next() {
		child, err := prop.Value().BuildSchema()
		if err != nil {
			continue
		}
		next := prop.Key()
		if prefix != "" {
			next = prefix + "." + prop.Key()
		}
		collectLeafPaths(child, next, out, depth+1)
	}
}

// func PopulateFromAllOf() is a method that populates the schema with the properties from the allOf field.
// the recursive function to populate the schema with the properties from the allOf field.
func populateFromAllOf(schema *base.Schema) {
	// A nil schema is reachable, not defensive padding: BuildSchema returns (nil, err) for a $ref it
	// cannot resolve, and the allOf loop below used to recurse BEFORE checking that error. Dereferencing
	// schema.Type on the next line then panics, and a panic in this package takes the controller pod down
	// -- an unresolvable $ref in a request body is an author's typo, not a crash-worthy event (#302).
	//
	// validatePatterns in the generator's sibling package guards its entry exactly this way, for the same
	// recursion over the same shape.
	if schema == nil {
		return
	}
	if len(schema.Type) > 0 && schema.Type[0] == "array" {
		if schema.Items != nil {
			if schema.Items.N == 0 {
				sch, err := schema.Items.A.BuildSchema()
				if err != nil {
					return
				}

				populateFromAllOf(sch)
			}
		}
		return
	}
	for prop := schema.Properties.First(); prop != nil; prop = prop.Next() {
		populateFromAllOf(prop.Value().Schema())
	}
	for _, proxy := range schema.AllOf {
		propSchema, err := proxy.BuildSchema()
		// Checked BEFORE recursing. The array branch above already does this; this one did not, so the
		// same failure was handled correctly ten lines up and incorrectly here. On error propSchema is
		// nil, and recursing into it was the demonstrated route to the panic.
		if err != nil {
			return
		}
		populateFromAllOf(propSchema)
		// Iterate over the properties of the schema with First() and Next()
		for prop := propSchema.Properties.First(); prop != nil; prop = prop.Next() {
			if schema.Properties == nil {
				schema.Properties = orderedmap.New[string, *base.SchemaProxy]()
			}
			// Add the property to the schema
			schema.Properties.Set(prop.Key(), prop.Value())
		}
	}
}

// RequestedParams is a method that returns the parameters and query parameters for a given HTTP method and path.
func (u *UnstructuredClient) RequestedParams(httpMethod string, path string) (parameters, query, headers, cookies stringset.StringSet, err error) {
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("path not found: %s", path)
	}
	getDoc, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("operation not found: %s", httpMethod)
	}
	parameters = stringset.NewStringSet()
	query = stringset.NewStringSet()
	headers = stringset.NewStringSet()
	cookies = stringset.NewStringSet()
	// MERGE THE PATH ITEM'S PARAMETERS, as ValidateRequest does. This iterated getDoc.Parameters alone,
	// so for a document declaring its parameters on the PATH ITEM every set came back empty -- and since
	// these sets are what processFields consults to decide what to populate from the CR, the value was
	// never copied out of the spec and the request was then refused by the post-substitution guard with
	// "unresolved path parameter(s)". The value was in the CR and the document declared the parameter;
	// the request failed anyway, so such a document could not work at all (#388).
	//
	// #361 added the merge to ValidateRequest, which is DETECTION. This is POPULATION, and it was missed:
	// mergeParameters had exactly one non-test caller. Nothing failed loudly because the test documents
	// all declare their parameters per-operation.
	for _, param := range mergeParameters(pathItem.Parameters, getDoc.Parameters) {
		switch param.In {
		case "path":
			parameters.Add(param.Name)
		case "query":
			query.Add(param.Name)
		case "header":
			headers.Add(param.Name)
		case "cookie":
			cookies.Add(param.Name)
		default:
			return nil, nil, nil, nil, fmt.Errorf("unknown parameter location: %s", param.In)
		}
	}
	//fmt.Printf("RequestedParams: parameters=%v, query=%v, headers=%v, cookies=%v\n", parameters, query, headers, cookies)
	return
}

// BuildClient is a function that builds partial client from a swagger file.
//
// policyCfg is REQUIRED rather than optional, and that is the point: a missing host policy has to be a
// compile error, not an unguarded request. There is one production caller, so there is nothing a variadic
// or an options struct would economise -- and either would make the parameter forgettable again, which is
// precisely the failure mode (#379).
//
// It takes the OPERATOR half and collects the DOCUMENT half here, because this is the function that parses
// the document. A caller handed a ready-made *Policy could build one without the document's hosts and
// every request would then be refused; this way the only code that could omit them is the code that reads
// them.
func BuildClient(ctx context.Context, kubeclient dynamic.Interface, swaggerPath, serverURL string, policyCfg hostpolicy.Config) (*UnstructuredClient, error) {
	// A PRIVATE directory per call. This used to be the fixed, shared path
	// "/tmp/rest-dynamic-controller", created here and removed by `defer os.RemoveAll(basePath)` -- which
	// deletes the WHOLE directory, including files other in-flight calls are still using.
	//
	// BuildClient runs once per reconcile, from four sites in restResources.go, and the controller runs
	// REST_CONTROLLER_WORKERS (default 5) of them concurrently. So worker A returning deleted the directory
	// out from under worker B between its MkdirAll and its write, and B failed with
	//
	//	failed to download file: creating destination file:
	//	open /tmp/rest-dynamic-controller/<doc>.yaml: no such file or directory
	//
	// Being a race, its rate tracked concurrency rather than correctness: staggered by the 3-minute resync
	// it almost never fired, and after a pod restart -- when every CR of the kind reconciles at once -- it
	// fired constantly. That is how it survived unnoticed and then looked like a regression in a release
	// that had not touched this module at all.
	//
	// MkdirTemp gives each call its own directory, so a concurrent call has nothing to delete that is ours.
	// Keep it that way: any shared parent that gets RemoveAll'd reintroduces exactly this.
	basePath, err := os.MkdirTemp("", tempDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("failed to create directory: %w", err)
	}
	defer os.RemoveAll(basePath)

	fgetter := &fgetter.Filegetter{
		Client:     &http.Client{},
		KubeClient: kubeclient,
	}

	err = fgetter.GetFile(ctx, filepath.Join(basePath, filepath.Base(swaggerPath)), swaggerPath, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to download file: %w", err)
	}

	contents, _ := os.ReadFile(filepath.Join(basePath, pathutil.Base(swaggerPath)))
	d, err := libopenapi.NewDocument(contents)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	doc, modelErrors := d.BuildV3Model()
	if len(modelErrors) > 0 {
		return nil, fmt.Errorf("failed to build model: %w", errors.Join(modelErrors...))
	}
	if doc == nil {
		return nil, fmt.Errorf("failed to build model")
	}

	// Resolve model references
	resolvingErrors := doc.Index.GetResolver().Resolve()
	errs := []error{}
	for i := range resolvingErrors {
		errs = append(errs, resolvingErrors[i].ErrorRef)
	}
	if len(resolvingErrors) > 0 {
		return nil, fmt.Errorf("failed to resolve model references: %w", errors.Join(errs...))
	}
	if len(doc.Model.Servers) == 0 {
		return nil, fmt.Errorf("no servers found in the document")
	}

	// THE spec.serverURL OVERRIDE (#374). One write, here, before anything has read the servers.
	//
	// Mutating the parsed model rather than carrying the override alongside it is the whole design.
	// Three separate things read doc.Model.Servers: the Server field in the literal returned below,
	// DocumentHosts (which supplies the host policy's document half), and Call/CallForPagination's
	// per-operation branch. A value kept beside the model would give each of them a chance to read the
	// stale one, with no compiler help; after this line there is no original servers[0] left to read by
	// mistake.
	//
	// It is also what makes the security property hold rather than being documented. The policy is built
	// from DocumentHosts(doc) BELOW, so replacing servers[0] here means the vendor's published host is
	// not in the permitted set at all -- a self-hosted install pointed at the wrong place fails closed
	// instead of reaching the public service with the credential meant for the private one. Had the
	// override been applied further down, at the Server field, the policy would still have admitted
	// api.github.com and the guard would have been strictly weaker than it looks.
	if serverURL != "" {
		if where := firstOperationWithOwnServers(doc); where != "" {
			// REFUSED rather than guessed, and the refusal is the clearest option rather than the
			// cautious one. A per-operation servers[0] is a second base URL, so with an override there
			// are two defensible answers -- replace it wholesale, or replace its host and keep its own
			// path -- and nothing to choose between them: consumers measured ZERO per-operation
			// overrides across 59 documents, so either rule would ship unexercised. Picking one
			// silently means a document that looks like it works sends requests to a host the operator
			// did not name, which is precisely what spec.serverURL exists to prevent.
			//
			// When a real document needs this, the error names the operation and the decision can be
			// made against a case that exists.
			return nil, fmt.Errorf("spec.serverURL cannot be applied to %q: the document declares its own "+
				"`servers` for that operation, so there are two base URLs and no rule for which wins. "+
				"Remove the per-operation `servers` from the document, or unset spec.serverURL", where)
		}
		doc.Model.Servers[0].URL = serverURL
	}

	// TODO: to be re-enabled when libopenapi-validator is stable
	//validator, err := NewOpenAPIValidator(d)
	//if err != nil {
	//	return nil, fmt.Errorf("failed to create validator: %w", err)
	//}

	// EVERY host the document can dial, not just servers[0]. Call and CallForPagination both honour a
	// per-operation `servers[0]` override (the `op.Servers[0]` reads in Call and CallForPagination), so collecting only the base URL
	// would turn this guard from a no-op into an outage for any document that uses one.
	//
	// Index 0 only, on both, because that is all the code ever dials -- admitting the rest would widen
	// the permitted set for nothing.
	policy, discardedHosts, perr := hostpolicy.Parse(policyCfg.Allowlist, DocumentHosts(doc), policyCfg.AllowAnyHost)
	if perr != nil {
		// A malformed allowlist entry is an operator mistake and must stop startup rather than degrade
		// into "permit nothing" or "permit everything" -- both of which surface later, in opposite and
		// equally confusing ways.
		return nil, fmt.Errorf("building the endpoint host policy: %w", perr)
	}

	return &UnstructuredClient{
		// DiscardedServerURLs is set even when empty-nil, so a reader of this literal sees that the
		// question is asked here rather than wondering where a discard would surface (#403).
		DiscardedServerURLs: discardedHosts,
		Server:              doc.Model.Servers[0].URL,
		//Doc:       d,
		DocScheme:  doc,
		HostPolicy: policy,
		//Validator: validator,
	}, nil
}

// firstOperationWithOwnServers returns "METHOD /path" for the first operation declaring its own
// `servers`, or "" if none does.
//
// It walks the same structure as DocumentHosts and is deliberately next to it: DocumentHosts exists
// because a per-operation server IS dialled, and this exists because that is exactly what a whole-document
// override cannot reconcile. If one ever learns about a construct the other does not, they are wrong
// together rather than silently divergent.
//
// Returns on the FIRST hit rather than collecting all of them: the caller refuses, so a second example
// changes nothing, and naming one operation the operator can go and look at beats a list they have to
// read.
func firstOperationWithOwnServers(doc *libopenapi.DocumentModel[v3.Document]) string {
	if doc == nil || doc.Model.Paths == nil {
		return ""
	}
	for pathItem := doc.Model.Paths.PathItems.First(); pathItem != nil; pathItem = pathItem.Next() {
		item := pathItem.Value()
		if item == nil {
			continue
		}
		for op := item.GetOperations().First(); op != nil; op = op.Next() {
			if o := op.Value(); o != nil && len(o.Servers) > 0 && o.Servers[0] != nil {
				return strings.ToUpper(op.Key()) + " " + pathItem.Key()
			}
		}
	}
	return ""
}

// DocumentHosts returns every host the document can dial: its base servers[0] plus each operation's
// servers[0] override.
//
// EXPORTED AND EXTRACTED so BuildClient and the test helpers cannot disagree about it. They did: a test
// helper that permitted only the client's `Server` field failed a case exercising a per-operation
// override, because production collects both and the helper collected one. A duplicated rule drifts, and
// the direction it drifted in -- tests stricter than production -- is the lucky one; the other direction
// is a test suite that passes while production refuses every request.
//
// Index 0 only, on both, because that is all Call and CallForPagination ever dial
// (the `op.Servers[0]` reads in Call and CallForPagination). Admitting the rest would widen the
// permitted set for nothing.
func DocumentHosts(doc *libopenapi.DocumentModel[v3.Document]) []string {
	if doc == nil || len(doc.Model.Servers) == 0 {
		return nil
	}
	hosts := []string{doc.Model.Servers[0].URL}
	if doc.Model.Paths == nil {
		return hosts
	}
	for pathItem := doc.Model.Paths.PathItems.First(); pathItem != nil; pathItem = pathItem.Next() {
		item := pathItem.Value()
		if item == nil {
			continue
		}
		for op := item.GetOperations().First(); op != nil; op = op.Next() {
			if o := op.Value(); o != nil && len(o.Servers) > 0 && o.Servers[0] != nil {
				hosts = append(hosts, o.Servers[0].URL)
			}
		}
	}
	return hosts
}

// suppliedAfterValidation reports whether a required header or cookie is one the CALLER will supply
// after this validation runs, and which must therefore not be demanded here.
//
// WHY AN EXEMPTION IS NEEDED AT ALL. SetAuth attaches the credential to the *http.Request at
// restclient.go, inside both Call and CallForPagination. ValidateRequest runs EARLIER in each of those
// same two functions, well before the credential is attached, against opts.Headers,
// a map the credential is never written into, because SetAuth operates on the request rather than on the
// options. So the validator STRUCTURALLY CANNOT SEE the credential: the request is correctly formed and
// was refused anyway.
//
// WHY THE OLD ONE WAS TOO NARROW. It was `isAuthorizationHeader` alone, a substring test for
// "authorization". But an OAS `apiKey` security scheme names its own header, and nothing makes that name
// contain "authorization" -- getter.go says so directly: "An OAS `apiKey` scheme sends the credential
// VERBATIM in a header the document names." This repo enumerates nine such names in credentialHeaders,
// and the exemption covered ONE of them. A provider on X-Auth-Token, X-Api-Key or PRIVATE-TOKEN whose
// document ALSO declares that header as a required parameter had every request refused with
// "missing header: <name>" before the credential was ever attached. The carve-out was one name wide while
// its own reasoning covered nine (#391).
//
// THE UNION, NOT A REPLACEMENT. isAuthorizationHeader is a SUBSTRING test and IsCredentialHeader is an
// exact match over nine names, so swapping one for the other would NARROW coverage: a name like
// `X-Custom-Authorization` is exempt today and is not in credentialHeaders. Both are kept, so the change
// can only widen.
//
// Reading the same credentialHeaders list that drives log redaction and the #305 spec-population refusal
// means the three places that need to know which headers carry a credential cannot drift apart.
func suppliedAfterValidation(name string) bool {
	return isAuthorizationHeader(name) || IsCredentialHeader(name)
}

// isAuthorizationHeader checks if the given header is an authorization header or contains "authorization" (case-insensitive).
func isAuthorizationHeader(header string) bool {
	return strings.Contains(strings.ToLower(header), "authorization")
}
