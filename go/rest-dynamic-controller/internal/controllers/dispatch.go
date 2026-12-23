// Dispatch verb support (#199): a fire-and-forget endpoint made safe in a level-based reconciler.
//
// A dispatch-style endpoint (ArgoCD sync, GitHub workflow_dispatch, Jenkins build) fits none of the CRUD
// five. Two POSTs are two runs, so it is not idempotent, and the canonical case answers 204 with an empty
// body, so nothing comes back to key on -- which is also why the async machinery cannot rescue it:
// AsyncConfig/OperationRef extract a handle FROM THE TRIGGER RESPONSE, and there is no handle.
//
// What closes the loop instead is a CR-supplied correlation token that the API echoes back in some
// observable collection. The token IS the resource's identity, which makes observation an ordinary
// lookup: token found => the invocation happened => Ready, and nothing fires; token absent => the
// resource does not exist => the dispatch fires. Exactly once, because its own run is then what stops it.
// Changing the token is therefore a new invocation, not drift.
package restResources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pagination"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// annotationDispatchedToken records the correlation token this controller has SUCCESSFULLY POSTed for.
	// It is what makes "fire exactly once per token" enforceable rather than merely intended: Observe
	// refuses to report not-exists for a token it already fired, so a dispatch cannot be repeated however
	// long the invocation takes to appear -- or whether it ever appears at all.
	annotationDispatchedToken = "krateo.io/dispatched-token"
	// annotationDispatchObserveMisses counts reconciles since the dispatch fired in which the token has not
	// yet turned up in the collection. Eventual consistency is normal and this tolerates it; a persistent
	// miss is a declaration defect and is eventually reported as such rather than waited on forever.
	annotationDispatchObserveMisses = "krateo.io/dispatch-observe-misses"
	// maxDispatchObserveMisses is where "still appearing" stops being the likelier explanation than "the
	// echo path does not match". Deliberately a diagnosis deadline and not a retry budget -- nothing is
	// re-POSTed when it passes.
	maxDispatchObserveMisses = 5
)

// dispatchVerb returns the resource's dispatch verb, or nil when it declares none. At most one is
// admitted (CEL), so the first match is the only one.
func dispatchVerb(info *getter.Info) *getter.VerbsDescription {
	if info == nil {
		return nil
	}
	for i := range info.Resource.VerbsDescription {
		if strings.EqualFold(info.Resource.VerbsDescription[i].Action, apiaction.Dispatch.String()) {
			return &info.Resource.VerbsDescription[i]
		}
	}
	return nil
}

// correlationToken reads the token the CR supplies, as a string.
//
// Compared as a STRING rather than with DeepEqual against the echoed value, unlike findby identifier
// matching. A token's whole job is to be a round-tripped opaque label, and it crosses a JSON boundary on
// the way out and back: a number the CR holds as int64 returns as float64, and an identity comparison
// would then miss its own token and fire the dispatch again. Stringifying both sides is what makes the
// round trip survivable.
func correlationToken(mg *unstructured.Unstructured, fromSpec string) (string, bool) {
	if mg == nil || fromSpec == "" {
		return "", false
	}
	path := append([]string{"spec"}, strings.Split(fromSpec, ".")...)
	v, found, err := unstructured.NestedFieldNoCopy(mg.Object, path...)
	if err != nil || !found || v == nil {
		return "", false
	}
	return fmt.Sprintf("%v", v), true
}

// echoedToken reads the token back out of ONE item of the correlation collection.
func echoedToken(item map[string]interface{}, echoedAt string) (string, bool) {
	if item == nil || echoedAt == "" {
		return "", false
	}
	// A leading dot is the documented dialect for these paths (".inputs.correlationId"), and writing it is
	// natural enough that accepting both spellings costs nothing and prevents a silent never-match.
	path := strings.Split(strings.TrimPrefix(echoedAt, "."), ".")
	v, found, err := unstructured.NestedFieldNoCopy(item, path...)
	if err != nil || !found || v == nil {
		return "", false
	}
	return fmt.Sprintf("%v", v), true
}

// findCorrelatedItem returns the item of the collection whose echoed value equals the CR's token.
//
// A match must be UNIQUE. Two items echoing one token means the token is not identifying a single
// invocation, which is the premise the whole verb rests on -- and the remedy for "not found" is to POST
// again, so quietly taking the first (apiLookup's items[0], the defect that got it removed) would turn an
// ambiguous collection into a duplicate-run loop. An ambiguous match is therefore a hard error, not a
// miss and not a pick.
func findCorrelatedItem(items []interface{}, echoedAt, token string) (map[string]interface{}, bool, error) {
	var found map[string]interface{}
	matches := 0
	for _, raw := range items {
		item, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if echoed, ok := echoedToken(item, echoedAt); ok && echoed == token {
			matches++
			if found == nil {
				found = item
			}
		}
	}
	switch {
	case matches == 0:
		return nil, false, nil
	case matches > 1:
		return nil, false, fmt.Errorf(
			"correlation is ambiguous: %d items in the collection echo the token %q at %q, so it does not "+
				"identify a single invocation; narrow the collection (a query parameter on correlation.observe.path) "+
				"or choose a token that is unique per invocation", matches, token, echoedAt)
	default:
		return found, true, nil
	}
}

// observeDispatch observes a dispatch resource by looking its correlation token up in the declared
// collection. handled=false means the resource declares no dispatch verb, so the caller falls through to
// the ordinary get/findby observe.
//
// A resource with BOTH a dispatch and a get/findby is observed here, not there: the dispatch's token is
// what decides whether this invocation happened, which is the only question whose answer can make the
// reconciler POST.
func (h *handler) observeDispatch(ctx context.Context, mg *unstructured.Unstructured, cli restclient.UnstructuredClientInterface, httpCli *http.Client, clientInfo *getter.Info, log logging.Logger) (controller.ExternalObservation, bool, error) {
	verb := dispatchVerb(clientInfo)
	if verb == nil {
		return controller.ExternalObservation{}, false, nil
	}
	if verb.Correlation == nil {
		// Unreachable through admission (CEL requires correlation on a dispatch), so this is a
		// defence-in-depth error rather than a tolerated state: without it the resource would report
		// not-found forever and POST on every reconcile.
		return controller.ExternalObservation{}, true, fmt.Errorf(
			"resource declares a dispatch verb without correlation, so an invocation could never be observed")
	}
	c := verb.Correlation

	token, ok := correlationToken(mg, c.FromSpec)
	if !ok || token == "" {
		// No token in the spec. NOT an error and NOT "does not exist": firing a dispatch whose invocation
		// can never be found again is the one thing this verb is designed to prevent, so the resource is
		// held instead, with the reason on the CR rather than only in the log.
		log.Debug("Dispatch resource has no correlation token in spec; not dispatching",
			"fromSpec", c.FromSpec)
		cond := condition.Unavailable()
		cond.Reason = "CorrelationTokenMissing"
		cond.Message = fmt.Sprintf("spec.%s is empty, so a dispatched invocation could never be correlated; set it to a value unique to this invocation", c.FromSpec)
		if err := unstructuredtools.SetConditions(mg, cond); err != nil {
			return controller.ExternalObservation{}, true, err
		}
		if _, err := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); err != nil {
			return controller.ExternalObservation{}, true, err
		}
		return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, true, nil
	}

	params, query, headers, cookies, err := cli.RequestedParams(c.Observe.Method, c.Observe.Path)
	if err != nil {
		return controller.ExternalObservation{}, true, fmt.Errorf("correlation.observe: retrieving requested params: %w", err)
	}
	callInfo := &builder.CallInfo{
		Path:   c.Observe.Path,
		Method: c.Observe.Method,
		// FindBy, because the collection read is one: it must receive the configuration fields scoped to a
		// read, not to the dispatch's own POST.
		Action: apiaction.FindBy,
		ReqParams: &builder.RequestedParams{
			Parameters: params,
			Query:      query,
			Headers:    headers,
			Cookies:    cookies,
		},
		IdentifierFields: clientInfo.Resource.Identifiers,
		// Static queries reach EVERY page without anything further: WalkPaginated reuses this one call
		// configuration for the whole walk, and the paginator only adds its token to the existing query
		// rather than replacing it. See CorrelationObserve.Queries for why that matters.
		Queries: c.Observe.Queries,
	}
	conf := builder.BuildCallConfig(ctx, callInfo, mg, clientInfo.ConfigurationSpec, nil)
	if conf == nil {
		return controller.ExternalObservation{}, true, fmt.Errorf("correlation.observe: could not build the call configuration")
	}
	// FINDBY QUERY ANNOUNCEMENT (issue 1090). This is an Observe path with no uncommitted in-memory status
	// before this point (the missing-token branch above returned), so the full once-per-change announcer is
	// safe. The paginated walk below (WalkPaginated, with its synthesised findby verb) reuses this same conf
	// and builds nothing of its own, so it is covered by this one call.
	h.announceFindByQuery(ctx, mg, conf, log)

	// ONE PREDICATE, TWO ROUTES TO IT. Both produce (item, found) and fall into the same tail below, so
	// the fire-once logic that acts on `found` exists in exactly one place.
	var (
		item  map[string]interface{}
		found bool
	)

	if paginator, perr := correlationPaginator(c); perr != nil {
		return controller.ExternalObservation{}, true, fmt.Errorf("correlation.observe: %w", perr)
	} else if paginator != nil {
		// PAGINATED. Before 0.73.0 this read exactly ONE page, so an invocation whose echo had fallen past
		// the first page was reported absent -- and on a dispatch kind not-found means dispatch again, so a
		// collection longer than a page could re-run an invocation that had already happened.
		//
		// The walk is the SAME one findby uses, with the token predicate in place of the identifier one.
		// Sharing it is deliberate: its verdict is three-valued and only Exhausted may become a 404, so a
		// second copy would be a second place for that to collapse -- the shape that produced the
		// duplicate-create family. It also brings the per-item responseTransform with it, because
		// normalizing each item before the predicate runs is a step of that walk, not of each caller.
		//
		// A one-off verb carries the only two things normalizeItems reads. The correlation observe is
		// verb-like but is not a VerbsDescription, and synthesising here is smaller than widening the
		// walk's signature for one caller.
		verb := &getter.VerbsDescription{Action: string(apiaction.FindBy), ResponseTransform: c.Observe.ResponseTransform}
		match := func(items []interface{}) (map[string]interface{}, bool, *restclient.OrMatchReport, error) {
			m, f, merr := findCorrelatedItem(items, c.EchoedAt, token)
			return m, f, nil, merr
		}
		walked, werr := cli.WalkPaginated(ctx, httpCli, c.Observe.Path, conf, paginator, c.Observe.ItemsPath, verb, "correlation.observe", match)
		switch {
		case werr == nil:
			m, ok := walked.ResponseBody.(map[string]interface{})
			if !ok {
				return controller.ExternalObservation{}, true, fmt.Errorf(
					"correlation.observe: the walk returned a %T rather than an item", walked.ResponseBody)
			}
			item, found = m, true
		case restclient.IsSynthesisedNotFound(werr):
			// Every page was read and nothing matched. THAT is this verb's not-found, and only this.
			// Anything else -- including Indeterminate, the walk stopping early -- must not become
			// not-found, because not-found here dispatches again.
			item, found = nil, false
		default:
			return controller.ExternalObservation{}, true, fmt.Errorf("correlation.observe: %w", werr)
		}
	} else {
		response, err := cli.Call(ctx, httpCli, c.Observe.Path, conf)
		if err != nil {
			if restclient.IsNotFoundError(err) {
				// The collection itself is absent, which is not the same as the token being absent. Treating
				// it as not-found would dispatch against an endpoint that just told us it is not there.
				return controller.ExternalObservation{}, true, fmt.Errorf(
					"correlation.observe: collection %s %s not found: %w", c.Observe.Method, c.Observe.Path, err)
			}
			return controller.ExternalObservation{}, true, err
		}

		items, ierr := restclient.ExtractItemsFromResponse(response.ResponseBody, c.Observe.ItemsPath)
		if ierr != nil {
			return controller.ExternalObservation{}, true, fmt.Errorf("correlation.observe: %w", ierr)
		}

		m, f, merr := findCorrelatedItem(items, c.EchoedAt, token)
		if merr != nil {
			return controller.ExternalObservation{}, true, merr
		}
		item, found = m, f
	}
	if !found {
		// Already fired for THIS token? Then it must not be fired again, and that is the whole guarantee.
		//
		// Returning not-exists here is what the reconciler acts on by calling Create, so doing it a second
		// time for one token is the duplicate run this verb exists to prevent -- and it would happen on
		// every reconcile, forever, for a cause as small as a mistyped echoedAt. Generation now refuses the
		// echo paths it can check, but it cannot check a path into a free-form object, so this is the
		// backstop for the case that gets through.
		//
		// A FAILED post deliberately leaves no annotation (createDispatch records it only on success), so a
		// dispatch that never actually happened is still retried. Fire-once applies to invocations that
		// occurred, not to attempts.
		if alreadyDispatched(mg, token) {
			misses := dispatchObserveMisses(mg) + 1
			if err := h.patchAnnotations(ctx, mg, map[string]interface{}{
				annotationDispatchObserveMisses: strconv.Itoa(misses),
			}); err != nil {
				return controller.ExternalObservation{}, true, err
			}

			cond := condition.Creating()
			if misses >= maxDispatchObserveMisses {
				cond = condition.Unavailable()
				cond.Reason = "DispatchedButNotObserved"
				cond.Message = fmt.Sprintf(
					"dispatched with correlation token %q but it has not appeared at %q in %s %s after %d checks; "+
						"the most likely cause is that correlation.echoedAt does not match where this API echoes the "+
						"token. NOT re-dispatching: the invocation may well have happened",
					token, c.EchoedAt, c.Observe.Method, c.Observe.Path, misses)
				log.Info("Dispatched invocation never appeared; not re-dispatching",
					"token", token, "echoedAt", c.EchoedAt, "checks", misses)
			} else {
				cond.Message = fmt.Sprintf("dispatched with correlation token %q; waiting for it to appear in %s %s",
					token, c.Observe.Method, c.Observe.Path)
				log.Debug("Dispatched invocation not yet visible", "token", token, "checks", misses)
			}
			if err := unstructuredtools.SetConditions(mg, cond); err != nil {
				return controller.ExternalObservation{}, true, err
			}
			if _, err := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); err != nil {
				return controller.ExternalObservation{}, true, err
			}
			// exists=true so Create is NOT called again. upToDate=true because there is no update that
			// could help: the only action available would be to re-POST.
			return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, true, nil
		}

		log.Debug("Correlated invocation not found; the dispatch will fire", "token", token)
		return controller.ExternalObservation{ResourceExists: false, ResourceUpToDate: false}, true, nil
	}

	// Found. The invocation exists, so the resource is up-to-date BY DEFINITION: the token identifies it,
	// and no other part of the spec can be reconciled towards a run that has already been triggered. This
	// is why compareScope is refused on a dispatch resource -- any other scope would report drift whose
	// only available remedy is to POST again.
	log.Debug("Correlated invocation found", "token", token)
	if dispatchObserveMisses(mg) > 0 {
		if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationDispatchObserveMisses: nil}); err != nil {
			return controller.ExternalObservation{}, true, err
		}
	}
	if err := unstructuredtools.SetConditions(mg, condition.Available()); err != nil {
		return controller.ExternalObservation{}, true, err
	}
	// The matched ITEM, not the collection, feeds status -- the same shape findby projects, so identifiers
	// and additionalStatusFields resolve against the run that was correlated. This is also why generation
	// builds a dispatch kind's status schema from an item of this collection: both sides must describe the
	// same object or the CRD documents fields the controller never writes.
	if err := populateStatusFields(clientInfo, mg, item); err != nil {
		return controller.ExternalObservation{}, true, fmt.Errorf("populating status from the correlated item: %w", err)
	}
	if _, err := h.updateStatusRetrying(ctx, mg, reapplyAll(reapplyConditionTypes(mg, condition.TypeReady), func(f *unstructured.Unstructured) error { return populateStatusFields(clientInfo, f, item) })); err != nil {
		return controller.ExternalObservation{}, true, err
	}
	return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, true, nil
}

// createDispatch fires the dispatch verb. handled=false when the resource declares none, so the caller
// falls through to the ordinary create.
//
// There is no convergence check to do afterwards and none is attempted: the next Observe looks the token
// up in the collection, and that is the only evidence that the invocation happened. A dispatch that
// returns 204 with an empty body gives this call nothing else to verify against, which is the entire
// premise of the verb.
// errDispatchReachedTheVendor marks a createDispatch error that happened AFTER the request went out, so
// the caller can report the create as REQUESTED. Every other error from that function is pre-send and
// nothing was dispatched.
//
// THE CALLER CANNOT WORK THIS OUT FROM THE ERROR'S CONTENT. A pre-send failure and a connection dropped
// mid-flight both arrive with no status code, and `externalStatusCode` returns 0 for each -- so
// classifying by code would report a lost answer as "nothing was sent", which is exactly the defect this
// fixes (issue 776, measured by the acmp session: a fake that stores the object and then answers 500
// produced SIX dispatches of one CR).
//
// It is a sentinel rather than an extra return value for the same reason the pending-referent wait is
// (issue 718): the discriminator is the error's IDENTITY, and `errors.Is` carries it through any wrapping
// the message needs.
var errDispatchReachedTheVendor = errors.New("the dispatch request was sent to the vendor")

func (h *handler) createDispatch(ctx context.Context, mg *unstructured.Unstructured, cs *clientSet, cli restclient.UnstructuredClientInterface, httpCli *http.Client, clientInfo *getter.Info, log logging.Logger) (bool, error) {
	verb := dispatchVerb(clientInfo)
	if verb == nil {
		return false, nil
	}

	// Refuse to fire without a token. Observe already holds such a resource, so this is unreachable by
	// that route -- but Create is also entered directly after a not-found, and a dispatch fired with no
	// correlatable token can never be observed again, so it would be re-fired on every single reconcile.
	// That is the duplicate-run loop this verb exists to make impossible; it must not be reachable by any
	// path.
	if verb.Correlation == nil {
		return true, fmt.Errorf("resource declares a dispatch verb without correlation, so it must not be fired")
	}
	token, ok := correlationToken(mg, verb.Correlation.FromSpec)
	if !ok || token == "" {
		return true, fmt.Errorf(
			"refusing to dispatch: spec.%s carries no correlation token, so the invocation could never be "+
				"observed and would be re-fired on every reconcile", verb.Correlation.FromSpec)
	}

	apiCall, callInfo, err := builder.APICallBuilder(cli, clientInfo, apiaction.Dispatch)
	if err != nil {
		return true, fmt.Errorf("building the dispatch call: %w", err)
	}
	if apiCall == nil {
		return true, fmt.Errorf("no dispatch API call could be built for the declared verb")
	}
	// THE requestTransform NOW RUNS HERE (issue 718). It did not, and the declaration was accepted all the
	// way to the call: builder.go populates callInfo.RequestTransform for every action, Create/Update/Delete
	// applied it, and this path -- hand-built next to those three -- did not. A `requestTransform` on an
	// `action: dispatch` verb was parsed, validated, admitted, plumbed, and dropped.
	//
	// Shared with the other three rather than copied, so the next action cannot repeat it.
	//
	// RESOLVERS RUN HERE NOW (#718). They did not, and a request-direction fieldMapping -- secretRef among
	// them -- was accepted at admission and silently never applied, so a dispatch could file a vendor record
	// missing the value its declaration named.
	//
	// The comment this replaced said (bool, error) "has no way to express 'wait, do not treat this as
	// failed'". That was the wrong reading of its own problem. `handled` means "this resource declares a
	// dispatch verb", NOT "something was sent" -- so `false` cannot mean "wait", because the caller would
	// fall through to the ordinary create path. What carries the distinction is the ERROR'S IDENTITY: the
	// caller tests isLookupReferentMissing before it audits, exactly as the Create path tests it before it
	// builds a CreateResult. No extra return value was needed, only a discriminator that already existed.
	//
	// Returning the resolver's error unwrapped is therefore load-bearing: wrapping it would hide the
	// referent-missing sentinel from the caller and turn a wait into an audited failure.
	resolved, rerr := h.resolveRequestFields(ctx, cs, clientInfo, callInfo.FieldMapping, mg)
	if rerr != nil {
		return true, rerr
	}

	conf, terr := buildTransformedCallConfig(ctx, callInfo, mg, clientInfo.ConfigurationSpec, resolved)
	if terr != nil {
		return true, fmt.Errorf("applying the dispatch requestTransform: %w", terr)
	}
	if conf == nil {
		return true, fmt.Errorf("could not build the dispatch call configuration")
	}

	log.Debug("Dispatching", "method", callInfo.Method, "path", callInfo.Path, "token", token)
	respDispatch, cerr := apiCall(ctx, httpCli, callInfo.Path, conf)

	// THE AUDIT BELONGS HERE, ON THE LINE AFTER THE REQUEST RETURNS, and it used to be at the caller.
	//
	// WHAT THAT COST. createDispatch returns (handled, error), and handled is true for EIGHT pre-send
	// failures as well -- no correlation token, the call cannot be built, no API call for the declared
	// verb, a resolver error, the requestTransform fails, a nil configuration. The caller audited every
	// one of them as a failed external write. Only the missing-referent subset was taken out first, so
	// the other seven wrote a row asserting a vendor call that WAS NEVER ISSUED, into the trail the audit
	// exists to keep honest. The caller's own comment called that worse than the gap it closed; it was
	// describing the branch it had, not the seven it had not.
	//
	// IT ALSO COST THE OTHER DIRECTION. The caller passed "" and 0 for the method and the status, both of
	// which are known right here -- callInfo.Method is what we dispatched and the status is on the error.
	// A dispatch is a request THIS controller sends, so its record is a native write, not a delegated
	// one; passing "" labelled our own call as somebody else's.
	//
	// ONE EMIT, BEFORE THE TOKEN PATCH, IS WHAT MAKES THE OUTCOME TRUE. The patch below can fail after a
	// dispatch that succeeded, and the caller reported that as a failed external write -- it returns a
	// non-nil error and the outcome was derived from it. Recording the external write here, where cerr
	// describes the VENDOR CALL and nothing else, makes that record say success, which is what happened.
	// The token-patch failure is a controller-side problem and is not an external-write outcome.
	h.emitAudit(ctx, mg, cli.ServerURL(), callInfo.Method, externalStatusCode(&respDispatch, cerr), cerr)

	if cerr != nil {
		// The dispatch path did not log the vendor body at all. The unclassified-409 line points an author
		// at a value they can only read from it (#1013), so say it here, at INFO, as every other site does.
		logVendorBody(log, "dispatch", mg, cerr)
		// POST-SEND: the request went out. Whatever came back -- a 500, a 4xx, a dropped socket -- the
		// vendor may hold the object, so this must not be reported as "nothing was requested".
		return true, fmt.Errorf("%w: %w", errDispatchReachedTheVendor, cerr)
	}
	// Record the token ONLY now, after the POST succeeded. This is what Observe reads to refuse a second
	// dispatch for the same token; writing it before the call would strand a resource whose dispatch never
	// actually happened, and writing it on failure would do the same.
	if err := h.patchAnnotations(ctx, mg, map[string]interface{}{
		annotationDispatchedToken:       token,
		annotationDispatchObserveMisses: nil,
	}); err != nil {
		// POST-SEND, and its own message already says so: the dispatch succeeded and only the token
		// record failed. Reporting this as not-requested would re-dispatch a vendor call that landed.
		//
		// NO AUDIT HERE, DELIBERATELY. The emit above already recorded this dispatch as a SUCCEEDED
		// external write, which it was. A second record keyed on this error would contradict the first
		// and describe the vendor call by the outcome of a local annotation patch.
		return true, fmt.Errorf("%w: recording the dispatched correlation token (the dispatch itself succeeded): %w",
			errDispatchReachedTheVendor, err)
	}
	h.eventRecorder.Event(mg, event.Normal(reasonCreated, "Dispatch", fmt.Sprintf("Dispatched %s %s for: %s (correlation token %s)", callInfo.Method, callInfo.Path, mg.GetName(), token)))
	return true, nil
}

// deleteDispatch is the no-op delete of a dispatch resource. handled=false when the resource declares no
// dispatch verb.
//
// Deliberately a no-op that lets the finalizer be released. The invocation the token names is immutable
// history -- a triggered run, not an object -- so there is nothing to tear down, and a delete that tried
// to would be inventing a semantic the vendor does not have. Returning an error instead would strand the
// CR undeletable for a resource whose deletion is meaningful locally and meaningless remotely.
func (h *handler) deleteDispatch(mg *unstructured.Unstructured, clientInfo *getter.Info, log logging.Logger) bool {
	if dispatchVerb(clientInfo) == nil {
		return false
	}
	log.Debug("Dispatch resource deleted; the dispatched invocation is history and is left untouched")
	h.eventRecorder.Event(mg, event.Normal(reasonDeleted, "Delete", fmt.Sprintf("Removed dispatch resource %s; the dispatched invocation is history and was left untouched", mg.GetName())))
	return true
}

// dispatchObserveMisses reads the miss counter, treating anything unparsable as zero -- the counter is a
// diagnosis aid, so a corrupt value must not be able to fail a reconcile.
func dispatchObserveMisses(mg *unstructured.Unstructured) int {
	n, err := strconv.Atoi(mg.GetAnnotations()[annotationDispatchObserveMisses])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// alreadyDispatched reports whether this controller has successfully POSTed for exactly this token.
//
// The token comparison is what makes the guarantee per-INVOCATION rather than per-resource: changing the
// token in the spec is a new invocation and must fire, while leaving it alone must never fire twice. An
// empty token never counts as dispatched, so a resource whose token was removed cannot inherit the
// previous one's fired state.
func alreadyDispatched(mg *unstructured.Unstructured, token string) bool {
	if mg == nil || token == "" {
		return false
	}
	return mg.GetAnnotations()[annotationDispatchedToken] == token
}

// correlationPaginator builds the paginator for a correlation observe, or nil when the verb declares
// none. Separate so "no pagination declared" is one decision in one place: NewPaginator returning a nil
// paginator with a nil error is a legitimate "nothing to do", and conflating it with an error is how a
// declared-but-unbuildable walk would silently become a single call.
func correlationPaginator(c *getter.Correlation) (pagination.Paginator, error) {
	if c.Observe.Pagination == nil {
		return nil, nil
	}
	p, err := pagination.NewPaginator(c.Observe.Pagination)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, nil
	}
	p.Init()
	return p, nil
}
