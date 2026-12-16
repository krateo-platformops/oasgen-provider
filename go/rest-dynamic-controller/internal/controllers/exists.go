package restResources

import (
	"context"
	"fmt"
	"net/http"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pathparsing"
	ucontroller "github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// existenceNoMatchFormat is the message for a findby no-match (see the case that uses it). It is a constant
// so a test can measure it: the runtime prefixes it with its own 461-character text and the API server
// refuses an Event note over 1024 characters without retrying, so a longer message here is LOST, not
// truncated (issue 967). Keep the two load-bearing statements -- that no match is not proof of absence, and
// that the 404 was synthesised here and not received from the vendor (that one arrives through %w).
// The full list of reasons a match can fail is in the comments at the use site, not here, to stay under
// the limit.
const existenceNoMatchFormat = "existence check: %s listed successfully but no item matched the " +
	"resource's identifiers, which is not proof of absence -- the matching can fail for reasons " +
	"unrelated to existence (e.g. identifiers missing from the list response, or a findby query that " +
	"cannot be evaluated), so proceeding as though the resource is absent may CREATE A DUPLICATE of " +
	"one that already exists: %w"

// Exists implements unstructured-runtime's ExistenceChecker, which incomplete-create recovery prefers over
// Observe.
//
// WHY THIS EXISTS AT ALL. Without it, recovery falls through to Observe -- and our Observe writes the status
// subresource (SetConditions + UpdateStatus) and calls tools.Update on its very first statement. That bumps
// the object's resourceVersion server-side, and the recovery block's own bare tools.Update then conflicts on
// every pass, so the krateo.io/external-create-pending annotation is never reconciled and the resource stays
// wedged. Measured upstream at 51 consecutive failures and 0 recoveries over 20 minutes on one BaremetalNode,
// with the damage surfacing two layers away as a deploy rejected for a field the spec never got to push.
// Implementing this removes the conflict at its source rather than surviving it (#317).
//
// THE CONTRACT IS NOT "RETURN YOUR BEST GUESS". From unstructured-runtime's own doc comment: Exists "must not
// attempt to converge, repair or otherwise mutate anything". So this function performs ONE read and writes
// nothing -- no conditions, no status, no tools.Update.
//
// AND `false` MEANS "I LOOKED AND IT IS DEFINITELY NOT THERE". It must never mean "I could not look". The
// runtime's recovery does this with each answer:
//
//	true                        -> SetExternalCreateSucceeded, done
//	false, within  2 minutes    -> requeue after 15s, marker KEPT          (safe)
//	false, past    2 minutes    -> RemoveAnnotations(pending) -> dispatch -> CREATE RUNS AGAIN
//	error                       -> Creating + ReconcileError, marker UNTOUCHED
//
// The one declared exception: a kind carrying absenceIsAuthoritative answers `false` for a successful findby
// no-match (issue 987), because its author asserted that a no-match is proof; see existenceAnswer.
//
// The grace period narrows the window; it does not close it. An external API unreadable for longer than two
// minutes, answered with a cheerful `false`, recreates the resource -- for a baremetal provider, a duplicate
// physical server. The error path is strictly safer and already does the right thing: it just has to be
// reached by returning an error rather than a plausible boolean.
//
// This is the third place in this codebase where "I could not determine this" must be its own answer, after
// liveInstanceCount (a LIST failure must never read as zero instances) and the delete guard (unverifiable
// must not read as deleted). All three are recovery or teardown paths, where the plausible value is also the
// destructive one.
func (h *handler) existsUnwrapped(ctx context.Context, mg *unstructured.Unstructured) (bool, error) {
	log := h.logger.WithValues("kind", mg.GetKind(), "name", mg.GetName())

	if h.swaggerInfoGetter == nil {
		return false, fmt.Errorf("existence check: swagger info getter must be specified")
	}
	clientInfo, err := h.swaggerInfoGetter.Get(mg)
	if err != nil {
		// The getter resolves the RestDefinition's static spec AND the credential in one call, and returns
		// the static Resource alongside a credential-stage error. A kind whose existence can never be read
		// says so whatever the Secret's state (issue 1019); with no Resource there is nothing to decide on,
		// and the error stays bare.
		return false, markIfInfoPermanentlyUnanswerable(clientInfo, fmt.Errorf("existence check: getting REST client info: %w", err))
	}
	if clientInfo == nil {
		return false, fmt.Errorf("existence check: no REST client info for %s", mg.GetKind())
	}

	// fail routes the errors below through the permanent-unanswerable decision, so a kind that can never
	// be answered reports "never will" on EVERY failing path, not only the last. An answerable kind's error
	// passes through unchanged. The deliberately-transient refusals further down (ExistenceUndetermined)
	// do NOT use it: a double mark reads as transient and would hide the intent.
	fail := func(err error) error {
		return markIfPermanentlyUnanswerable(clientInfo.Resource, err)
	}

	// Paths where a single cheap read CANNOT answer the question. Each returns an error, deliberately, and
	// each has a reason that is not "unimplemented":
	//
	//   - a delegated observe (observeApiRef) resolves a RESTAction, and snowplow answers 200 even when a
	//     stage FAILED (#292). The composed .status would then be partial, and reading existence out of a
	//     partial status is "could not look" wearing the shape of an answer.
	//   - an async operation in flight means the create's outcome is genuinely not yet determined. That is
	//     the textbook "could not look", and the runtime's own grace period exists for exactly this.
	//   - a Pending condition is the same thing recorded on the object. Observe's get path treats
	//     notfound+Pending as EXISTS (restResources.go:324), which is right for drift detection and WRONG
	//     here: during recovery the open question is whether the create landed, so answering `true` would
	//     stamp external-create-succeeded on a resource that may not exist.
	//
	//     THE CONDITION CARRIES NO INFORMATION ABOUT EXISTENCE IN EITHER DIRECTION, which is a stronger
	//     reason than the one above and comes from a measured trace rather than from reasoning. The
	//     openstack-ironic-operator-kog session's annotation history on one physical node:
	//
	//       blade01  external-create-succeeded  08:58:57
	//       blade01  external-create-pending    08:59:56   <- back to pending, a minute after succeeding
	//       blade01  external-create-failed     09:00:26
	//
	//     That node's Ironic-side object existed throughout -- it was `active` on disk -- and a chart-driven
	//     de-enrol/re-create walked it back through Pending. So a REAL resource transits Pending, and an
	//     Exists that answered `true` from the condition would have been right there and wrong in the
	//     phantom-create case above; one that answered `false` would be wrong in exactly the opposite pair.
	//     Both booleans are sometimes wrong, so neither is available: refusing is not caution here, it is
	//     the only answer that is never false.
	if clientInfo.Resource.ObserveApiRef != nil {
		// TRANSIENT: the delegated observe runs on every ordinary reconcile, so existence is knowable --
		// just not from inside a create-pending window without projecting a partial status. Refusing
		// FOREVER was stronger than that reason supports, and it is the refusal keycloak's
		// KeycloakServiceAccountRoleMapping hits (issue 740).
		return false, ucontroller.ExistenceUndetermined(fmt.Errorf("existence check: observation is delegated to RESTAction %s/%s, which cannot be read without risking a partial status",
			clientInfo.Resource.ObserveApiRef.Namespace, clientInfo.Resource.ObserveApiRef.Name))
	}
	if opID, action := asyncOperationInFlight(mg); opID != "" {
		// TRANSIENT by its own words: "not YET determined". The operation terminates.
		return false, ucontroller.ExistenceUndetermined(fmt.Errorf("existence check: async %s operation %s is still in flight, so whether the resource exists is not yet determined", action, opID))
	}
	if unstructuredtools.IsConditionSet(mg, customcondition.Pending()) {
		// TRANSIENT: Pending is a state the resource leaves, in either direction.
		return false, ucontroller.ExistenceUndetermined(fmt.Errorf("existence check: the resource is Pending, so whether the create landed is not yet determined"))
	}

	cs := newClientSet(h.dynamicClient, clientInfo, mg, h.prettyJSONDebug, h.hostPolicyCfg, h.logger)

	gcli, gerr := cs.For(ctx, string(apiaction.Get))
	if gerr != nil {
		return false, fail(fmt.Errorf("existence check: building the REST client for get: %w", gerr))
	}

	isKnown, knownErr := builder.IsResourceKnown(ctx, gcli, clientInfo, mg)
	if knownErr != nil {
		return false, fail(fmt.Errorf("existence check: deciding whether the resource is addressable: %w", knownErr))
	}

	action := apiaction.Get
	if !isKnown {
		// Not addressable by identifier yet, which is the normal state for a create whose response we never
		// recorded. findby is the only way to answer, and it is a read.
		action = apiaction.FindBy
	}

	cli := gcli
	if action == apiaction.FindBy {
		fcli, ferr := cs.For(ctx, string(apiaction.FindBy))
		if ferr != nil {
			return false, fail(fmt.Errorf("existence check: building the REST client for findby: %w", ferr))
		}
		cli = fcli
	}

	apiCall, callInfo, berr := builder.APICallBuilder(cli, clientInfo, action)
	if berr != nil {
		return false, fail(fmt.Errorf("existence check: building the %s call: %w", action, berr))
	}
	if apiCall == nil || callInfo == nil {
		// No verb to read with. NOT false: a kind with no get and no findby is unobservable, and reporting
		// "definitely absent" for it would let recovery recreate on every grace-period expiry.
		err := fmt.Errorf("existence check: this kind declares no %s verb, so existence cannot be read", action)

		// AND IF IT CAN NEVER BE ANSWERED, SAY SO -- but only then. See
		// markIfPermanentlyUnanswerable for why the decision is a value rather than an inline `if`,
		// and for the precedence hazard that makes a double mark worse than no mark.
		return false, fail(err)
	}

	// ISSUE 1296. The existence probe DECIDES WHETHER A CREATE HAPPENS, so a dropped filter here is the
	// same hazard as on the observe findby and arrives earlier: a widened findby that matches an object in
	// another scope reports "it exists", the create is skipped, and the CR is bound to a record it does not
	// own. Resolve the verb's dependent lookups and resolvers before assembling, as the write paths do.
	reqConfiguration, rerr := h.buildResolvedCallConfig(ctx, cs, clientInfo, callInfo, mg)
	if rerr != nil {
		return false, fail(fmt.Errorf("existence check: resolving the %s request fields: %w", action, rerr))
	}
	if reqConfiguration == nil {
		return false, fail(fmt.Errorf("existence check: could not build the %s call configuration", action))
	}
	if reqConfiguration.BuildErr != nil {
		return false, fail(fmt.Errorf("existence check: assembling the %s request: %w", action, reqConfiguration.BuildErr))
	}
	// FINDBY QUERY ANNOUNCEMENT (issue 1090), event-only: this function must write nothing to the object, so
	// it cannot use the annotation-recording announcer. See announceFindByQueryEventOnly.
	if action == apiaction.FindBy {
		h.announceFindByQueryEventOnly(mg, reqConfiguration, log)
	}
	if missing := pathparsing.UnresolvedPathParams(callInfo.Path, reqConfiguration.Parameters); len(missing) > 0 {
		// The same rule as the delete guard: a resource that is not addressable is UNVERIFIABLE, not absent.
		return false, fail(fmt.Errorf("existence check: %s path %q has unresolved parameters (%v), so the resource is not addressable", action, callInfo.Path, missing))
	}

	log.Debug("Existence check: reading external state", "action", action, "path", callInfo.Path)
	_, callErr := apiCall(ctx, &http.Client{}, callInfo.Path, reqConfiguration)

	return existenceAnswer(log, &clientInfo.Resource, action, callErr)
}

// existenceAnswer turns the outcome of the one existence read into the answer. It is a function of its
// inputs, with no client or cluster behind it, so every branch can be tested directly.
func existenceAnswer(log logging.Logger, res *getter.Resource, action apiaction.APIAction, callErr error) (bool, error) {
	switch {
	case callErr == nil:
		// A definite affirmative.
		return true, nil
	case restclient.IsSynthesisedNotFound(callErr):
		// A 404 WE INVENTED from a successful listing in which nothing matched -- checked BEFORE the
		// vendor-404 case below, because IsNotFoundError is true for both.
		//
		// "Nothing matched" is not proof of absence. The MATCHING can fail for reasons unrelated to
		// existence: identifiers absent from the list response, an envelope shape that resolves to the
		// wrong thing, a findby query that cannot be evaluated against the items returned. And this
		// caller reaches findby precisely when the resource is NOT addressable by identifier -- the
		// normal state for a create whose response was never recorded, which is the case where the
		// resource most likely DOES exist.
		//
		// Returning false here is what duplicates a live vendor resource (#371). The comment below was
		// right that a wrong false recreates one; a synthesised 404 slipped past it because it is
		// indistinguishable from the vendor's own on the wire.
		// The CONSEQUENCE is stated, not just the uncertainty. This error is what an operator reads when
		// deciding whether to clear krateo.io/external-create-pending, and "not proof of absence" does not
		// tell them what goes wrong if they get it wrong. The outer create-recovery message already names
		// the annotation, so this half says why clearing it may be unsafe rather than naming it twice.
		// NOT MARKED TRANSIENT, and it was in 0.77.0. That marking is reverted here (issue 758).
		//
		// The reasoning for marking it was: an eventually-consistent vendor can accept a create and not
		// yet show it in a list -- Ironic demonstrated exactly that, a node `active` on disk while a list
		// did not show it -- so "no match" is a state the vendor leaves.
		//
		// IT IS ONLY A STATE THE VENDOR LEAVES IF THE CREATE LANDED. The same observation also means the
		// create never happened, and then there is nothing to leave. github-provider-kog found it on a
		// findby-addressed PullRequest: with no status.number the check goes to findby, the list succeeds,
		// nothing matches because nothing exists, and marked transient that resource reports
		// Ready=False/Creating and requeues forever -- which the cdc rolls up as CONVERGING, so a parent
		// composition looks healthy indefinitely over a resource that will never exist. That is the defect
		// CreateOutcomeUnknown was added to fix, reintroduced in the release that adopted the fix for it.
		//
		// SO THIS IS THE SAME SHAPE AS THE SEVEN SETUP FAILURES, and I did not see it: one return covering
		// a transient cause and a permanent one, indistinguishable from a single pass, so one marking must
		// be wrong for one of them.
		//
		// THE COST OF LEAVING IT UNMARKED IS ONE ERROR-RETRY BACKOFF, NOT ONE RESYNC. The earlier wording
		// named the wrong clock; traced and corrected under issue 988. This return is a PLAIN error, so it is
		// neither a deferral nor a *requeueAfter, and the worker's third branch takes it: worker.go:529-532
		// re-adds with AddOpts{RateLimited: true}, "Always rate limit retries to avoid overwhelming the
		// controller". That limiter is this controller's own -- WithGlobalRateLimiter(
		// NewExponentialTimedFailureRateLimiter(min, max)) at main.go:524, MIN 1s and MAX 90s. So the first
		// re-check is about a SECOND away and the ceiling is 90s; the 3-minute resync is not what clears it.
		//
		// THREE CLOCKS EXIST HERE, and a comment naming one has to say which: the resync (3m default), this
		// error limiter (1s to 90s), and RecheckWhenWaiting (15s, added 0.99.0) which attaches to recheck
		// paths and NOT to an error return like this one. The first version of this comment conflated the
		// first with the second, which made the trade below look dearer than it is.
		//
		// Ironic's late-listing resource therefore shows CreateOutcomeUnknown for a few seconds rather than
		// an interval, and resolves when the list catches up. A wrong condition that clears on a 1s-to-90s
		// backoff beats a silent permanent one -- the identical trade already accepted for the seven, and
		// cheaper than the earlier number claimed.
		//
		// IT STAYS AN ERROR BY DEFAULT, for the reason the message gives: absence would license a
		// re-create. THE ONE EXCEPTION is a kind whose RestDefinition carries absenceIsAuthoritative
		// (issue 987): there the author has asserted that the findby is exhaustive (the generator refuses
		// the block without pagination), matches by ALL identifiers, and matches on fields that cannot
		// change after create. Only then is a successful no-match a real answer, and it is returned as
		// (false, nil) -- an ANSWER, not an escalation. The runtime owns the clock: while
		// krateo.io/external-create-pending is set it waits out the block's `after` (plumbed into
		// WithExternalCreateRecoveryGracePeriod) from the marker's own timestamp, re-observing, and only
		// then treats the resource as absent. Nothing here reads time.
		//
		// THE EXCEPTION IS NARROW ON PURPOSE. It applies only to THIS case: a synthesised no-match from a
		// listing that succeeded. A 5xx, a transport failure, a 401/403 and an async operation in flight
		// are not a no-match and still return the errors below, at any marker age -- the block does not
		// touch them. The cost of the author being wrong is a released finalizer over a live external
		// resource, which is why the default stays the error and the block is opt-in. (Escalating this to
		// ExistenceUnanswerable was tried and rejected: the runtime classifies a successful no-match as
		// transient and says it must not be marked unanswerable.)
		if res != nil && res.AbsenceIsAuthoritative != nil {
			log.Debug("Existence check: findby matched nothing and the kind declares absenceIsAuthoritative, so this is an absent answer", "action", action)
			return false, nil
		}
		return false, fmt.Errorf(existenceNoMatchFormat, action, callErr)
	case restclient.IsNotFoundError(callErr):
		// A definite negative: the API answered, and answered that it is not there. This is the ONLY path
		// that may return false.
		log.Debug("Existence check: the external resource is definitely absent", "action", action)
		return false, nil
	case restclient.IsAuthorizationDenied(callErr):
		// 403 IS NOT TRANSIENT AND MUST NOT BE MARKED AS ONE. "The credential is not permitted to do this"
		// does not change by asking again, so a marker that says "ask later" is a false promise -- and the
		// composition rollup acts on it: a child at Ready=False/Creating classifies as CONVERGING and the
		// parent reads Ready=False/Creating with NO DEADLINE, naming the child but never failing. Unmarked,
		// the child reaches CreateOutcomeUnknown and the parent reads Unavailable, which is the honest
		// shape for "needs a human". core-provider stated that contract from childhealth.go, 2026-11-17.
		//
		// 401 DELIBERATELY STAYS TRANSIENT, in the case below, and the split is the same one validators.go
		// already draws everywhere else in this package: a 401 is how a credential being REPLACED looks,
		// and rotation is delegated to a secret manager here, so it heals without anyone acting. Marking it
		// terminal would report Unavailable through every ordinary rotation.
		return false, fmt.Errorf("existence check: the vendor REFUSED the credential for %s with 403, so "+
			"whether the resource exists cannot be read and asking again will not change it. This is an "+
			"authorization decision about the credential this resource uses, not a transient failure: "+
			"check that the credential in the resource's authenticationRefs grants the %s verb on this "+
			"endpoint: %w", action, action, callErr)
	case restclient.HasStatusErr(callErr, http.StatusUnauthorized):
		// TRANSIENT, as above, but the message must say WHAT was rejected. It previously read only
		// "unexpected status: 401", leaving an operator to translate a number into "a token is wrong" and
		// then to find which token. A message that needs inference is the same defect as a condition that
		// needs inference, one layer down -- raised by a consumer who had to make exactly that inference
		// while reading a live cluster.
		return false, ucontroller.ExistenceUndetermined(fmt.Errorf("existence check: the vendor REJECTED "+
			"the credential for %s with 401, so whether the resource exists cannot be read on this pass. "+
			"This is the shape a credential being ROTATED takes, and it clears by itself once a valid one "+
			"is in place -- the resource is re-checked every resync. If it persists, the credential in "+
			"the resource's authenticationRefs is expired or revoked rather than rotating: %w",
			action, callErr))
	default:
		// Transport failure, 5xx, timeout, an unevaluable findby query -- every one of these is
		// "I could not look". Returning false here is what would recreate a live resource.
		//
		// 401 and 403 are handled ABOVE and no longer reach here; this arm is the codes that genuinely
		// heal by waiting.
		//
		// TRANSIENT, and measured: observability found 321 of these on a live cluster from a vendor 503 that
		// recovered, all 17 affected resources clearing within the same second. A vendor outage is the
		// textbook case for "ask again later", and it is the commonest member of this set.
		return false, ucontroller.ExistenceUndetermined(fmt.Errorf("existence check: reading external state via %s: %w", action, callErr))
	}
}

// Compile-time assertion against the runtime's OWN named interface, not a hand-written copy of its shape.
//
// This is load-bearing rather than tidy. The runtime reaches this code through a type assertion:
//
//	if checker, ok := c.externalClient.(ExistenceChecker); ok { return checker.Exists(ctx, el) }
//	obs, err := c.externalClient.Observe(ctx, el)   // <- silent fallback
//
// So if the signature ever drifts -- a renamed method, a changed parameter, an upstream interface change --
// the assertion simply fails, recovery falls back to Observe, and the wedge this file exists to prevent
// returns with NO error and NO log line anywhere. Nothing else in the build would notice.
//
// Asserting the hand-written shape instead would be the same mistake one layer out: it would keep compiling
// while the interface it is meant to mirror moved.
var _ ucontroller.ExistenceChecker = (*handler)(nil)
