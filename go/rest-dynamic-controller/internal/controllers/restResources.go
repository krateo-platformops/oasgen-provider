package restResources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/fieldmapping"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pagination"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pathparsing"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/snowplow"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/pluralizer"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/statusprojection"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

var _ controller.ExternalClient = (*handler)(nil)

// Event reasons emitted on the reconciled dynamic CR.
const (
	reasonCreated event.Reason = "ResourceCreated"
	// reasonUpdated is the reason of a FAILED update, and only that: every emission under it is a Warning
	// (an update that errored, or a verb the controller stopped issuing because the API or the endpoint
	// policy refused it). A SUCCESSFUL update is reported by the runtime, as "UpdatedExternalResource", after
	// Update returns nil -- on the direct-HTTP and the updateApiRef paths alike -- so this controller emits no
	// Normal event for it. It used to, which put two events for one fact on the CR (#1066, #1047).
	reasonUpdated event.Reason = "ResourceUpdated"
	reasonDeleted event.Reason = "ResourceDeleted"
	// reasonAbsenceInferred reports that Observe concluded the external resource does not exist from a
	// findby that listed SUCCESSFULLY and matched nothing -- a 404 this controller synthesised -- rather
	// than from a 404 the vendor returned. The runtime creates on not-exists either way; this says which
	// of the two it was (#485).
	reasonAbsenceInferred event.Reason = "AbsenceInferredFromUnmatchedListing"
	// reasonAbsenceLatched is the same inference, but on the path where NO create follows it and the
	// resource is reported converged -- see latched_absence.go for why that needs its own signal.
	reasonAbsenceLatched event.Reason = "AbsenceLatchedWhileCreatePending"
	// reasonDriftNotConverging says the controller has STOPPED issuing the update for a difference it can
	// still see, because the same difference came back after every update (#1047). It is the event twin of
	// the Ready condition's DriftNotConverging reason and shares its name on purpose.
	//
	// It was emitted as reasonUpdated, which a successful update also uses: a consumer filtering by reason
	// could not tell "I updated it" from "I have stopped updating it", which are opposite facts.
	reasonDriftNotConverging event.Reason = "DriftNotConverging"

	// reasonUnmodelledKeys says the vendor holds keys this CR does not express. It does NOT say what an
	// update would do to them, because that is the vendor endpoint's behaviour and this controller cannot
	// observe it (issue 757).
	//
	// RENAMED FROM "UnmodelledKeysWouldBeRemoved", which asserted the removal. Measured against Azure
	// DevOps on four kinds and nine key rows: SIX were kept by the vendor and three were reset. Every
	// server-computed echo -- type.displayName, type.url, resource.name -- survived; of the author-set
	// settings, three of four were reset and one was kept. So the old name was wrong about two thirds of
	// the instances that produced it, and it is the channel most often read ALONE, in a REASON column,
	// with no message beside it.
	//
	// NOT CLASSIFIED BY THE CONTROLLER, deliberately. "Suppress the server-computed keys" is the obvious
	// next step and it requires GUESSING which keys those are -- and a wrong guess suppresses a real
	// warning, which is the fatal direction. settings.creatorVoteCounts is the counterexample that rules
	// the heuristic out: author-set, and kept.
	//
	// Still named for the CAUSE rather than the symptom: the keys are unmodelled in the RestDefinition and
	// the remedy is a declaration change. "DataLoss" would read as something that has already happened.
	//
	// A CONSUMER'S ALERT FILTER KEYED ON THE OLD NAME STOPS MATCHING. That is the cost of the rename and
	// it is why it is stated here: the name is an assertion, an operator reads it without the message, and
	// a filter is cheaper to update than a false belief about data loss is to undo.
	reasonUnmodelledKeys event.Reason = "UnmodelledKeysPresent"

	// reasonUnmodelledKeysReplayed is the partial-field half of the same finding, split out so each Event
	// carries one hazard and one remedy: the unexpressed keys of a partialFields field are REPLAYED from
	// the vendor's current value, so a value the vendor masks on read is written back as the value.
	reasonUnmodelledKeysReplayed event.Reason = "UnmodelledKeysReplayed"

	// reasonCreateUnreachable is the opposite inference to reasonAbsenceLatched. There, findby did NOT
	// match and a create was pending, so absence was inferred and nothing was issued. Here findby DID
	// match on a resource whose create is its only write verb, so the runtime -- which queues a Create
	// only on !ResourceExists -- can never issue it. Nothing is failing, so this surfaces nowhere else.
	reasonCreateUnreachable event.Reason = "CreateUnreachableForActionOnlyKind"

	// reasonPaginationNotWalkable is the Warning event for a findby refused over its pagination
	// declaration (issue 1251). Same string as the condition reason, so one search finds both.
	reasonPaginationNotWalkable event.Reason = "PaginationNotWalkable"

	// reasonPaginationTotalContradicted is the Warning event for a declared total the pages themselves
	// contradicted (issue 1248, split out by issue 1266). Same string as its condition reason.
	reasonPaginationTotalContradicted event.Reason = "PaginationTotalContradicted"

	// The two outcomes of a collecting get whose walk did not finish (issue 1379). Warnings, not errors:
	// nothing was published from the unfinished walk and the previous list is intact.
	reasonPaginationIncompleteAtMaxPages event.Reason = "PaginationIncompleteAtMaxPages"
	reasonPaginationPageUnreadable       event.Reason = "PaginationPageUnreadable"

	// reasonAdoptedWithoutComparison is the Normal event beside the ResolversDigest condition of the same
	// reason (issue 1365). NORMAL rather than Warning on purpose: it fires once per resource during one
	// upgrade, so a Warning on every resource in an install is the noise that teaches people to ignore
	// warnings. The condition is the durable record; the event is the thing with a timestamp in
	// `kubectl describe`.
	reasonAdoptedWithoutComparison event.Reason = "AdoptedWithoutComparison"
)

func NewHandler(cfg *rest.Config, log logging.Logger, swg getter.Getter, pluralizer pluralizer.PluralizerInterface, prettyJSONDebug bool, hostPolicyCfg hostpolicy.Config, resourcePlural string) controller.ExternalClient {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		log.Error(err, "Creating dynamic client.")
		return nil
	}

	dis, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		log.Error(err, "Creating discovery client.")
		return nil
	}

	return &handler{
		pluralizer:        pluralizer,
		logger:            log,
		dynamicClient:     dyn,
		discoveryClient:   dis,
		swaggerInfoGetter: swg,
		prettyJSONDebug:   prettyJSONDebug,
		hostPolicyCfg:     hostPolicyCfg,
		resourcePlural:    resourcePlural,
		// Default to a no-op recorder so events are always safe to emit even
		// when an API-backed recorder is not wired in (e.g. in tests). main.go
		// injects the real recorder via SetEventRecorder.
		eventRecorder: event.NewNopRecorder(),
		// Defaulted here rather than left zero, because zero DISABLES the report: a handler built by a
		// test or by a caller that never calls the setter would otherwise have the feature silently off,
		// and nothing -- not the build, not the unit tests -- would say so.
		createRefusalReportAfter: DefaultCreateRefusalReportAfter,
	}
}

type handler struct {
	pluralizer        pluralizer.PluralizerInterface
	logger            logging.Logger
	dynamicClient     dynamic.Interface
	discoveryClient   *discovery.DiscoveryClient
	swaggerInfoGetter getter.Getter
	prettyJSONDebug   bool

	// createRefusalReportAfter is how long a refused create may go on before the controller says so in a
	// condition. Zero disables the report entirely, which is why createRefusedLongerThan returns false
	// for d <= 0 rather than treating zero as "immediately".
	createRefusalReportAfter time.Duration
	// hostPolicyCfg is the operator half of the #379 endpoint policy, threaded from main.go the same
	// way prettyJSONDebug is. Required on BuildClient, so a missing one is a compile error.
	hostPolicyCfg hostpolicy.Config
	// resourcePlural is the GVR's resource -- the plural -- for the one kind this process serves. It is
	// the audit schema's krateo.audit.object_ref.resource and cause_ref.resource, both of which the
	// controller writer is REQUIRED to set.
	//
	// IT COMES FROM THE -resource FLAG, not from the pluralizer this handler already holds. The
	// pluralizer's GVKtoGVR calls plurals.Get, a cached DISCOVERY LOOKUP that can reach the apiserver and
	// can return an error; emitAudit must not acquire a network call or a failure path. The flag is also
	// the authoritative answer rather than a derived one: the generated Deployment passes the plural the
	// RestDefinition declares.
	//
	// Empty only in a test that constructs a handler directly. Emit then omits the key and marks the
	// record, which is the honest result -- no plural is invented from the Kind.
	resourcePlural string
	eventRecorder  event.Recorder
	// snowplowClient resolves observeApiRef RESTActions via snowplow's /call endpoint. nil when snowplow is
	// not configured; a resource that declares observeApiRef then fails Observe with a clear error.
	snowplowClient *snowplow.Client
	// auditEmitter writes the canonical Krateo AuditEvent for each EXTERNAL write (C8, #253). Left nil
	// when -otel-logs-enabled is off; audit.Emitter is nil-safe by design, so every call site is an
	// unconditional Emit with no guard.
	auditEmitter *audit.Emitter
	// declaredVerbs is the verb set the RestDefinition declares, held for the life of the process (see
	// DeclaredVerbs). nil is "no verb information".
	declaredVerbs []managementpolicy.Verb

	// digestKeySrc locates the HMAC key the secretRef resolver digest is computed under (issue 1365).
	// Zero means "not configured", which DISABLES the digest rather than falling back to the unkeyed
	// scheme -- see resolverDigestKey for why a fallback would be the bug wearing the fix's name.
	digestKeySrc digestKeySource
	// digestKeyCached holds the key after the first successful read; see resolverDigestKey for why only
	// a success is cached. Guarded by digestKeyMu because Observe runs on several workers.
	digestKeyMu     sync.Mutex
	digestKeyCached []byte
	// digestKeyFirstFailureAt is when the key last STARTED being unreadable, zero while it is readable.
	//
	// A GRACE CLOCK, NOT A RETRY COUNT, and it exists because of a false alarm that would otherwise hit
	// every fresh installation. The provider creates the key Secret before it renders the Deployment
	// that names it, so by the time a controller pod exists the Secret does too -- but RBAC propagation
	// and a cold client cache are not instant, and the first pass or two can fail to read a Secret that
	// is perfectly present. Reporting False on that would put an alarming condition on every resource
	// of a healthy new install, which is the kind of alarm people learn to ignore.
	//
	// Time rather than a count, because what matters is how long detection has actually been off, and a
	// count conflates a fast requeue loop with a slow one. Raised by azuredevops-provider-kog, who asked
	// what a fresh installation shows before the Secret's grant is effective.
	//
	// IN PRACTICE THIS IS A STARTUP WINDOW. The key is cached for the life of the process after its
	// first successful read, so no key error can follow one -- see resolverDigestKey's "checked at
	// start, then kept" note. An earlier version of this comment claimed a flapping key would report a
	// new outage each time; that cannot happen, and the same reviewer caught it.
	digestKeyFirstFailureAt time.Time
	// digestKeyGrace is how long the key may be unreadable before the resource is told. Configurable
	// rather than hard-coded; see SetResolverDigestKeyGrace.
	digestKeyGrace time.Duration
}

// SetEventRecorder wires a Kubernetes Event recorder used to emit Events on the
// reconciled dynamic CR. A nil recorder is ignored (the no-op default is kept).
func (h *handler) SetEventRecorder(rec event.Recorder) {
	if rec != nil {
		// THE ONLY PLACE THE HANDLER'S RECORDER IS ASSIGNED, so wrapping here covers every
		// h.eventRecorder.Event call by construction (issues 967, 1001, 1002; see event_clamp.go).
		h.eventRecorder = newClampingRecorder(rec, h.logger)
	}
}

// externalStatusCode extracts the external API's HTTP status from a native call's outcome.
//
// Two sources, because the value lives in different places depending on the outcome: a failure carries it
// on *restclient.StatusError, a success on the Response. Returning 0 when neither has it is deliberate --
// a transport error never reached a status, and audit.Emit omits a 0 rather than inventing one.
func externalStatusCode(resp *restclient.Response, callErr error) int {
	var se *restclient.StatusError
	if errors.As(callErr, &se) {
		return se.StatusCode
	}
	if callErr == nil {
		return resp.StatusCode()
	}
	return 0
}

// emitAudit writes one canonical Krateo AuditEvent for an EXTERNAL write (C8, #253).
//
// Called beside the existing eventRecorder.Event calls, because those already sit at exactly the points
// where an outcome is known -- so the audit record and the Kubernetes Event cannot disagree about whether
// a write succeeded, and a new write path that records an Event is adjacent to the place it must also
// audit.
//
// statusCode is 0 for a DELEGATED write, and that is deliberate rather than missing. A delegated call goes
// through snowplow's /call, so the status RDC can observe is snowplow's, not the vendor's: reporting it as
// http.response.status_code would state that the external API answered 200 when nothing of the sort has
// been established. audit.Emit omits a 0, which is the same principle the module applies to an unparseable
// server.address -- omit rather than write something untrue.
//
// No nil guard: audit.Emitter is nil-safe, so this is a no-op when -otel-logs-enabled is off.
// emitAudit records one external write in the C8 audit trail.
//
// PASS httpMethod == "" AND statusCode == 0 WHEN THIS COMPONENT DID NOT ISSUE THE REQUEST. Both are omitted
// from the event (audit's own builder skips empty strings, and documents `0 => omitted` for the code), which
// is the honest encoding for a DELEGATED write: the request is issued by snowplow's RESTAction stages, whose
// methods and status codes RDC never sees.
//
// The six delegated call sites previously passed http.MethodPost / MethodPut / MethodDelete -- a guess from
// the verb's semantics -- while correctly passing 0 for the status code they equally did not know. Same
// ignorance, two treatments: the code honestly omitted, the method invented. An audit record is a compliance
// artifact, so a field that is confidently WRONG is worse than an absent one: a reader reconciling it with
// snowplow's own record would try to match a PUT that never existed, and conclude the trail is unreliable
// about everything else too (#318).
//
// It also silently encoded "a resource update is a PUT". A peer spent three billable servers on that exact
// assumption in their own drift machinery: across their vendored OAS set, 29 item paths declare PUT and
// exactly one declares PATCH without it -- and that one was the resource they were driving. Their hardcoded
// PUT reached a create-like handler, which answered 400 asking for fields an update would never send, and it
// was filed as a vendor defect before the method was checked. We encoded the same assumption; we only
// reported it rather than sending it.
func (h *handler) emitAudit(ctx context.Context, mg *unstructured.Unstructured, serverURL, httpMethod string, statusCode int, callErr error) {
	h.auditEmitter.Emit(ctx, h.auditEvent(mg, serverURL, httpMethod, statusCode, callErr, nil))
}

// emitDelegatedAudit records a write this controller DELEGATED to a snowplow RESTAction.
//
// IT TAKES NO METHOD AND NO STATUS CODE, AND THAT IS THE POINT. The six delegated sites used to call
// emitAudit with the literal "" and the literal 0, which encoded "we do not know these" as a pair of
// zero values a reader had to recognise -- and which #318 had to repair once already, when they passed
// an INVENTED http.MethodPost/Put/Delete beside the honest 0. A separate function makes the ignorance
// structural: there is no parameter to fill in wrongly, so no census, comment or reviewer has to
// notice that a delegated site started claiming a verb. The compiler refuses it.
//
// THE RESTACTION NAME IS WHAT MAKES THE RECORD COMPLETE, not a decoration. For WriterController the
// audit schema declares krateo.audit.verb as {Level: LevelRequired, Markable: true, NotWhen:
// CondRESTActionCalled}, and CondRESTActionCalled is simply krateo.restaction.name being present
// (schema_gen.go:3337 and 2100-2105 at audit 3fbe398). So naming the RESTAction is literally what
// retires the verb requirement for these records -- which is why setting the name and dropping the
// allowIncomplete exemption for krateo.audit.verb belong in ONE change: either alone leaves the
// records either incomplete or unverifiable.
//
// THE STAGE IS DELIBERATELY NOT SET. krateo.restaction.stage is not_applicable for this writer, so
// Check would refuse it outright (agreed with observability, 2026-12-23), and the only stage-shaped
// value this controller holds is snowplow.Resolve's failedStages -- the stages that FAILED, possibly
// several, and only on a failure. That is not "the stage that performed the action", and writing it
// there would repeat #318's mistake in a new field.
func (h *handler) emitDelegatedAudit(ctx context.Context, mg *unstructured.Unstructured, serverURL string, ref *getter.ApiRef, callErr error) {
	h.auditEmitter.Emit(ctx, h.auditEvent(mg, serverURL, "", 0, callErr, ref))
}

// auditEvent builds the record emitAudit sends. It is split out so a test can assert the EVENT rather
// than rebuild it: audittest.AssertNothingLeftOut compares the keys an Event's fields ask for against
// the record, and it needs the Event. A test that constructed its own copy of this literal would assert
// the shape of that copy -- the same reason AuditEmitterOptions() exists for the emitter's construction.
func (h *handler) auditEvent(mg *unstructured.Unstructured, serverURL, httpMethod string, statusCode int, callErr error, ref *getter.ApiRef) audit.Event {
	outcome := audit.OutcomeSuccess
	msg := "external write succeeded"
	denialReason := ""
	switch {
	case errors.Is(callErr, hostpolicy.ErrEndpointNotPermitted):
		// DENIED, NOT FAILED. The #379 endpoint policy refuses the request before it leaves this process:
		// nobody answered, nothing was sent, and no retry can change it until an operator edits the
		// allowlist or the document. Reporting that as a failure put it in the same bucket as a vendor
		// having a bad minute -- the two call for opposite responses, and a dashboard counting failures
		// could not tell them apart.
		//
		// CLASSIFIED HERE RATHER THAN AT THE GUARDS, and that is the whole value of it. Only the create
		// and update paths have a stopOnEndpointRefusal guard; the dispatch and delete paths have none,
		// so a refusal on those would still have been recorded as a vendor failure. One case in the one
		// function every site goes through covers all of them, and a path added later inherits it.
		//
		// NO STATUS CODE, AND IT NEEDS NO ZEROING: on any send error the client returns an empty
		// Response and an error that is not a *StatusError, so externalStatusCode is already 0 and Emit
		// omits the key. That includes a redirect refused by CheckRedirect, where net/http hands back
		// the 3xx response -- restclient discards it. Asserted, not assumed, in
		// TestEndpointRefusalIsDeniedWithNoStatusCode.
		//
		// THE REASON SAYS WHICH RULE. "denied" alone tells an operator a rule of ours refused the call but
		// not which one, and the remedies are in different files: endpoint_not_allowed means the host is
		// not on the operator's permitted list, so the fix is the allowlist or the document, not a
		// credential and not the vendor. v0.29.0 declares this value for the controller writer precisely
		// so a consumer can route on it without parsing the message.
		//
		// AND DELIBERATELY NO error.type. A refusal by this process is not an error class: v0.28.0's
		// table gives the "a rule of ours forbids it and nothing was sent" row no class at all, and Check
		// reports error.type on a denied record as unexpected. TestEndpointRefusalIsDeniedWithNoStatusCode
		// asserts its absence, so the error-class work cannot quietly attach one here.
		outcome = audit.OutcomeDenied
		denialReason = audit.DenialReasonEndpointNotAllowed
		msg = "external write denied by the endpoint policy: " + restclient.StripURL(callErr).Error()
	case callErr != nil:
		outcome = audit.OutcomeFailure
		msg = "external write failed: " + restclient.StripURL(callErr).Error()
	}

	gvk := mg.GroupVersionKind()
	ev := audit.Event{
		Message: msg,
		// Option B's join key: uid plus the generation the reconcile acted on. snowplow audits the
		// apiserver write that created the CR; these two fields are what let that record and this one be
		// matched up, which is the entire point of C8.
		ObjectUID:             string(mg.GetUID()),
		ObjectGeneration:      mg.GetGeneration(),
		ObjectResourceVersion: mg.GetResourceVersion(),

		Namespace:  mg.GetNamespace(),
		Group:      gvk.Group,
		Version:    gvk.Version,
		Kind:       gvk.Kind,
		ObjectName: mg.GetName(),
		// The plural. Kind is optional in the schema and explicitly "never instead of Resource", so a
		// record carrying only the Kind does not identify the object to a consumer that keys on the GVR.
		Resource: h.resourcePlural,

		// THE OBJECT THIS RECONCILE ACTED ON. For this controller it is the same CR that object_ref above
		// names, and the schema says to set it anyway: "Set it on every record of a reconcile, also when
		// the object written is that resource itself." A consumer joining reconciles to writes cannot
		// assume the two coincide, so a record that leaves cause_ref empty reads as "no reconcile caused
		// this" rather than "the cause is the subject".
		//
		// Generation is the join key to the request that wrote it, which is why it is taken from the
		// object rather than from any observed generation in status.
		Cause: audit.CauseRef{
			Group:      gvk.Group,
			Version:    gvk.Version,
			Resource:   h.resourcePlural,
			Namespace:  mg.GetNamespace(),
			Name:       mg.GetName(),
			UID:        string(mg.GetUID()),
			Generation: mg.GetGeneration(),
		},

		// Full URL. Emit reduces it to host[:port] centrally, so no caller has to remember that a vendor
		// path routinely carries an identifier and at least one carries a token-shaped segment.
		ServerAddress: serverURL,
		Action:        "rest.write",
		HTTPMethod:    httpMethod,
		// THE VERB IS NOT THE HTTP METHOD, and HTTPMethod fills http.request.method only. The target here
		// is an external endpoint, not an apiserver, so the verb is the lowercase method -- post, put,
		// patch, delete -- and never create/update, which describe a Kubernetes write.
		//
		// A DELEGATED WRITE PASSES "" AND SO HAS NO VERB, which is correct and deliberate: snowplow may
		// send several requests with different methods, this controller does not know them, and snowplow
		// records each itself. Emit marks those records incomplete rather than letting them claim a verb
		// the controller cannot establish. That is one branchless expression instead of a per-site rule.
		Verb:       strings.ToLower(httpMethod),
		StatusCode: statusCode,
		Outcome:    outcome,
		// Empty on every outcome but denied, and Emit omits an empty value. A reason on a success or a
		// failure is reported `unexpected`, so this must stay keyed to the outcome and not to the error.
		DenialReason: denialReason,
	}

	// WHICH RESTACTION THIS WRITE WAS DELEGATED TO. Set only for a delegated write, where it is the
	// field that retires the verb requirement (see emitDelegatedAudit). A native write leaves it unset:
	// no RESTAction was involved, and Emit omits an empty value.
	if ref != nil {
		ev.RESTActionNamespace = ref.Namespace
		ev.RESTActionName = ref.Name
	}

	return ev
}

// SetAuditEmitter wires the C8 audit emitter. A nil emitter is kept as nil rather than replaced with a
// stub: audit.Emitter's own methods are nil-safe, so the call sites need no guard either way, and
// pretending an emitter exists when OTLP logs are disabled would hide a misconfiguration that matters.
func (h *handler) SetAuditEmitter(e *audit.Emitter) {
	h.auditEmitter = e
}

// SetSnowplowClient wires the snowplow client used to resolve observeApiRef RESTActions. A nil client is
// ignored (observeApiRef resources then error at Observe with a "not configured" message).
func (h *handler) SetSnowplowClient(c *snowplow.Client) {
	if c != nil {
		h.snowplowClient = c
	}
}

// VersionLabel records which served CRD version an instance belongs to.
//
// MIRRORS oasgen-provider's crd/generation.VersionLabel, and the two must stay identical: that module
// generates the CRD whose printer column reads this label and whose pruning decides what to retire by it,
// while this module stamps and (from the per-version watch) selects on it. A rename on one side alone
// would silently stop both from meaning the same thing.
const VersionLabel = "krateo.io/oas-version"

// The fallback that used to live here -- needsVersionLabel/ensureVersionLabel, stamping VersionLabel at
// the top of Observe when an instance carried none -- has been REMOVED, and deliberately so.
//
// It was reachable only while this controller watched every instance. Under version-scoped watching the
// selector is exact equality on VersionLabel, so an unlabelled instance matches no watch, is never
// delivered to Observe, and could never have reached that code. Keeping it would have been worse than
// useless: it would read as a safety net for precisely the case it cannot catch.
//
// What covers that case instead, in order: the MutatingAdmissionPolicy stamps the label at admission
// (required now, hence the chart's 1.36 floor), and oasgen-provider backfills instances that predate the
// policy before deploying the controller that selects on it. Neither runs here.
//
// The merge-patch reasoning that lived in the old comment is preserved in the provider's backfill, which
// is where that write now happens.
//
// The handler's own `version` field went with it. It outlived the fallback by several releases: assigned
// from -version at construction and never read again, while its doc went on claiming the label "is
// stamped onto instances that reach it without one". The -version flag itself is still needed (the watch
// selector, the GVR and the logger all use it), so only the handler's unread copy is gone.

func (h *handler) Observe(ctx context.Context, mg *unstructured.Unstructured) (controller.ExternalObservation, error) {
	if mg == nil {
		return controller.ExternalObservation{}, fmt.Errorf("custom resource is nil")
	}

	log := h.logger.WithValues("op", "Observe").
		WithValues("apiVersion", mg.GetAPIVersion()).
		WithValues("kind", mg.GetKind()).
		WithValues("name", mg.GetName()).
		WithValues("namespace", mg.GetNamespace())

	if h.swaggerInfoGetter == nil {
		return controller.ExternalObservation{}, fmt.Errorf("swagger file info getter must be specified")
	}
	clientInfo, err := h.swaggerInfoGetter.Get(mg)
	if err != nil {
		log.Error(err, "Getting REST client info")
		return controller.ExternalObservation{}, err
	}
	if clientInfo == nil {
		log.Error(fmt.Errorf("swagger info is nil"), "Getting REST client info")
		return controller.ExternalObservation{}, fmt.Errorf("swagger info is nil")
	}
	// Record which served version this instance belongs to, if nothing has yet.
	//
	// BEFORE the Update below, and that ordering is load-bearing: tools.Update REBINDS mg to the object it
	// returns, so anything done after it writes into a local copy and never reaches the caller's object.
	// The caller goes on using what it passed in -- the integration test does Get -> Observe -> Create on
	// one object -- so a resourceVersion bump it never sees makes its next write fail.

	mg, err = tools.Update(ctx, mg, tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: h.dynamicClient,
	})
	if err != nil {
		log.Error(err, "Updating CR")
		return controller.ExternalObservation{}, err
	}

	// If observation is delegated to a Snowplow RESTAction, resolve it and project the composed result into
	// status. This replaces the get/findby observe entirely (no OAS call is made for this resource).
	if obs, handled, oerr := h.observeViaRestAction(ctx, mg, clientInfo.Resource.ObserveApiRef, clientInfo.Resource.Identifiers, &clientInfo.Resource, log); handled {
		return obs, oerr
	}

	// One set per reconcile, resolving each verb to the document IT declares, with the per-reconcile client
	// configuration applied inside it (#220).
	//
	// Observe needs more than one client in the general case, which is why nothing here resolves a single
	// "the client" up front: IsResourceKnown below runs the GET verb, the observe branch runs get XOR
	// findby, and the dispatch and async paths run their own verbs. A resource declaring get and findby in
	// different documents is served correctly only because each use asks for its own action.
	cs := newClientSet(h.dynamicClient, clientInfo, mg, h.prettyJSONDebug, h.hostPolicyCfg, h.logger)

	// A dispatch resource is observed by looking its correlation token up in the declared collection, which
	// replaces the get/findby observe entirely (#199). BEFORE the async check, because the two are mutually
	// exclusive by construction: async extracts a handle from the trigger response, and a dispatch has no
	// handle to extract -- that absence is what the correlation token exists to replace. CEL refuses async
	// on a dispatch verb, so reaching the poll below with a dispatch declared would mean acting on a
	// handle no dispatch could have produced.
	if dcli, derr := cs.For(ctx, string(apiaction.Dispatch)); derr != nil {
		log.Error(derr, "Building REST client for the dispatch verb")
		return controller.ExternalObservation{}, derr
	} else if obs, handled, oerr := h.observeDispatch(ctx, mg, dcli, &http.Client{}, clientInfo, log); handled {
		return obs, oerr
	}

	// If a requeue-based (Model B) async operation is in flight, poll it once before the normal existence
	// checks: stay pending until it terminates, then (on success) fall through to observe the real state.
	if opID, action := asyncOperationInFlight(mg); opID != "" {
		obs, handled, aerr := h.driveAsyncRequeue(ctx, cs, clientInfo, mg, opID, action, log)
		if handled {
			return obs, aerr
		}
	}

	var response restclient.Response
	// Tries to tries to build the `get` action API Call, with the given statusFields and specFields values.
	// If it is able to validate the `get` action request, returns true
	// A broken request-direction declaration must NOT read as "identity not known". That routes to findby
	// and, with no findby declared, to assume-needs-creating -- a create issued because a jq program was
	// wrong (#117). Surface it instead; the reconcile retries once the RestDefinition is corrected.
	// IsResourceKnown runs the GET verb, which is NOT necessarily the verb this observe will use: it is
	// asked before the get-or-findby decision below. So it gets the get verb's own client.
	gcli, gerr := cs.For(ctx, string(apiaction.Get))
	if gerr != nil {
		log.Error(gerr, "Building REST client for the get verb")
		return controller.ExternalObservation{}, gerr
	}
	isKnown, knownErr := builder.IsResourceKnown(ctx, gcli, clientInfo, mg)
	if knownErr != nil {
		log.Error(knownErr, "Building the get request from the RestDefinition")
		return controller.ExternalObservation{}, fmt.Errorf("building the get request: %w", knownErr)
	}
	// The observed body comes from exactly one verb (get XOR findby); response normalization must use only
	// that verb's fieldMapping, never both, or the other verb's transforms would be misapplied to it.
	observeAction := "get"
	if isKnown {
		// Resource is known: getting the external resource by its identifier (e.g GET /resources/{id}).
		apiCall, callInfo, err := builder.APICallBuilder(gcli, clientInfo, apiaction.Get)
		if apiCall == nil || callInfo == nil {
			log.Error(fmt.Errorf("API action get not found"), "action", apiaction.Get)
			return controller.ExternalObservation{}, fmt.Errorf("API action get not found for %s", apiaction.Get)
		}
		if err != nil {
			log.Error(err, "Building API call")
			return controller.ExternalObservation{}, err
		}
		// ISSUE 1296. Resolve the get verb's dependent lookups and resolvers BEFORE assembling the
		// request. This used to pass a literal nil, so every Resolver-backed mapping on the get was
		// dropped by applyFieldMapping's `if !ok { continue }` and the request went out addressing the
		// resource by whatever was left.
		reqConfiguration, rerr := h.buildResolvedCallConfig(ctx, cs, clientInfo, callInfo, mg)
		if rerr != nil {
			log.Error(rerr, "Resolving request fields for the get verb")
			return controller.ExternalObservation{}, rerr
		}
		if reqConfiguration == nil {
			return controller.ExternalObservation{}, fmt.Errorf("error building call configuration")
		}
		response, err = apiCall(ctx, &http.Client{}, callInfo.Path, reqConfiguration)
		// CHECKED BEFORE THE NOT-FOUND CLASSIFICATION, and the order is the point. A collecting walk that
		// met a 404 on a LATER page carries that 404 as its cause, and not-found is the one answer the
		// reconciler acts on by CREATING -- so classifying it first would duplicate, at the vendor, a
		// collection that demonstrably existed a page earlier. IncompleteWalkError also refuses to Unwrap
		// for the same reason, so this ordering is belt and braces rather than the only guard.
		var incompleteWalk *restclient.IncompleteWalkError
		if errors.As(err, &incompleteWalk) {
			return controller.ExternalObservation{}, h.observeCollectingWalkIncomplete(ctx, mg, incompleteWalk, log)
		}
		notfound := restclient.IsNotFoundError(err)
		if notfound && createInFlight(mg) {
			log.Debug("External resource not found while a create is in flight", "kind", mg.GetKind())
			// We can stop here: a create really is outstanding (see createInFlight), so the resource is
			// being created and a not-found is expected rather than evidence of absence.
			return controller.ExternalObservation{
				ResourceExists:   true,
				ResourceUpToDate: true,
				RecheckAfter:     recheckAfter(pathAsyncCreatePendingGet, &clientInfo.Resource),
			}, nil
		} else if notfound {
			log.Debug("External resource not found", "kind", mg.GetKind())
			return controller.ExternalObservation{
				ResourceExists:   false,
				ResourceUpToDate: false,
			}, nil
		}
		if err != nil {
			log.Error(err, "Performing REST call")
			logVendorBody(log, "get", mg, err)
			return controller.ExternalObservation{}, h.observeAuthorizationDenied(ctx, mg, "get", err, log)
		}
	} else {
		observeAction = "findby"
		// Resource is not known, we try to find it by its identifiers fields with a `findby` action,
		// typically searching in the items returned by a "list" API call (e.g GET /resources).
		// This is typically used when the resource does not have an server-side generated identifier (e.g., ID, UUID) yet,
		// for instance before creation (in the first ever reconcile loop).

		// This branch is also hit when the resource does not support a `get` action at all but supports only a `findby` action for the observe phase.
		fcli, ferr := cs.For(ctx, string(apiaction.FindBy))
		if ferr != nil {
			log.Error(ferr, "Building REST client for the findby verb")
			return controller.ExternalObservation{}, ferr
		}
		apiCall, callInfo, err := builder.APICallBuilder(fcli, clientInfo, apiaction.FindBy)
		if apiCall == nil {
			if !createHasBeenAttempted(mg) {
				// THE MESSAGE USED TO SAY "No get or findby verb", AND THAT WAS WRONG.
				//
				// This branch is reached when IsResourceKnown is false and no FINDBY verb is declared. A
				// get verb may well be declared -- it is simply not addressable yet, because
				// IsResourceKnown builds the get request from the CR AS IT STANDS and ValidateRequest
				// fails while its mapped source (typically a status field) is empty.
				//
				// So on a kind declaring `get` with `inCustomResource: status.id`, this line fired before
				// any create had happened and announced "No get or findby verb" about a resource whose
				// RestDefinition declares one. A consumer reading it reasonably concluded the branch was
				// about the GET verb; so did I, twice, in opposite directions, while answering their
				// question about which kinds are exposed. Measured by azuredevops-provider-kog on 0.71.0:
				// 5 of these, one per trial, 0.6s after apply, with 0 "Building API call" lines proving
				// the builder returned its nil fall-through rather than an error.
				// NOT Debug. This returns {ResourceExists: false} with a NIL error, which is the one
				// input unstructured-runtime's handleObserve turns into a fresh Create event -- so this
				// line is the only record that a create was dispatched for a resource nobody can
				// observe. It was Debug, and that silence is why issue 692 took two consumers and a
				// source read to find.
				log.Info("No findby verb, and the get cannot be addressed from this resource yet; no create "+
					"has been attempted, so reporting not-exists and a create is dispatched",
					"kind", mg.GetKind(), "name", mg.GetName())
				return controller.ExternalObservation{}, nil
			}
			// A FAILED create leaves Creating set, so reaching here with Creating is NOT evidence that
			// anything exists. Measured against a real Zendesk (#347): a create rejected with 422
			// ("Private groups are not enabled for this account") left Creating set, and ~2 minutes later
			// this branch read that condition as grounds to assume the resource was fine, set Available,
			// and LATCHED -- a CR permanently Ready=True with no identifier, for a resource that was never
			// created. Nothing recovers from it, because the observation that would clear Available is the
			// one this kind cannot make.
			//
			// The runtime distinguishes the two outcomes and this is the only place that has to care:
			//
			//	create succeeded  worker.go:823   Synced = ReconcileSuccess   (Creating still set)
			//	create failed     worker.go:760   Synced = ReconcileError     (Creating still set)
			//
			// So Ready/Creating cannot separate them and Synced can. A condition is an output of the
			// PREVIOUS reconcile, never evidence about the external world -- but "the previous reconcile
			// errored" is a fact about us, which is exactly what is needed here.
			//
			// Reporting not-exists sends the runtime back to Create, which fails again and re-sets
			// Creating/ReconcileError. That is the honest steady state for a vendor that is refusing the
			// create: visibly stuck and retrying, rather than falsely Available. It is also why this does
			// not error -- an error here would replace the vendor's own explanation with ours.
			if createFailedMostRecently(mg) {
				log.Debug("No get or findby action found for the resource.")
				log.Info("The last reconcile errored, so this resource is not assumed to be up to date",
					"kind", mg.GetKind(), "name", mg.GetName())
				return controller.ExternalObservation{}, nil
			}
			// A KIND THAT DECLARES A GET VERB IS OBSERVABLE IN PRINCIPLE, so reaching here means the
			// IDENTIFIER is missing -- not that the resource cannot be looked at. Refuse to answer
			// (issue 682).
			//
			// IsResourceKnown collapses two different situations into one `false`: no get verb declared,
			// and a get verb whose request will not validate because its identifier is absent. Only the
			// second is a defect, and declaresVerb is what separates them.
			//
			// MEASURED, on a cluster against real GitHub. A duplicate create answered 303, Go's client
			// followed it, the 200 list body was read as the created object, and populateStatusFields
			// skipped every identifier it could not find in it -- silently, with a bare `continue`. The
			// CR then reached this branch and was reported Ready=True/Available, with no HTTP request
			// made, for as long as it existed. GitHub held the policy; the CR held nothing.
			//
			// NOT not-exists, deliberately. That sends the runtime back to Create, and on a vendor that
			// mints the identifier it duplicates the resource on every pass. Both plausible answers are
			// destructive in opposite directions.
			//
			// WRAPPED IN ReadyAssessed, which is load-bearing: handleObserve's error path otherwise
			// replaces whatever Ready holds with ObserveFailed, so the reason naming the cause would be
			// gone and the operator would be told "could not observe" -- a true statement that hides
			// which of eight reasons applied. Same contract the async failure branch uses.
			if declaresVerb(clientInfo.Resource.VerbsDescription, string(apiaction.Get)) {
				detail := fmt.Sprintf("the create reported success but no identifier was recorded in status, "+
					"so the %s cannot be addressed; this kind declares a get verb but no findby, so it cannot "+
					"be re-found either. The external resource MAY EXIST and be unreferenced -- do not delete "+
					"this resource to clear the condition, because that would orphan it", mg.GetKind())
				log.Info("Refusing to assume up-to-date: no identifier was ever recorded",
					"kind", mg.GetKind(), "name", mg.GetName())
				if cerr := unstructuredtools.SetConditions(mg, customcondition.NoIdentifierRecorded(detail)); cerr != nil {
					log.Error(cerr, "Setting condition")
					return controller.ExternalObservation{}, cerr
				}
				if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); uerr != nil {
					log.Error(uerr, "Updating status")
					return controller.ExternalObservation{}, uerr
				}
				return controller.ExternalObservation{}, controller.ReadyAssessed(errors.New(detail))
			}

			// A kind declaring NEITHER get NOR findby is unobservable by declaration, not by accident.
			// There is no better answer available for it, so this keeps the historical behaviour.
			log.Debug("API call not found", "action", apiaction.FindBy)
			log.Debug("No get or findby action found for the resource.")
			log.Debug("Resource is assumed to be up-to-date.")
			// ASSERTED, NOT OBSERVED, AND THE REASON NOW SAYS SO (#709).
			//
			// This used to set condition.Available() -- Ready=True/Available, indistinguishable from a
			// resource whose existence a GET had actually confirmed. The runtime then stamps
			// ReconcileSuccess for Synced, because this handler returns no Synced of its own, so the CR
			// read Ready=True/Available + Synced=ReconcileSuccess whether or not its create ever landed.
			//
			// core-provider measured the consequence: their rollup reads a child's Ready=True as
			// childHealthy, so a parent composition read healthy over an assertion -- and, as they put it,
			// "the rollup can't tell an asserted True from an observed one".
			//
			// The STATUS stays True on purpose; see AssumedUpToDate for why Unknown would be worse.
			//
			// THE RETURN VALUE BELOW IS UNCHANGED, also on purpose. Reporting exists:false here would make
			// the runtime dispatch a create on every reconcile for a kind that can never be observed,
			// which is the duplicate-create shape. The defect was the asserted CONDITION, not the assumed
			// existence.
			return h.observeAssumedUpToDate(ctx, mg, cs, clientInfo, customcondition.AssumedUpToDate(
				"Resource is assumed to be up-to-date. API call not found for FindBy."), observeAction, log)
		}
		if err != nil {
			log.Error(err, "Building API call")
			return controller.ExternalObservation{}, err
		}
		// ISSUE 1296, AND THIS IS THE DANGEROUS ONE. Resolve the findby verb's dependent lookups and
		// resolvers BEFORE assembling the request. This used to pass a literal nil, so a declared
		// narrowing filter whose value comes from a resolver was silently left off the query -- which
		// does not fail, it WIDENS the listing, and the match below then adopts an object the CR does
		// not own. A resolution failure must fail the observe rather than issue the widened request.
		reqConfiguration, rerr := h.buildResolvedCallConfig(ctx, cs, clientInfo, callInfo, mg)
		if rerr != nil {
			log.Error(rerr, "Resolving request fields for the findby verb")
			return controller.ExternalObservation{}, rerr
		}
		if reqConfiguration == nil {
			log.Error(fmt.Errorf("error building call configuration"), "Building call configuration")
			return controller.ExternalObservation{}, fmt.Errorf("error building call configuration")
		}
		h.announceFindByQuery(ctx, mg, reqConfiguration, log)
		log.Debug("Performing FindBy API call", "path", callInfo.Path)
		response, err = apiCall(ctx, &http.Client{}, callInfo.Path, reqConfiguration)
		notfound := restclient.IsNotFoundError(err)
		if notfound && createInFlight(mg) {
			log.Debug("External resource not found while a create is in flight", "kind", mg.GetKind())
			// REPORT, DO NOT REFUSE (#485) -- the latched half.
			//
			// The verdict below is unchanged: during a genuine async create this IS the right answer. But the
			// same state held indefinitely is a resource reported converged that has never been observed, and
			// returning here means reportInferredAbsence (in the else-if) can never see it. Counting
			// consecutive latches separates a create in flight from one that will never land.
			h.reportLatchedInferredAbsence(ctx, mg, err, log)
			// We can stop here if the resource is not found and it is in pending state because it means that the resource is being created.
			return controller.ExternalObservation{
				ResourceExists:   true,
				ResourceUpToDate: true,
				RecheckAfter:     recheckAfter(pathAsyncCreatePendingFindBy, &clientInfo.Resource),
			}, nil
		} else if notfound {
			// REPORT, DO NOT REFUSE (#485).
			//
			// A synthesised 404 -- findby listed successfully and no item matched -- and a vendor 404 are
			// both not-found here, and the runtime creates on either. That is DELIBERATE and documented at
			// restclient.go's Exhausted branch: "For Observe the distinction does not matter -- not-exists
			// is the right conclusion and creating is the intent." Refusing absence instead would stop the
			// FIRST create of every findby-only kind; 37 such kinds were measured across two consumers.
			//
			// But the two are not equally trustworthy, and the difference is invisible today. A matching
			// failure can come from a truncated listing, an envelope that resolves to the wrong collection,
			// or identifiers absent from the item shape -- none of which is absence. Measured by
			// aruba-provider-kog: a findby blinded by a bad offset produced reason=Creating and a create the
			// vendor refused with 400. For a name-constrained kind the outcome is a resource stuck retrying;
			// for an unconstrained one it is a duplicate. NOTHING APPEARS AT THE VENDOR TO SEE in the first
			// case, which is why it needs a signal rather than a refusal.
			//
			// AN EVENT RATHER THAN A CONDITION, and that is not a preference. The runtime owns the
			// conditions on this path -- worker.go sets Synced=ReconcileSuccess or ReconcileError after
			// every create -- so a condition set here is overwritten on the very next step, every time. The
			// comment above at the Creating branch says it plainly: a condition is an output of the previous
			// reconcile, not evidence about the world. The event is what survives to `kubectl describe`, and
			// it supplies the one thing the subsequent create's own condition cannot: why a create was
			// attempted at all.
			h.reportInferredAbsence(ctx, mg, err, log)
			// This observe did NOT take the latch, so any latched count belongs to a state that has ended.
			// A no-op unless something is recorded.
			if cerr := h.clearLatchedAbsence(ctx, mg); cerr != nil {
				log.Debug("Could not clear the latched-absence count", "error", cerr)
			}
			log.Debug("External resource not found", "kind", mg.GetKind())
			return controller.ExternalObservation{
				ResourceExists:   false,
				ResourceUpToDate: false,
			}, nil
		}
		if err != nil {
			log.Error(err, "Performing REST call")
			logVendorBody(log, "findby", mg, err)
			// Two sibling markers, two reasons, and the contradiction is tested first (issue 1266). The
			// order cannot matter today because neither type wraps the other, and it is written this way
			// so that if they ever do overlap the narrower case still wins rather than silently
			// reporting spec-clears-it for something a later pass may clear by itself.
			if pagination.IsContradictedTotal(err) {
				return controller.ExternalObservation{}, h.observePaginationTotalContradicted(ctx, mg, err, log)
			}
			if pagination.IsDeclarationError(err) {
				return controller.ExternalObservation{}, h.observePaginationNotWalkable(ctx, mg, err, log)
			}
			return controller.ExternalObservation{}, h.observeAuthorizationDenied(ctx, mg, "findby", err, log)
		}

		// An OR identifier policy -- THE DEFAULT when identifiersMatchPolicy is omitted -- adopts on the
		// FIRST declared identifier whose value agrees and never looks at the rest. So with two or more
		// identifiers declared, the adoption rests on exactly one of them. That is how a CR naming one
		// object adopted a DIFFERENT one through a single non-unique identifier, reported Synced=True
		// against it, and then deleted it (#444).
		//
		// Said here because this is the innermost layer that has a logger: nothing in the restclient
		// package logs, so the matcher carries the basis of its decision up on the Response. Same shape as
		// the DiscardedServerURLs report in clientset.go.
		//
		// INFO, not DEBUG. RDC's chart does not turn debug on, so a Debug line would be invisible in a
		// default install -- and this one names the precondition for deleting a vendor resource the CR
		// never identified. It is also rate-limited by construction: at most one line per findby reconcile
		// of an affected CR, and none at all for a kind declaring one identifier or asking for AND.
		//
		// Purely diagnostic: the adopted item is whatever it was before this line existed.
		if response.MatchReport != nil {
			log.Info("findby adopted an external resource on a SUBSET of the declared identifiers: the OR "+
				"identifier match policy returns on the first identifier that agrees, so the identifiers "+
				"listed as notConsulted were never compared. If one of those is the discriminating "+
				"identifier, this may be the wrong object. Declare identifiersMatchPolicy: AND to require "+
				"all of them to agree",
				"kind", mg.GetKind(),
				"name", mg.GetName(),
				"matchedIdentifier", response.MatchReport.MatchedIdentifier,
				"notConsulted", response.MatchReport.NotConsulted,
				"declaredIdentifiers", response.MatchReport.Declared(),
				"consultedAbsentFromItem", response.MatchReport.AbsentFromItem,
				"consultedPresentButDiffering", response.MatchReport.PresentButDiffering,
				"unparseableIdentifierPaths", response.MatchReport.Unparseable)
		}
	}

	// Body-based absence: some APIs signal "not found" with a successful (2xx) body rather than a 404/other
	// status code (which notFoundCodes already handles). If a NotFoundBody predicate is declared for the
	// observe verb and it matches, treat the resource as not existing so the reconciler (re)creates it. The
	// predicate reads the RAW response (before normalization), so it must be written against the API shape:
	//   - get:    the whole GET body — e.g. a wrapper with an empty list (.items|length==0), a {"deleted":
	//             true} flag, or a state field ({"status":"NOT_FOUND"}).
	//   - findby: the SINGLE matched item (a no-match already returned not-found above via the client's 404,
	//             so this block is only reached on a match) — use it for a tombstone/soft-deleted match such
	//             as .status == "deleted"; a list-shaped predicate is meaningless against a single item.
	// It is skipped while a create is in flight: the trigger has fired and the GET may return a transient
	// provisioning body the predicate could read as absent, which would re-trigger Create in a loop -- the
	// same reason the notfound handlers above defer to createInFlight. It keys on createInFlight and NOT on
	// the Pending condition for issue 1302: a DECLINED create leaves that condition set for ever, which
	// skipped this predicate for ever, so a genuinely tombstoned resource was never recreated either.
	if prog := notFoundBodyForAction(clientInfo.Resource.VerbsDescription, observeAction); prog != nil &&
		response.ResponseBody != nil && !createInFlight(mg) {
		absent, perr := evalNotFoundBody(ctx, prog, response.ResponseBody)
		if perr != nil {
			log.Error(perr, "Evaluating notFoundBody predicate")
			return controller.ExternalObservation{}, perr
		}
		if absent {
			log.Debug("External resource treated as not found by notFoundBody predicate", "kind", mg.GetKind())
			return controller.ExternalObservation{
				ResourceExists:   false,
				ResourceUpToDate: false,
			}, nil
		}
	}

	// Response can be nil if the API does not return anything with a proper status code (204 No Content, 304 Not Modified) on an Observe call.
	// In this case, we assume the resource is up-to-date.
	if response.ResponseBody == nil {
		cond := condition.Available()
		cond.Message = "Resource is assumed to be up-to-date. Returned body is nil."
		log.Debug("Resource is assumed to be up-to-date. Returned body is nil.")
		return h.observeAssumedUpToDate(ctx, mg, cs, clientInfo, cond, observeAction, log)
	}
	// If we have a response body, we try to populate status fields and check if the resource is up-to-date by comparing spec vs remote resource.
	b, ok := response.ResponseBody.(map[string]interface{})
	if !ok {
		log.Error(fmt.Errorf("body is not an object"), "Performing REST call")
		return controller.ExternalObservation{}, fmt.Errorf("body is not an object")
	}
	// Normalize the observed body into the CR-domain shape (response fieldMapping) before it feeds both
	// status population and drift comparison, so those keep working unchanged.
	//
	// UNLESS findby already did it. findby must normalize before it matches, because the match compares
	// the item against the CR and therefore needs it in the CR's shape (#145) -- so the body it returns is
	// already normalized. Running the transforms again is not a harmless repeat: whole-document jq is not
	// guaranteed idempotent, and a per-entry fieldMapping lifts a value and then REMOVES its source, so a
	// second pass looks for a source that is no longer there.
	if response.Normalized {
		log.Debug("Response already normalized by findby; skipping the observe-path normalization",
			"action", observeAction)
	} else if err := fieldmapping.NormalizeResponseBody(ctx, clientInfo.Resource.VerbsDescription, []string{observeAction}, b); err != nil {
		log.Error(err, "Normalizing response body (fieldMapping)")
		return controller.ExternalObservation{}, err
	}
	// Record whether this observe had a body to populate status FROM. A declared status field absent after
	// a body WAS obtained means the API did not send it; absent after NO body means nothing was read, and
	// the absence is not evidence about the external resource (#233). Those were indistinguishable from
	// the CR, and the second is the one that silently hides a resource's failure reason.
	//
	// Set inside each branch rather than once above, because the two branches persist differently: the
	// body path already writes status below, while the bodyless path did not write at all. A condition set
	// on the bodyless path without its own write would be computed, applied to an in-memory object and
	// dropped -- the same way the drift reason was lost in #213.
	if b == nil {
		changed, cerr := setObservedIfChanged(mg, customcondition.NotObserved(
			fmt.Sprintf("observe action %q returned no body", observeAction)))
		if cerr != nil {
			log.Error(cerr, "Setting the Observed condition")
			return controller.ExternalObservation{}, cerr
		}
		// Only write when the condition actually transitioned. This path has no other reason to write, so
		// an unguarded write here would issue one API update per reconcile, forever, for any resource
		// whose observe never returns a body.
		if changed {
			if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, customcondition.TypeObserved)); uerr != nil {
				log.Error(uerr, "Updating status")
				return controller.ExternalObservation{}, uerr
			}
		}
	}

	// Whether the drift comparison below ran AND agreed this pass; read by the spec-change check (#1050), which
	// must not credit a comparison that never looked.
	comparisonAgreed := false
	if b != nil {
		// No write guard needed here -- this path writes status unconditionally below for the populated
		// fields -- but the change check still matters, so the timestamp marks the transition rather than
		// the latest reconcile.
		if _, cerr := setObservedIfChanged(mg, customcondition.Observed()); cerr != nil {
			log.Error(cerr, "Setting the Observed condition")
			return controller.ExternalObservation{}, cerr
		}
		err = populateStatusFields(clientInfo, mg, b)
		if err != nil {
			log.Error(err, "Populating status fields (identifiers and additionalStatusFields)")
			return controller.ExternalObservation{}, err
		}

		mg, err = h.updateStatusRetrying(ctx, mg, reapplyAll(reapplyConditionTypes(mg, customcondition.TypeObserved), func(f *unstructured.Unstructured) error { return populateStatusFields(clientInfo, f, b) }))
		if err != nil {
			log.Error(err, "Updating status")
			return controller.ExternalObservation{}, err
		}

		// scopeFields = identifiers + additionalStatusFields, consulted only when compareScope restricts drift
		// to that set. Built as a fresh slice so appending never aliases the Resource's identifier slice.
		scopeFields := slices.Concat(clientInfo.Resource.Identifiers, clientInfo.Resource.AdditionalStatusFields)

		// compareScope: updatable narrows drift to the fields the UPDATE verb's request body can express.
		// Anything outside that set cannot be fixed by an update, so comparing it would loop: difference
		// found -> update issued that cannot carry the field -> nothing changes -> difference found again.
		if clientInfo.Resource.CompareScope == compareScopeUpdatable {
			var updatable []string
			var uerr error
			for _, v := range clientInfo.Resource.VerbsDescription {
				if !strings.EqualFold(v.Action, string(apiaction.Update)) {
					continue
				}
				// The UPDATE verb's document: compareScope "updatable" asks which spec fields that verb's
				// body can express, so asking the observe verb's document would answer about the wrong
				// operation (#220).
				var ucli restclient.UnstructuredClientInterface
				ucli, uerr = cs.For(ctx, string(apiaction.Update))
				if uerr != nil {
					break
				}
				updatable, uerr = ucli.UpdatableBodyPaths(v.Method, v.Path)
				break
			}
			if uerr != nil {
				log.Error(uerr, "Deriving updatable fields for drift comparison")
				return controller.ExternalObservation{}, uerr
			}
			// No update verb, or one without a JSON body, means nothing about this resource is
			// fixable by an update -- so nothing should be reported as drift.
			scopeFields = updatable
		}
		// Set-typed arrays: one declared `uniqueItems: true` with scalar items IS a set, so a vendor
		// returning its members in a different order is not drift. Keycloak stores a realm's
		// enabledEventTypes as a Java Set and returns it in hash order, which made 23 unchanged names
		// report drift on every resync and re-PUT the realm every three minutes (#617).
		//
		// Read from the UPDATE verb's document, for the same reason compareScope=updatable is (#220):
		// that is the operation whose request body declares what the spec's writable fields look like.
		//
		// DERIVED UNCONDITIONALLY, unlike scopeFields: whether an array is a set does not depend on the
		// compareScope, and gating it on one would have made the fix invisible for every resource that
		// does not narrow its drift scope.
		//
		// A FAILURE HERE DOES NOT FAIL THE RECONCILE. Without these paths every array is compared
		// positionally, which is what this code did before -- so the cost of a derivation error is the
		// old behaviour rather than a stalled resource. It is logged rather than swallowed, because the
		// old behaviour includes the re-PUT loop and nobody should have to infer that from silence.
		//
		// BOTH HALVES FROM THE SAME CLIENT AND THE SAME OPERATION, in one loop. Deriving the map-list
		// keys in a second loop would be two chances to pick a different verb or a different client
		// for one comparison, with nothing to catch the mismatch -- the two are one fact about one
		// operation, which is why they travel as one value.
		var listSemantics comparison.ListSemantics
		var strippedPaths []string
		for i := range clientInfo.Resource.VerbsDescription {
			v := &clientInfo.Resource.VerbsDescription[i]
			if !strings.EqualFold(v.Action, string(apiaction.Update)) {
				continue
			}
			// DERIVED FIRST AND UNCONDITIONALLY, because it needs no client and no document: the
			// resolver sources come from the RestDefinition's own fieldMapping (#663). A document that
			// cannot be read degrades the ARRAY comparison to positional, which is the old behaviour;
			// it must not also un-strip the resolver pointers, because that reinstates a defect that
			// burns real vendor writes.
			strippedPaths = resolverSourcePaths(v)

			ucli, serr := cs.For(ctx, string(apiaction.Update))
			if serr != nil {
				log.Error(serr, "Deriving list semantics for drift comparison; every array will be compared positionally")
				break
			}
			listSemantics.SetPaths, serr = ucli.SetTypedArrayPaths(v.Method, v.Path)
			if serr != nil {
				log.Error(serr, "Deriving set-typed array paths for drift comparison; every array will be compared positionally")
				listSemantics.SetPaths = nil
			}
			listSemantics.MapListKeys, serr = ucli.ListMapKeyPaths(v.Method, v.Path)
			if serr != nil {
				log.Error(serr, "Deriving map-list keys for drift comparison; arrays of objects will be compared positionally")
				listSemantics.MapListKeys = nil
			}
			listSemantics.ExactMapPaths, serr = ucli.ExactMapPaths(v.Method, v.Path)
			if serr != nil {
				log.Error(serr, "Deriving exactly-owned map paths for drift comparison; a remote key the custom resource does not name will not be drift")
				listSemantics.ExactMapPaths = nil
			}
			break
		}

		// WithCaseFoldPaths carries identifierComparison: caseFold into drift for the declared identifiers
		// only (#1007), under every compareScope. Same single build site, same reason.
		//
		// WithRequiredPaths is what makes a DECLARED-but-absent spec path count as drift (issue 886).
		//
		// Wired HERE, at the one place the drift comparer is built, so it cannot diverge from the
		// stripped-paths configuration beside it. A declaration that reached the Comparer but not this
		// call would be dead configuration: the CRD would accept it and nothing would read it.
		//
		// HOISTED TO A VARIABLE so the agreement question below is asked with the SAME comparer. Issue
		// 1314's omitUnchanged needs to know which declared fields the vendor already agrees with, and
		// asking that with a differently-configured comparer would let it report a difference that drift
		// correctly ignored -- a reordered set-typed array being the case that actually happened (#617).
		driftComparer := listSemantics.Comparer().
			WithStrippedPaths(strippedPaths).
			WithRequiredPaths(clientInfo.Resource.RequirePresentFields).
			WithCaseFoldPaths(identifierCaseFoldPaths(&clientInfo.Resource))

		res, err := isCRUpdated(mg, b, clientInfo.Resource.CompareScope, scopeFields, driftComparer)
		if err != nil {
			log.Error(err, "Checking if CR is updated")
			return controller.ExternalObservation{}, err
		}

		// WHICH DECLARED FIELDS THE VENDOR ALREADY AGREES WITH (issue 1314), recorded here because this is
		// the only place that holds the vendor's current body and the configured comparer at once. Update
		// consults the record to leave an unchanged field out of its request body; see omit_unchanged.go
		// for why presence in the body is tested separately from the comparison.
		//
		// UNCONDITIONAL ON DRIFT. A resource that differs on one field may agree on another, and the
		// per-field answer is the whole point: gating this on `res.IsEqual` would record nothing for
		// exactly the resources an update is about to be issued for.
		//
		// COSTS NOTHING FOR A RESOURCE THAT DOES NOT USE THE FEATURE: with no declared list the set is
		// empty and recordAgreedFields writes only when it has something to remove.
		//
		// A FAILURE HERE DOES NOT FAIL THE RECONCILE, but it is logged rather than swallowed. The stale
		// record could let Update omit a field the vendor has since drifted on, which delays that field's
		// repair by one more poll -- it does not hide the drift, which this same comparison has already
		// reported and which keeps the resource not Ready. Stalling the resource instead would be the
		// larger harm, and the next observe recomputes the set from a fresh body.
		if listed := omitUnchangedFields(clientInfo.Resource.VerbsDescription); len(listed) > 0 {
			agreed := agreeingFields(driftComparer, specFields(mg), b, listed)
			if aerr := h.recordAgreedFields(ctx, mg, agreed); aerr != nil {
				log.Error(aerr, "Recording which fields the external resource agrees with; an unchanged field may be re-sent, or a drifted one left out for one more poll",
					"kind", mg.GetKind(), "declared", listed)
			}
		}

		// WARN BEFORE AN UPDATE DELETES KEYS THE CR CANNOT EXPRESS (issue 400).
		//
		// Here, and not in Update, because HERE is where the vendor's current body is already in hand --
		// `b` is the response the comparison above just read. Detecting it in Update would need either an
		// extra request on every kind or a value carried across two handler calls; this costs nothing.
		//
		// Reported whether or not the comparison found drift. The deletion happens on ANY update, and an
		// update is also reachable from the informer's spec-change path which never passes through this
		// comparison -- so gating the warning on drift would make it silent for exactly the author who
		// edits a partial map and triggers the write themselves.
		//
		// Best-effort throughout: a failure to resolve the update verb's body must not fail an observation
		// that has already succeeded. The warning is a diagnostic about a declaration, and losing it is
		// strictly better than wedging the resource it describes.
		if bodyFields, berr := h.updateBodyFields(ctx, cs, clientInfo); berr != nil {
			log.Debug("Could not resolve the update verb's body fields; skipping the unmodelled-key check",
				"error", berr)
		} else if len(bodyFields) > 0 {
			if found := remoteOnlyBodyKeys(specFields(mg), b, bodyFields); len(found) > 0 {
				// The UPDATE verb's partial set, because that is the verb whose body this warns about.
				// Free here: clientInfo already carries the verbs, so no extra request and no value
				// threaded across handler calls -- the same reason the detection itself lives here.
				partial := partialFieldsFor(clientInfo.Resource.VerbsDescription, string(apiaction.Update))
				h.reportUnmodelledKeys(ctx, mg, found, partial, log)
			}
		}
		if !res.IsEqual {
			return h.observeDrift(ctx, mg, res, log)
		}
		comparisonAgreed = true
		// The comparison agrees, so any recorded non-convergence is stale.
		if cerr := h.clearLatchedAbsence(ctx, mg); cerr != nil {
			log.Debug("Could not clear the latched-absence count", "error", cerr)
		}
		if cerr := h.clearInferredAbsence(ctx, mg); cerr != nil {
			log.Debug("Could not clear the inferred-absence count", "error", cerr)
		}
		if cerr := h.clearDriftRepeats(ctx, mg); cerr != nil {
			return controller.ExternalObservation{}, cerr
		}
	}
	return h.finishObservation(ctx, mg, cs, clientInfo, comparisonAgreed, b, observeAction, log)
}

// priorRefusalCondition returns the Ready condition already on mg when it records a create (or other verb)
// that was REFUSED and cannot succeed until something outside the CR changes -- the verb IS reissued on
// every resync, which is what lets a later grant recover without intervention (and removing that retry
// reintroduced issue 818's undeletable CR): Ready=False with reason CreateFailed (host-policy refusal, issue
// 1107) or AuthorizationDenied (a 403, written by createAuthorizationDeniedResult / stopOnAuthorizationDenied).
// nil otherwise. Both are reachable on a neither-verb kind: Create runs for any kind with a create verb, and
// the runtime persists the CreateResult conditions before the next Observe.
func priorRefusalCondition(mg *unstructured.Unstructured) *metav1.Condition {
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type != condition.TypeReady || c.Status != metav1.ConditionFalse {
			continue
		}
		if c.Reason == customcondition.ReasonCreateFailed || c.Reason == customcondition.ReasonAuthorizationDenied {
			c := c
			return &c
		}
	}
	return nil
}

// observeAssumedUpToDate is the return of the two observe paths that ASSERT up-to-date without comparing
// anything: a kind declaring neither get nor findby, and an observe whose response body is nil (204/304).
// Issue 1079: both used to return before finishObservation, so assessSpecChange never ran and an edit the kind
// cannot send was Ready=True forever with nothing saying so.
//
// No comparison ran, so nothing is covered (comparisonRan=false): a changed field is reported unless an
// update would carry it, which is exactly what assessSpecChange says when it is reached from the tail.
//
// ResourceUpToDate STAYS true, on a report as on the assumption. Flipping it would make the runtime compute
// updateWithheld = exists && !upToDate && !May(Update) and report UpdateNotDeclared on every pass of every
// healthy create-only kind. A reported spec change keeps it true for the same reason finishObservation does:
// the specific reason replaces the generic one.
//
// assessSpecChange runs FIRST: its annotation write rebinds mg, so the in-memory condition is set after it.
func (h *handler) observeAssumedUpToDate(ctx context.Context, mg *unstructured.Unstructured, cs *clientSet, clientInfo *getter.Info, assumed metav1.Condition, observeAction string, log logging.Logger) (controller.ExternalObservation, error) {
	obs := controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}
	cond := assumed
	// assessSpecChange runs UNCONDITIONALLY and first (see above): its baseline and adoption writes are
	// bookkeeping that must not depend on which condition ends up reported.
	scope := h.specChangeScopeFor(ctx, cs, &clientInfo.Resource, false, mg, nil, observeAction)
	specCond := h.assessSpecChange(ctx, mg, scope, log)
	refusal := priorRefusalCondition(mg)
	// Issue 1109. ASSERTING up-to-date is not evidence that an earlier refusal was lifted. On a kind
	// declaring neither get nor findby, a create refused by the host policy (or the API) reads
	// Ready=False/CreateFailed (or AuthorizationDenied) after issue 1107; this write used to replace it
	// with Ready=True/AssumedUpToDate at the next resync, erasing the only record that nothing was ever
	// created. Same shape as finishObservation's createUnreachableCondition: consult what is already
	// on the object before writing the assumed-healthy condition.
	//
	// PRECEDENCE against a spec-change condition depends on scope.NoUpdate (the kind declares no update
	// verb, the same predicate assessSpecChange uses to pick SpecChangeNoUpdateVerb):
	//   - NoUpdate: the REFUSAL wins (issue 1115). Such a kind cannot apply the spec edit at all, so
	//     SpecChangeNoUpdateVerb tells the operator nothing actionable, while CreateFailed names the remedy
	//     (delete and recreate) and records that nothing was ever created.
	//   - an update verb is declared: the SPEC-CHANGE condition still wins, since the edit is applicable
	//     and is the newer, more specific problem.
	switch {
	case refusal != nil && (specCond == nil || scope.NoUpdate):
		log.Debug("Keeping the recorded create refusal over the assumed up-to-date condition",
			"kind", mg.GetKind(), "reason", refusal.Reason, "specChangeSuppressed", specCond != nil)
		cond = *refusal
		// #1115. The one case where re-driving create is correct rather than a duplicate: the create was
		// REFUSED (nothing exists) and the policy that refused it has since changed. ResourceUpToDate stays
		// true (see above). Bounded: a re-refusal re-stamps the new digest, so the next pass is equal.
		if h.policyChangedSinceRefusal(ctx, mg, cs, refusal, log) {
			obs.ResourceExists = false
		}
	case specCond != nil:
		log.Info("A spec edit this kind cannot apply", "kind", mg.GetKind(), "message", specCond.Message)
		cond = *specCond
	}
	if err := unstructuredtools.SetConditions(mg, cond); err != nil {
		log.Error(err, "Setting condition")
		return controller.ExternalObservation{}, err
	}
	if _, err := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); err != nil {
		log.Error(err, "Updating status")
		return obs, err
	}
	return obs, nil
}

// finishObservation is the tail of Observe: everything after the drift comparison agreed (or never ran).
// EXTRACTED UNCHANGED so the spec-change check and the observedGeneration stamp it gates can be driven by a
// test without standing up an OAS document and a vendor (the same reason observeDrift is a method).
func (h *handler) finishObservation(ctx context.Context, mg *unstructured.Unstructured, cs *clientSet, clientInfo *getter.Info, comparisonAgreed bool, observed map[string]interface{}, observeAction string, log logging.Logger) (controller.ExternalObservation, error) {
	var err error
	// A SPEC EDIT THIS KIND CANNOT APPLY IS ALSO INVISIBLE TO THE COMPARISON (#1050).
	//
	// "The comparison agreed" is true here for a field it never looked at, so reaching this line does not mean
	// the CR's spec was applied. See spec_change.go for the digest this compares and for the limitation that an
	// edit dropped before the digest existed is invisible.
	//
	// BEFORE the resolver-digest bootstrap below and before any in-memory status change: the annotation write
	// rebinds mg to the apiserver's copy.
	specScope := h.specChangeScopeFor(ctx, cs, &clientInfo.Resource, comparisonAgreed, mg, observed, observeAction)
	specCond := h.assessSpecChange(ctx, mg, specScope, log)
	if specCond != nil {
		// Reported and persisted here, WITHOUT the observedGeneration stamp: that stamp asserts convergence
		// at this generation, and for this population the change was never sent (measured on a cluster as
		// generation=2, observedGeneration=2 after a dropped edit).
		//
		// ResourceUpToDate=true: there is nothing an update could do. The runtime writes UpdateNotDeclared
		// only for !upToDate, so it does not overwrite this.
		if serr := unstructuredtools.SetConditions(mg, *specCond); serr != nil {
			log.Error(serr, "Setting condition")
			return controller.ExternalObservation{}, serr
		}
		if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, specCond.Type)); uerr != nil {
			log.Error(uerr, "Updating status")
			return controller.ExternalObservation{}, uerr
		}
		log.Info("A spec edit this kind cannot apply", "kind", mg.GetKind(), "message", specCond.Message)
		return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
	}
	// SECRET ROTATION IS DRIFT THE CONTENT COMPARISON CANNOT SEE (#598).
	//
	// A value sourced from a Secret does not appear in the CR's spec -- its mapping points at a
	// secretRef, not at a spec path -- and a vendor that masks it does not return it in the observe
	// body either. So isCRUpdated above compares nothing that moves when the Secret's content
	// changes, and the rotated value is never pushed. That is the defect; the digest is a channel for
	// exactly that one difference.
	//
	// It runs only AFTER the content comparison agreed, deliberately. A resource that is already
	// drifting gets an update anyway, so spending a Secret read to reach the same verdict buys
	// nothing.
	digestNow, digestInScope, derr := h.resolverDigestNow(ctx, &clientInfo.Resource, mg)
	if derr != nil {
		// NOT FATAL TO THE OBSERVATION. Refusing to report whether the resource exists and matches its
		// spec, because one detector could not run, would turn a credential problem into a resource
		// problem on a resource that may be perfectly healthy.
		//
		// BUT IT IS NOT SILENT ANY MORE, AND THE COMMENT HERE USED TO SAY IT NEED NOT BE. It claimed
		// "the write path reports it loudly with a field-specific message the moment any create or
		// update is attempted" -- true of the REFERENCED Secret, whose failure breaks resolution and
		// fails the write visibly, and FALSE of the digest key, which no write path touches. With the
		// key unreadable, resolution, creates and updates all succeed, the resource reads as healthy,
		// and rotation detection is off indefinitely with one log line per pass to show for it. That is
		// the silence issue 598 exists to prevent, reintroduced by 598's own fix. Found by
		// azuredevops-provider-kog asking what the operator would actually SEE.
		log.Error(derr, "Could not compute the secretRef resolver digest; a rotation is undetected this pass",
			"kind", mg.GetKind())
		digestInScope = false
		// AFTER THE GRACE WINDOW ONLY. See digestKeyFirstFailureAt: a fresh install can fail the first
		// pass or two on RBAC propagation alone, and False on every resource of a healthy new install
		// is an alarm people learn to ignore.
		// ONLY A KEY PROBLEM GETS THE KEY CONDITION. resolverDigestNow also fails when the sources
		// cannot be resolved or a REFERENCED Secret cannot be read, and reporting those as "cannot read
		// Secret <the key>" would name the wrong Secret and the wrong cause on a resource whose real
		// problem is its own credential. Those two keep logging only, which is right: a referenced
		// Secret that cannot be read breaks resolution and fails the next create or update visibly.
		if errors.Is(derr, errDigestKeyUnavailable) && h.noteDigestKeyFailure(time.Now()) {
			want := customcondition.ResolverDigestKeyUnavailable(h.digestKeySecretName())
			changed, cerr := setConditionIfChanged(mg, want)
			if cerr != nil {
				log.Error(cerr, "Setting the resolver-digest key condition")
				return controller.ExternalObservation{}, cerr
			}
			// ONE WRITE PER TRANSITION. This branch is reached on every poll while the key is
			// unreadable, so an unguarded write would be one API update per reconcile, forever, for
			// exactly the consumers already worst affected -- the same reasoning as the pruned-field
			// branch below.
			if changed {
				if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, want.Type)); uerr != nil {
					log.Error(uerr, "Updating status")
					return controller.ExternalObservation{}, uerr
				}
			}
		}
	} else {
		// Ends the grace window -- BUT ONLY IF THE KEY WAS ACTUALLY READ.
		//
		// "No key needed" is not "key read", and conflating the two silenced the condition entirely on
		// any kind with a mixed population. resolverDigestNow returns ("", false, nil) for a resource
		// with no secretRef sources, BEFORE it ever touches the key, and that lands here. The grace
		// clock is one per controller, shared by every resource of the kind, so each pass of a
		// resource without a secretRef reset the window for all of them. If such a resource came round
		// more often than the grace period -- two minutes by default -- the condition could never
		// appear at all, and a lost key produced nothing but a log line.
		//
		// MEASURED by keycloak-provider-kog (issue 1365) on a kind with three secretRef resources and
		// one without: 240 s with no key, grace at the default 2 minutes, and the condition never
		// appeared. The previous comment here said this was "kept unconditional rather than guarded,
		// so the clock stays correct if that caching is ever revisited" -- I chose unconditional
		// deliberately, to be safe against a hypothetical change, and that choice was the defect.
		// Guarding costs nothing if the caching is revisited: a revisited cache would produce real key
		// reads, which are exactly what this guard admits.
		if digestInScope {
			h.noteDigestKeySuccess()
		}
		// THE WAY OUT, AND DELIBERATELY NARROW. Only a resource currently reporting the key as
		// unavailable is moved, and only once the digest can actually be computed again.
		//
		// A blanket "set Recorded on every success" would overwrite AdoptedWithoutComparison on the
		// next poll and destroy the record of a skipped comparison, which is a fact about that
		// resource and not a transient state.
		//
		// DECIDED, because it is a judgement and consumers test what is decided: a key-unavailable
		// episode SUPERSEDES an earlier adoption notice. When the key returns, the resource reports
		// DigestRecorded and the earlier adoption is not restored. The newer and more useful fact is
		// "detection works now"; re-asserting an adoption that happened before an outage would be
		// misleading about ordering. A resource that never saw the failure keeps its adoption.
		//
		// RESIDUAL, named rather than hidden: a resource that leaves scope entirely (its last
		// secretRef removed) while reporting key-unavailable keeps that condition, because there is no
		// digest to record and no not-applicable state to move it to. Bounded and visible.
		if digestInScope && recordedDigestConditionReason(mg) == customcondition.ReasonResolverDigestKeyUnavailable {
			want := customcondition.ResolverDigestRecorded()
			changed, cerr := setConditionIfChanged(mg, want)
			if cerr != nil {
				log.Error(cerr, "Clearing the resolver-digest key condition")
				return controller.ExternalObservation{}, cerr
			}
			if changed {
				if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, want.Type)); uerr != nil {
					log.Error(uerr, "Updating status")
					return controller.ExternalObservation{}, uerr
				}
			}
		}
	}
	bootstrappedDigest := false
	// Set only by the adoption branch, and read at the read-back below. `adoptedFromVersion` is the tag
	// the PREVIOUS digest carried, which is "untagged" for everything the unkeyed scheme wrote.
	adoptedWithoutComparison := false
	adoptedFromVersion := ""
	adoptedCause := ""
	// THE BASIS FOR THE COMPARE-AND-SET BELOW, captured before any branch sets the new value on mg. See
	// reapplyDigestCompareAndSet: the retry must not revert a digest someone else wrote in the window
	// between a failed status write and its refetch.
	digestBasis := recordedResolverDigest(mg)
	switch resolverDigestDecision(digestInScope, digestBasis, digestNow) {
	case digestNotApplicable:
		// NOTHING IS WRITTEN HERE -- no digest, and no condition. This is the common case: most kinds
		// reference no Secret at all, and a resource with nothing to fingerprint must not grow a
		// condition about a detector that does not apply to it.

	case digestUnchanged:
		// Steady state: the Secrets behind this resource are as they were when it was last written.

	case digestRotated:
		// DRIFT -- AND NOTHING IS RECORDED HERE, which is the load-bearing part. Writing the new
		// digest now would retire the difference before the update that acts on it has run; if
		// that update then failed, the next observe would compare equal and the rotation would be
		// lost permanently. Only Update's success path knows the value reached the vendor, so only
		// it records the digest.
		cond := condition.Unavailable()
		cond.Reason = "ResourceNotUpToDate"
		cond.Message = "a Secret referenced by this resource's update mapping has changed since the " +
			"last successful write, so its value must be pushed to the API"
		if serr := unstructuredtools.SetConditions(mg, cond); serr != nil {
			log.Error(serr, "Setting condition")
			return controller.ExternalObservation{}, serr
		}
		// Persisted here for the same reason the content-drift branch above persists: the runtime
		// answers !ResourceUpToDate by queueing an Update and returning, with no status write of
		// its own, so a condition only set in memory is discarded (#213).
		if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); uerr != nil {
			log.Error(uerr, "Updating status")
			return controller.ExternalObservation{}, uerr
		}
		log.Info("A referenced Secret changed; queueing an update to push it", "kind", mg.GetKind())
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil

	case digestNeedsBootstrap:
		// BOOTSTRAP. recorded == "" means either this resource has never had a digest written, or
		// the apiserver is PRUNING the field because its CRD predates it. Adopting the current
		// fingerprints is the correct answer to both: it issues no update now, and the first
		// rotation after this pass is detected normally.
		//
		// Treating "" as "differs from everything" instead would make a pruned field an update
		// loop -- compare, differ, update, write, pruned, compare, differ -- one vendor write per
		// poll, per CR, forever, on every consumer whose CRD is older than this feature. That is
		// why the absent case is a bootstrap and not a difference.
		//
		// Writing in Observe is safe here, and only here, precisely because this branch reports no
		// drift: there is no verdict for the write to retire.
		if serr := setResolverDigest(mg, digestNow); serr != nil {
			log.Error(serr, "Recording the resolver digest")
			return controller.ExternalObservation{}, serr
		}
		bootstrappedDigest = true

	case digestAdoptedWithoutComparison:
		// A digest this controller cannot compare: either from the unkeyed scheme it replaces, or
		// written under a key it no longer has. Adopt the current fingerprints and report NO drift -- see
		// the verdict's own comment for why adopting beats both "rotated" (one vendor write per CR
		// across the whole install, which is the defect being fixed) and a silent bootstrap.
		//
		// THE SAME WRITE AS THE BOOTSTRAP BRANCH, and safe for the same reason: this branch reports no
		// drift, so there is no verdict for the write to retire.
		if serr := setResolverDigest(mg, digestNow); serr != nil {
			log.Error(serr, "Recording the resolver digest")
			return controller.ExternalObservation{}, serr
		}
		bootstrappedDigest = true
		// REPORTED AT THE READ-BACK, not here, so that a PRUNED field reports being pruned instead --
		// detection being off entirely matters more than how the value that was not stored had been
		// arrived at. The version tag is captured now because the branch below runs after `mg` has been
		// replaced by the apiserver's copy, which already carries the new digest.
		adoptedWithoutComparison = true
		adoptedFromVersion = digestVersionTag(digestBasis)
		// THE CAUSE, because the version tag does not carry it: a digest written under a key this
		// controller no longer has is tagged `v2:` exactly like the current scheme, so "v2:" alone
		// tells a reader nothing about why a comparison was skipped. Re-derived here rather than
		// returned by the decision, which stays a pure verdict over two strings.
		if isLegacyUnkeyedDigest(digestBasis) {
			adoptedCause = "a digest from the scheme this controller replaces"
		} else {
			adoptedCause = "a digest written under a key this controller no longer has"
		}
	}

	log.Debug("Setting condition", "kind", mg.GetKind())
	// THE ONLY PLACE Ready is decided on this path. A resource whose create is its only write verb and
	// whose findby matches can never have that create queued, so reporting it Available would be the
	// inverted health signal issue 629 measured: the stuck resource reading Ready=True while a working
	// one reads Ready=False/Pending, so triage by CR health picks the broken one.
	readyCondition := condition.Available()
	unreachable := h.createUnreachableCondition(mg, &clientInfo.Resource, log)
	if unreachable != nil {
		readyCondition = *unreachable
	}
	err = unstructuredtools.SetConditions(mg, readyCondition)
	if err != nil {
		log.Error(err, "Setting condition")
		return controller.ExternalObservation{}, err
	}
	// status.observedGeneration (issue 466). crdgen declares the field in every generated status schema
	// and nothing wrote it, so a consumer's `.status.observedGeneration == .metadata.generation` gate
	// compared against ABSENT and never fired.
	//
	// STAMPED HERE AND NOWHERE ELSE ON THIS PATH, because this is the single write at which the pass
	// has succeeded end to end: existence was established, the drift comparison agreed, no latch or
	// refusal returned earlier, and Ready is being persisted Available. Every earlier write in Observe
	// persists a verdict that is NOT "converged at this generation" (a refusal, drift, a pending
	// update, a latched non-convergence), so stamping there would tell a gate the generation was
	// observed while the resource still differs from it.
	//
	// Not stamped when createUnreachableCondition downgraded Ready: that pass observed the vendor but
	// is reporting a stuck resource, and a stamp beside Ready=False would invite the very gate this
	// field exists for to read it as settled.
	//
	// The runtime does not write it on our behalf, by agreement with core-provider: what "observed"
	// means belongs to the handler that knows when it observed.
	if unreachable == nil {
		if err := statusprojection.SetObservedGeneration(mg); err != nil {
			log.Error(err, "Setting observedGeneration")
			return controller.ExternalObservation{}, err
		}
	}
	// observedGeneration stays unconditional -- updateStatusRetrying abandons the write outright if the
	// generation moved, so there is no interleaving for it to lose. The digest is compared, because
	// nothing else checks it and it is the one field an operator writes by hand.
	mg, err = h.updateStatusRetrying(ctx, mg, reapplyAll(reapplyConditionTypes(mg, condition.TypeReady), reapplyStatusKeys(mg, "observedGeneration"), reapplyDigestCompareAndSet(digestBasis, recordedResolverDigest(mg))))
	if err != nil {
		log.Error(err, "Updating status")
		return controller.ExternalObservation{}, err
	}

	// THE READ-BACK. `mg` is now the object the APISERVER RETURNED, so this is the one place that can
	// tell a digest that was written from one that was accepted and discarded.
	//
	// The generated status is a closed schema: oasgen-provider declares its properties and sets no
	// x-kubernetes-preserve-unknown-fields, so a CRD generated before this field existed prunes it.
	// The write still succeeds and still returns nil. Without this check the feature would be exactly
	// as inert as the defect it fixes, with nothing anywhere saying so -- and "silently inert" is the
	// thing #598 exists to stop. Loudly inert is acceptable.
	if bootstrappedDigest {
		// THREE CASES, NOT TWO, and the third is a bug azuredevops-provider-kog found by reading the
		// first build. `resolverDigestWasStored` only asks whether the field equals what this pass
		// wrote. When the compare-and-set correctly KEPT someone else's push, that is also "not equal"
		// -- and the two-case version then wrote FieldAbsent/False with a message saying the CRD does
		// not declare the field and to re-apply the RestDefinition. Both untrue, and it never healed:
		// the next pass pushes, Update records the digest without touching this condition, and every
		// later Observe finds the digest equal, so `bootstrappedDigest` is false and nothing rewrites
		// it. The resource said "rotation is not detected here" permanently, while detection worked.
		//
		// EMPTY is the only shape that means pruned. Anything else non-empty means somebody else wrote
		// the field, which is neither a pruned CRD nor an adoption this pass may claim.
		var want metav1.Condition
		announceAdoption := false
		switch {
		case resolverDigestWasStored(mg, digestNow):
			want = customcondition.ResolverDigestRecorded()
			if adoptedWithoutComparison {
				want = customcondition.ResolverDigestAdoptedWithoutComparison()
				announceAdoption = true
			}
		case recordedResolverDigest(mg) == "":
			// PRUNED. The write succeeded, returned no error, and the field is simply not there.
			want = customcondition.ResolverDigestFieldAbsent()
			log.Info("The resolver digest did not persist, so a Secret rotation will not be detected for "+
				"this resource: its CRD does not declare the field. Re-apply its RestDefinition to regenerate it",
				"kind", mg.GetKind(), "field", statusResolvedResolversDigest)
		default:
			// SOMEBODY ELSE WROTE IT, and the compare-and-set kept their value deliberately. No digest
			// condition is written this pass and no adoption is announced: this pass's digest is not
			// what the field holds, so neither claim would be true. The next Observe reaches a verdict
			// about whatever they wrote.
			log.Debug("The resolver digest field holds a value this pass did not write; leaving the "+
				"digest condition alone", "kind", mg.GetKind(), "field", statusResolvedResolversDigest)
		}
		if announceAdoption {
			// NOT "pre-upgrade": adoption has two causes and only one of them is an upgrade. After a
			// key is lost there was no upgrade at all, and the old wording sent a reader looking for
			// one. azuredevops-provider-kog caught this once the condition message had been made
			// cause-neutral and the event and log were left behind -- a correction written in one
			// place leaving its neighbours on the refuted wording.
			h.eventRecorder.Event(mg, event.Normal(reasonAdoptedWithoutComparison, "Observe",
				"Adopted a resolver digest that could not be compared with this controller's current one."))
			// NEITHER FIELD CAN CARRY A VALUE: one is a version tag, the other a count. The digest is
			// not logged either -- it is keyed, but a log is a different readership again and it buys
			// nothing here.
			adoptedSources, _ := resolverDigestSources(&clientInfo.Resource, mg)
			log.Info("Adopted a resolver digest that could not be compared",
				"cause", adoptedCause,
				"digestVersion", adoptedFromVersion,
				"sources", len(adoptedSources))
		}
		// An empty Type is the third case above: nothing to say, so nothing is written. Guarded rather
		// than returned early, so this block has one exit and the observation below stays the only
		// place that reports up-to-date.
		if want.Type != "" {
			changed, cerr := setConditionIfChanged(mg, want)
			if cerr != nil {
				log.Error(cerr, "Setting the resolver-digest condition")
				return controller.ExternalObservation{}, cerr
			}
			// Only on a real transition. This branch is reached on every poll for a resource whose
			// field is pruned, so an unguarded write here would be one API update per reconcile,
			// forever, for exactly the consumers already worst affected.
			if changed {
				if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, want.Type)); uerr != nil {
					log.Error(uerr, "Updating status")
					return controller.ExternalObservation{}, uerr
				}
			}
		}
	}

	log.Debug("External resource up-to-date", "kind", mg.GetKind())

	return controller.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: true,
	}, nil
}

// reportInferredAbsence emits a Warning Event when Observe's not-found verdict came from a 404 THIS
// CONTROLLER SYNTHESISED -- a findby that listed successfully and matched nothing -- rather than from one
// the vendor returned. It returns whether it reported, which is what makes the decision testable without
// standing up the whole Observe path.
//
// It changes no control flow and no condition. See the call site in Observe's findby branch for why this
// reports rather than refuses, and why an Event rather than a condition.
// FIRST CONTACT IS NOT A WARNING.
//
// A consumer measured this across two kinds of run: 5 of 5 emissions on their cluster were healthy first
// creates, and ZERO were pathological. That is not an accident of their fleet -- the first existence check
// of a findby-only resource MUST infer absence, because there is no id to GET yet and an empty listing is
// the only possible answer. So a Warning here fires once on every healthy resource of every findby-only
// kind (37 across two consumers), and `kubectl describe` on a perfectly good resource shows it.
//
// That is the same argument this PR applies to the latched path -- "reporting unconditionally there would
// be noisy during a normal async create" -- and it applies here too. I did not consider it on this path
// until the measurement arrived. A Warning that appears on every healthy create is one readers learn to
// skip, and then it cannot do its job in the blinded case, which is the case it exists for.
//
// So severity follows the count rather than the verdict:
//
//	first inference  -> Normal.  True, informational, and the only possible answer at first contact.
//	    a repeat     -> Warning. Absence was inferred AGAIN for the same spec generation, so the create
//	                   that followed the first inference did not make the resource findable. That is the
//	                   shape a blinded or mis-scoped findby produces, and it is worth interrupting for.
//
// The count is cleared as soon as an observe does NOT infer absence, so a resource that converges normally
// leaves nothing behind and a later inference reads as fresh first contact.
func (h *handler) reportInferredAbsence(ctx context.Context, mg *unstructured.Unstructured, err error, log logging.Logger) bool {
	if !restclient.IsSynthesisedNotFound(err) {
		return false
	}
	why := "If it does exist, the identifiers may be absent from the collection's item shape, the listing " +
		"may be truncated, or the envelope may resolve to the wrong collection"
	sig := inferredCounter.signature(mg)
	n, perr := inferredCounter.record(ctx, h, mg, sig)
	if perr != nil {
		// Losing the count must not lose the report: fall back to the informational form, which is correct
		// for the common case and never cries wolf.
		log.Debug("Could not record the inferred-absence count", "error", perr)
		n = 1
	}
	if n <= 1 {
		h.eventRecorder.Event(mg, event.Normal(reasonAbsenceInferred, "Observe", fmt.Sprintf(
			"%s is being treated as absent because its findby listed successfully and no item matched -- "+
				"not because the API reported it missing. For a first create that is the only possible "+
				"answer. A create will be attempted on this basis", mg.GetName())))
		log.Info("Absence was inferred from an unmatched findby listing, not reported by the API; a create "+
			"will be attempted", "kind", mg.GetKind(), "name", mg.GetName())
		return true
	}
	h.eventRecorder.Event(mg, event.Warning(reasonAbsenceInferred, "Observe", fmt.Errorf(
		"%s has had its absence inferred from an unmatched findby listing %d times for the same spec "+
			"generation: the create that followed the previous inference did not make it findable. %s. "+
			"A create will be attempted again on this basis", mg.GetName(), n, why)))
	log.Info("Absence was inferred from an unmatched findby listing AGAIN for the same generation; the "+
		"previous create did not make the resource findable",
		"kind", mg.GetKind(), "name", mg.GetName(), "inferences", n)
	return true
}

// logVendorBody puts the vendor's own response text in the log, at INFO, and nowhere else (#433).
//
// It is the other half of moving that text off the returned error. The error now carries only our own
// words -- the operation and the status code -- because every returned error lands verbatim in the Synced
// condition message, and on Ready's too under unstructured-runtime, where anyone with `get` on the
// resource can read it. A vendor error body is attacker-influenced text of unknown content.
//
// INFO, NOT DEBUG, and that is measured rather than stylistic: rest-dynamic-controller defaults
// REST_CONTROLLER_DEBUG to false and the Deployment oasgen renders passes no -debug, so a Debug line
// reaches nobody on a default install. Logging it there would DISCARD the explanation rather than
// relocate it, re-creating the defect #334 was filed for -- a measured 34-minute investigation whose
// entire answer was the sentence the controller threw away.
//
// Called at every site that surfaces a failed call, so the four cannot drift: an operator who finds the
// condition uninformative must find the detail in the log for the same reconcile, whichever verb it was.
//
// A no-op when there is no snippet, so a 404 with an empty body adds no line.
func logVendorBody(log logging.Logger, verb string, mg *unstructured.Unstructured, err error) {
	snippet := restclient.VendorBodySnippet(err)
	if snippet == "" {
		return
	}
	log.Info("Vendor rejected the request; its explanation follows and is deliberately NOT on the resource",
		"kind", mg.GetKind(), "name", mg.GetName(), "verb", verb, "vendorResponse", snippet)
}

// stopOnEndpointRefusal reports whether err is the host policy refusing the request, and if so records a
// terminal Ready reason so the resource does not read as "still creating" forever (#42).
//
// A REFUSAL IS PERMANENT AND NOTHING COULD SEE THAT UNTIL NOW. Every refusal hostpolicy issued was an
// untyped fmt.Errorf, so a reconciler could not distinguish "the request was never sent, and will not be
// until an operator edits the allowlist" from "the vendor had a bad minute". hostpolicy now wraps
// ErrEndpointNotPermitted into each one, which is what makes this classifiable rather than guessed.
//
// SAME CONTRACT AS stopOnAuthorizationDenied: true means the caller must STOP, returning nil rather than
// the error. Retrying cannot change a configuration decision, and the condition recorded here is what
// tells the operator which one.
//
// And note what this does NOT need: no ReadyAssessed wrap. The caller returns nil, so the runtime never
// takes its failure path and never overwrites Ready. The wrap is only required where an error is returned
// -- the Observe and async paths -- and adding it here would be cargo-cult.
//
// NOT CALLED BY Delete, for the same reason stopOnAuthorizationDenied is not: stopping a delete lets the
// finalizer be removed while the external resource still exists. Asserted at the source level, for both
// guards, by TestDeleteDoesNotReachTheGuardINDIRECTLY.
// THE CONTRACT, because bool alone could not express the third case (#468):
//
//	(true,  nil)                      condition PERSISTED -- caller returns nil and stops retrying
//	(false, nil)                      not this classification -- caller returns the original error
//	(false, apierrors.IsConflict)     classification correct, the write DEFERRED -- caller returns the
//	                                  conflict, which the runtime treats as a quiet requeue
//	(true,  non-nil)                  never. TestStopHelpersNeverReportHandledWithAnError asserts it.
//
// The invariant that matters is the last line: reporting `true` with the condition unwritten makes the
// caller stop retrying a resource that carries no condition at all -- silently inert. Before this change
// the helpers protected that invariant by returning `false` on ANY write failure, which was the safe half
// of a two-way choice and cost the classification: the caller fell through and returned the original
// permanent error, so a benign conflict turned a precise permanent-failure condition into a retried
// generic one -- the shape unstructured-runtime#30 set out to remove, arriving by another door.
//
// Keyed on apierrors.IsConflict rather than on unstructured-runtime's ErrStatusConflict sentinel, so this
// is correct on the version pinned today AND after core-provider#359 lands, with no second change. Both
// match: that session commits to keeping the API error wrapped and their test asserts both matchers on
// the same error.
func (h *handler) stopOnEndpointRefusal(ctx context.Context, mg *unstructured.Unstructured, verb string, err error, log logging.Logger) (bool, error) {
	if !errors.Is(err, hostpolicy.ErrEndpointNotPermitted) {
		return false, nil
	}
	cond := customcondition.CreateFailed(err.Error())
	if verb == "update" {
		cond = customcondition.UpdateFailed(err.Error())
	}
	if serr := unstructuredtools.SetConditions(mg, cond); serr != nil {
		log.Error(serr, "Setting condition")
		return false, nil
	}
	h.eventRecorder.Event(mg, event.Warning(reasonUpdated, event.Action(verb), fmt.Errorf(
		"the %s request for %s was refused before it was sent; it is tried again on every resync and will "+
			"keep being refused until the endpoint policy or the document permits it", verb, mg.GetName())))
	log.Info("Endpoint refused by the host policy; trying this verb again on the next resync",
		"kind", mg.GetKind(), "verb", verb, "error", err.Error())
	// PERSISTED, not merely set. A condition left in memory is absent from the object the next reconcile
	// reads, so the resource would go back to reading as Creating on the following pass -- the defect this
	// exists to fix, returning a minute later.
	// DELIBERATELY tools.UpdateStatus, NOT updateStatusRetrying: this helper OBSERVES the conflict so it can
	// defer the classification (issue 468). Retrying it away here would defeat that.
	if _, uerr := tools.UpdateStatus(ctx, mg, tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: h.dynamicClient,
	}); uerr != nil {
		// A CONFLICT IS NOT A CLASSIFICATION FAILURE. The condition is right; the write lost a race with
		// a concurrent pass. Reporting it lets the caller requeue instead of falling back to the original
		// permanent error -- and the next pass re-derives the identical condition, because the errors
		// these helpers classify (a 403, a host-policy refusal) recur.
		if apierrors.IsConflict(uerr) {
			log.Debug("Status write conflicted; deferring", "verb", verb)
			return false, uerr
		}
		log.Error(uerr, "Updating status")
		return false, nil
	}
	return true, nil
}

// waitOnUnresolvedPath turns the client's refusal to send a request with an unresolved path parameter into
// a WAIT, instead of an error the runtime retries (issue 1008).
//
// NOTHING WAS SENT, and nothing a retry does can supply the value: the missing parameter is normally
// status.id, which only an Observe writes. So returning the error spent the runtime's error-retry budget
// (six attempts, 1+2+4+8+16 s of backoff) and logged ERROR each time, for a resource that was merely
// waiting for its next Observe -- which is what actually resolves it.
//
// IT IS NOT PERMANENT, so it must not borrow the permanent classifications: the value can appear on a later
// pass (an Observe records it) or the operator can edit the spec. That is why this does not set UpdateFailed
// or stop the verb, and why it returns nil rather than an error: the next Observe re-derives the drift and
// issues the update again, so nothing is lost by not retrying here.
//
// IT IS NOT A VENDOR FAILURE EITHER, so only the typed client refusal qualifies. A transport error, a 5xx or
// any other failure returns (false, nil) and goes back to the caller unchanged, to be retried as before.
//
// unstructured-runtime offers no "wait" result for Update (ExistenceUndetermined is Exists-only, and its
// requeue-after result is unexported), so the honest options are the error or nil with the reason persisted.
// The condition is persisted for the same reason the sibling helpers persist theirs: the runtime re-fetches
// the object, so one left in memory would be gone.
func (h *handler) waitOnUnresolvedPath(ctx context.Context, mg *unstructured.Unstructured, verb string, err error, log logging.Logger) (bool, error) {
	if !restclient.IsUnresolvedPath(err) {
		return false, nil
	}
	cond := customcondition.Updating()
	cond.Message = fmt.Sprintf("the %s was not sent because its path is not addressable yet (%s); it will be issued once a later observe records the missing value", verb, err.Error())
	if serr := unstructuredtools.SetConditions(mg, cond); serr != nil {
		log.Error(serr, "Setting condition")
		return false, nil
	}
	log.Info("Request not sent: its path has unresolved parameters; waiting for a later pass instead of retrying",
		"kind", mg.GetKind(), "name", mg.GetName(), "verb", verb, "reason", err.Error())
	// DELIBERATELY tools.UpdateStatus, NOT updateStatusRetrying: this helper OBSERVES the conflict so it can
	// defer the classification (issue 468). Retrying it away here would defeat that.
	if _, uerr := tools.UpdateStatus(ctx, mg, tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: h.dynamicClient,
	}); uerr != nil {
		if apierrors.IsConflict(uerr) {
			return false, uerr
		}
		log.Error(uerr, "Updating status")
		return false, nil
	}
	return true, nil
}

// observeAuthorizationDenied classifies a failed OBSERVE call, so a permanent refusal does not reach the
// runtime as a generic "could not observe" (#436).
//
// IT STILL RETURNS AN ERROR, and that is the difference from create and update. There the caller returns
// nil to stop retrying; here nil would be a disaster: Observe returning ExternalObservation{} with no error
// means "the external resource does not exist and is not up to date", which dispatches a CREATE. A 403 on a
// read would then provoke a write. So Observe must surface the error, and the only thing worth changing is
// WHICH Ready condition survives it.
//
// Without this, unstructured-runtime's handleObserve writes Ready=Unknown/ObserveFailed (worker.go:649),
// which core-provider's rollup leaves UNEVALUATED -- so a parent can read Ready=True/Available over a child
// that cannot read, the child named only in the parent's Ready message and in
// status.unevaluatedChildren.notObserved (core-provider's cdc, childhealth.go, read 2026-12-08: krateoEval
// returns childUnevaluated with causeNotObserved; rollupManagedChildrenFrom's green arm, availableMessage,
// names it); that is deliberate there, so an apiserver blip on one child does not hold its parent back.
// The installer's gate (described as strict on False/<anything>; that premise is not verified in this
// repository) has no False to act on either. With the guard, the CR
// keeps AuthorizationDenied, which the rollup reads as failed.
//
// Reuses stopOnAuthorizationDenied for the whole recording path -- condition, event, log and the status
// write -- so the two cannot describe the same refusal differently. Its FALSE return is the safe fallback
// in both of its meanings: either the error was not a permanent refusal, or recording it failed. Either way
// the bare error goes back and the runtime's generic reason is correct, because we did not establish a
// specific one.
func (h *handler) observeAuthorizationDenied(ctx context.Context, mg *unstructured.Unstructured, verb string, err error, log logging.Logger) error {
	handled, cerr := h.stopOnAuthorizationDenied(ctx, mg, verb, err, log)
	if cerr != nil {
		// The classification stands and only the write deferred, so do NOT fall back to the original
		// error: that is what would make a benign conflict read as a generic reconcile failure.
		return cerr
	}
	if !handled {
		return err
	}
	// The wrap is only meaningful because stopOnAuthorizationDenied PERSISTED the condition above: the
	// object handleObserve writes Synced onto is a fresh re-fetch from the apiserver, so a condition set in
	// memory and never written would simply be absent, with Ready showing whatever was in etcd and nothing
	// erroring or logging. Persist-then-wrap; neither half works alone.
	return controller.ReadyAssessed(err)
}

// observePaginationNotWalkable classifies a findby refused because its pagination DECLARATION is
// unusable (issue 1251), the way observeAuthorizationDenied classifies a permanent authorisation refusal:
// persist Ready=False with a specific reason, then wrap the error in ReadyAssessed so the runtime keeps it.
//
// Without this, unstructured-runtime's handleObserve writes Ready=Unknown/ObserveFailed, which
// core-provider's rollup buckets as CONVERGING, so a declaration that refuses identically on every pass
// presents as an install still in progress, indefinitely.
//
// THE CALLER DECIDES WHAT QUALIFIES, by pagination.IsDeclarationError and not by the Indeterminate verdict:
// a header absent from one response and an exhausted maxPages are Indeterminate too, but they can differ on
// the next pass, and telling an operator to edit a correct declaration is worse than ObserveFailed.
//
// STILL RETURNS AN ERROR, for the reason given at observeAuthorizationDenied: a nil from Observe means
// "does not exist" and would dispatch a create. Synced=False/ReconcileError is the runtime's and is
// unchanged: ReadyAssessed leaves Synced alone.
//
// Persist-then-wrap, both halves: the object handleObserve writes Synced onto is a re-fetch, so a condition
// held only in memory would be absent. A failed persist falls back to the bare error, which is the safe
// reading (ObserveFailed claims nothing specific); a CONFLICT is returned as the conflict, so it requeues.
func (h *handler) observePaginationNotWalkable(ctx context.Context, mg *unstructured.Unstructured, err error, log logging.Logger) error {
	if serr := unstructuredtools.SetConditions(mg, customcondition.PaginationNotWalkable(err.Error())); serr != nil {
		log.Error(serr, "Setting condition")
		return err
	}
	h.eventRecorder.Event(mg, event.Warning(reasonPaginationNotWalkable, "Observe", err))
	log.Info("Findby refused: its pagination declaration is invalid and only a RestDefinition edit clears it",
		"kind", mg.GetKind(), "name", mg.GetName(), "error", err.Error())
	// DELIBERATELY tools.UpdateStatus, NOT updateStatusRetrying: see stopOnAuthorizationDenied.
	if _, uerr := tools.UpdateStatus(ctx, mg, tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: h.dynamicClient,
	}); uerr != nil {
		if apierrors.IsConflict(uerr) {
			return uerr
		}
		log.Error(uerr, "Updating status")
		return err
	}
	return controller.ReadyAssessed(err)
}

// observePaginationTotalContradicted classifies a findby refused because the pages contradicted the
// declared total (issue 1248), the same shape as observePaginationNotWalkable above and differing in
// exactly one thing: WHAT CLEARS IT.
//
// WHY IT IS NOT THE SAME REASON (issue 1266). The contradiction is proven by a response -- the next page
// came back non-empty -- so a server that CLAMPS the page size below the requested one produces it from a
// correct declaration. PaginationNotWalkable is reported as clearsBy spec and is a candidate for
// plumbing's terminal table; a terminal row that is sometimes wrong fails an install that would have
// worked. This reason is kept off that table and reads converging: slower to fail a wait, never wrong.
//
// Everything else is deliberately identical to its sibling, including the error being returned rather than
// nil (a nil from Observe means "does not exist" and would dispatch a create), Synced being left to the
// runtime, and the persist-then-wrap ordering -- the object handleObserve writes Synced onto is a
// re-fetch, so a condition held only in memory would simply be absent.
func (h *handler) observePaginationTotalContradicted(ctx context.Context, mg *unstructured.Unstructured, err error, log logging.Logger) error {
	if serr := unstructuredtools.SetConditions(mg, customcondition.PaginationTotalContradicted(err.Error())); serr != nil {
		log.Error(serr, "Setting condition")
		return err
	}
	h.eventRecorder.Event(mg, event.Warning(reasonPaginationTotalContradicted, "Observe", err))
	log.Info("Findby refused: the declared total was contradicted by the pages read; a clamped page size can cause this with a correct declaration",
		"kind", mg.GetKind(), "name", mg.GetName(), "error", err.Error())
	// DELIBERATELY tools.UpdateStatus, NOT updateStatusRetrying: see stopOnAuthorizationDenied.
	if _, uerr := tools.UpdateStatus(ctx, mg, tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: h.dynamicClient,
	}); uerr != nil {
		if apierrors.IsConflict(uerr) {
			return uerr
		}
		log.Error(uerr, "Updating status")
		return err
	}
	return controller.ReadyAssessed(err)
}

// observeCollectingWalkIncomplete classifies a COLLECTING get whose walk did not reach the end of the
// collection (issue 1379), the same shape as its two siblings above and differing in what it protects.
//
// WHAT IT PROTECTS IS THE STATUS THAT IS ALREADY THERE. A collecting get publishes a whole collection, so a
// walk that stopped early holds a SHORT list -- and a short list that looks complete is worse than no list
// at all. Returning an error here means the observed body is never projected, so the previous list stays
// byte-for-byte as it was, and a first read that could not finish leaves the status ABSENT rather than
// empty. Those two are different states and both are correct outcomes.
//
// THE REASON IS THE ONLY THING THAT DISTINGUISHES THE TWO CAUSES, because both leave the same status
// behind: the bound was reached, or a page could not be read. Both are walk outcomes whose evidence is a
// response, so both stay off plumbing's terminal table and read as converging.
//
// Everything else is deliberately identical to observePaginationTotalContradicted, including the error
// being returned rather than nil (a nil from Observe means "does not exist" and would dispatch a create),
// Synced being left to the runtime, and the persist-then-wrap ordering.
func (h *handler) observeCollectingWalkIncomplete(ctx context.Context, mg *unstructured.Unstructured, incomplete *restclient.IncompleteWalkError, log logging.Logger) error {
	var cond metav1.Condition
	var evReason event.Reason
	switch incomplete.Reason {
	case restclient.ReasonPaginationIncompleteAtMaxPages:
		cond = customcondition.PaginationIncompleteAtMaxPages(incomplete.Error())
		evReason = reasonPaginationIncompleteAtMaxPages
	case restclient.ReasonPaginationPageUnreadable:
		cond = customcondition.PaginationPageUnreadable(incomplete.Error())
		evReason = reasonPaginationPageUnreadable
	default:
		// The error type carries only the two reasons above. A third would mean the walk gained an outcome
		// without this classifier learning about it, and the safe reading is the one that claims least: a
		// page could not be read. Logged so it is not silent.
		log.Info("Collecting walk reported an unrecognised reason; reporting it as unreadable",
			"reason", incomplete.Reason, "kind", mg.GetKind(), "name", mg.GetName())
		cond = customcondition.PaginationPageUnreadable(incomplete.Error())
		evReason = reasonPaginationPageUnreadable
	}

	if serr := unstructuredtools.SetConditions(mg, cond); serr != nil {
		log.Error(serr, "Setting condition")
		return incomplete
	}
	h.eventRecorder.Event(mg, event.Warning(evReason, "Observe", incomplete))
	log.Info("Collecting get did not finish: the previously published list is kept and no short list is written",
		"kind", mg.GetKind(), "name", mg.GetName(), "pagesRead", incomplete.PagesRead, "reason", incomplete.Reason)
	// DELIBERATELY tools.UpdateStatus, NOT updateStatusRetrying: see stopOnAuthorizationDenied.
	if _, uerr := tools.UpdateStatus(ctx, mg, tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: h.dynamicClient,
	}); uerr != nil {
		if apierrors.IsConflict(uerr) {
			return uerr
		}
		log.Error(uerr, "Updating status")
		return incomplete
	}
	return controller.ReadyAssessed(incomplete)
}

// stopOnAuthorizationDenied reports whether err is a permanent authorisation refusal, and if so records it
// on the CR so the refusal is visible without reading logs.
//
// Returns true when the caller must STOP rather than return the error -- which is what CREATE and UPDATE do.
// Returning the error would retry the same verb with the same credential on every reconcile, forever: a 403
// with no rate-limit signal is a decision, and nothing the controller does next can change it (#313).
//
// OBSERVE USES IT DIFFERENTLY: see observeAuthorizationDenied directly above. It takes the recording and
// still returns an error, because a nil from Observe means "does not exist" and would dispatch a create.
// So "the caller must stop" is true of two of the three callers, and this comment named only those two
// until #436 added the third.
//
// NOT USED BY Delete, deliberately, and that asymmetry is the point. A refused delete leaves the external
// resource in place; stopping there would let the finalizer be removed and the CR disappear while the thing
// it represents still exists and still costs money. #261 already settled that an unverifiable delete HOLDS
// the finalizer, and a denied delete is unverifiable in exactly that sense. Retrying a denied delete
// forever is wasteful; orphaning the resource is worse, and only one of the two is recoverable by fixing
// the credential.
//
// A 401 is not in scope here either: see restclient.IsAuthorizationDenied. Credential rotation is delegated
// to a secret manager, and retrying a 401 is the mechanism by which a rotation mid-reconcile is survived.
// recordAuthorizationDenied emits the Warning event and the log line for a permanent authorisation
// refusal. Extracted so the two callers -- the persisting path below, and Create's CreateResult path
// which must NOT persist -- cannot describe the same refusal differently.
//
// The vendor's explanation reaches the log and not the condition (#334): a 403 body often names the
// required scope, and a condition is readable by anyone with `get` on the CR.
func (h *handler) recordAuthorizationDenied(mg *unstructured.Unstructured, verb string, err error, log logging.Logger) {
	h.eventRecorder.Event(mg, event.Warning(reasonUpdated, event.Action(verb), fmt.Errorf(
		"the API refused the %s request for %s; the credential is not permitted to perform it. The request "+
			"is tried again on every resync, so granting the permission is enough to recover -- nothing "+
			"has to be changed or deleted on this resource",
		verb, mg.GetName())))
	log.Info("Authorization denied; trying this verb again on the next resync",
		"kind", mg.GetKind(), "verb", verb, "error", err.Error())
}

// createAuthorizationDeniedResult builds the CreateResult for a create the API refused.
//
// A REFUSAL, SO BOTH HALVES. The runtime stamps Synced=ReconcileSuccess when a handler returns no
// TypeSynced, which would report a successful sync on a resource the credential can never create.
// Observe and Update deliberately do NOT get the Synced half: observeAuthorizationDenied wraps the
// error in controller.ReadyAssessed and lets the runtime own Synced, and changing that would alter a
// path this is not about.
//
// NOTHING IS PERSISTED HERE, unlike stopOnAuthorizationDenied. The runtime upserts and writes a
// CreateResult's conditions itself (#258), so a status write from inside would be the same write
// twice.
func (h *handler) createAuthorizationDeniedResult(mg *unstructured.Unstructured, verb string, err error, log logging.Logger) controller.CreateResult {
	h.recordAuthorizationDenied(mg, verb, err, log)
	ready := customcondition.AuthorizationDenied(verb)
	synced := ready
	synced.Type = condition.TypeSynced
	return controller.CreateResult{
		Requested:  false,
		Reason:     customcondition.ReasonAuthorizationDenied,
		Conditions: []metav1.Condition{ready, synced},
	}
}

// createEndpointRefusedResult is the Create-side caller of stopOnEndpointRefusal. It exists because the
// helper's (handled, error) pair says WHAT to stop doing but not what to TELL THE RUNTIME, and the caller
// used to answer that with Requested:true -- on a path where the host policy refused the call before it
// left this process. The runtime read it as a successful create: it stamped external-create-succeeded,
// wrote Synced=ReconcileSuccess and emitted "Successfully requested creation of external resource". On a
// kind with get but no findby the stamp then let Observe overwrite CreateFailed with NoIdentifierRecorded;
// on a kind with neither it ended at Ready=True/AssumedUpToDate (issue 1107).
//
// The condition was always right; only the returned CreateResult lied. So the helper's behaviour (event,
// persisted condition, conflict-as-error) is unchanged, and this mirrors createAuthorizationDeniedResult:
// Requested:false with the Ready and Synced halves.
//
// The error is passed through untouched: a status-write conflict must still requeue (see
// stopOnEndpointRefusal). RecheckAfter stays zero, as for an authorization denial -- the refusal clears only
// when a person edits the allowlist or the document.
func (h *handler) createEndpointRefusedResult(ctx context.Context, mg *unstructured.Unstructured, err error, log logging.Logger) (controller.CreateResult, bool, error) {
	handled, cerr := h.stopOnEndpointRefusal(ctx, mg, "create", err, log)
	if !handled && cerr == nil {
		return controller.CreateResult{}, false, nil
	}
	ready := customcondition.CreateFailed(err.Error())
	synced := ready
	synced.Type = condition.TypeSynced
	return controller.CreateResult{
		Requested:  false,
		Reason:     customcondition.ReasonCreateFailed,
		Conditions: []metav1.Condition{ready, synced},
	}, handled, cerr
}

func (h *handler) stopOnAuthorizationDenied(ctx context.Context, mg *unstructured.Unstructured, verb string, err error, log logging.Logger) (bool, error) {
	if !restclient.IsAuthorizationDenied(err) {
		return false, nil
	}
	if serr := unstructuredtools.SetConditions(mg, customcondition.AuthorizationDenied(verb)); serr != nil {
		log.Error(serr, "Setting condition")
		return false, nil
	}
	h.recordAuthorizationDenied(mg, verb, err, log)
	// DELIBERATELY tools.UpdateStatus, NOT updateStatusRetrying: this helper OBSERVES the conflict so it can
	// defer the classification (issue 468). Retrying it away here would defeat that.
	if _, uerr := tools.UpdateStatus(ctx, mg, tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: h.dynamicClient,
	}); uerr != nil {
		// A CONFLICT IS NOT A CLASSIFICATION FAILURE. The condition is right; the write lost a race with
		// a concurrent pass. Reporting it lets the caller requeue instead of falling back to the original
		// permanent error -- and the next pass re-derives the identical condition, because the errors
		// these helpers classify (a 403, a host-policy refusal) recur.
		if apierrors.IsConflict(uerr) {
			log.Debug("Status write conflicted; deferring", "verb", verb)
			return false, uerr
		}
		log.Error(uerr, "Updating status")
		return false, nil
	}
	return true, nil
}

// Create satisfies controller.ExternalClient, which the runtime still requires even from a handler
// that implements ResultCreator. The runtime calls CreateWithResult INSTEAD of this when the handler
// implements it (unstructured-runtime worker.go), so in this build Create is unreachable from the
// reconcile loop -- it exists so the type keeps satisfying the older interface, and so that a future
// runtime that drops the ResultCreator branch degrades to today's behaviour rather than failing to
// compile.
//
// It DISCARDS the CreateResult, which is the whole reason the result exists -- so if this ever becomes
// the live path again, a Requested:false outcome reads to the runtime as "created" and the phantom
// event (#657) returns. That is today's behaviour, not a regression, but it is the one thing to
// re-check if the interface wiring ever changes.
func (h *handler) Create(ctx context.Context, mg *unstructured.Unstructured) error {
	_, err := h.CreateWithResult(ctx, mg)
	return err
}

// createReachedTheVendor returns the result for a create that REACHED THE VENDOR and whose STATUS
// WRITE then failed. It reports the create as requested, because it was (issue 676).
//
// WHY A STATUS-WRITE FAILURE MUST NOT BE REPORTED AS A CREATE FAILURE. The runtime sets
// krateo.io/external-create-pending before calling this handler and closes it on the success path. An
// error return leaves early, so the marker is never closed -- and with pending set and neither
// succeeded nor failed present, meta.ExternalCreateIncomplete returns true, the object enters the
// incomplete-create state, and its recovery re-enters Create. Measured on a real Keycloak: six create
// attempts answering 409 "already exists" over three minutes, with the condition reading
// `Creating: create failed: unexpected status: 409` throughout.
//
// NOT A CREATE FAILURE AND NOT THE RUNTIME'S FAULT. unstructured-runtime already special-cases a
// status conflict -- "A lost status race is not an error: requeue quietly, record nothing" -- so it
// records no failure and emits no warning. The defect is entirely that leaving early skips the marker
// that would close the pass. Returning Requested:true closes it via external-create-succeeded, which
// is also simply TRUE: the create was requested and it landed.
//
// NOT GATED ON THE ERROR BEING A CONFLICT, deliberately -- but the two cases go wrong DIFFERENTLY, and
// both are wrong. Read off unstructured-runtime v1.17.1's handleCreate, not inferred:
//
//	a status conflict      worker.go:1272 requeues quietly and RETURNS, before the marker at :1284. So
//	                       pending stays open, meta.ExternalCreateIncomplete is true, and the recovery
//	                       re-enters Create. This is the measured Keycloak loop.
//	any other write error  :1284 stamps external-create-failed, which DOES close pending -- so there is
//	                       no re-create, but a create that LANDED is recorded as having failed, with a
//	                       "Cannot create external resource" warning naming an error that belongs to
//	                       the status write and not to the create.
//
// Gating on a conflict would fix the first and leave the second standing.
//
// THE STATUS FIELDS ARE NOT LOST. Observe repopulates them from the vendor on the next pass, which is
// the only place they can be derived anyway. What a retried CREATE risks is a duplicate external
// resource, and on a vendor without a uniqueness constraint it would produce one -- Keycloak refuses a
// second client with the same clientId, which is the only reason the measured case cost nothing.
// createLandedAtARedirect returns the result for a create whose request was answered with a redirect
// that would have REWRITTEN THE METHOD, which hostpolicy refuses (issue 682).
//
// WHY THIS IS NOT A FAILURE. A 303 "See Other" after a POST is the server saying the work is done and
// the result is elsewhere -- GitHub returns it for a duplicate deployment-branch-policy precisely
// BECAUSE the policy already exists. So the resource is there. Reporting a create failure for a create
// that landed is issue 676's mistake in a new place, and with issue 692's marker fix in place the
// runtime would then retry it: a loud, repeating failure about a resource that exists.
//
// WHY NO STATUS IS POPULATED, and why that is the honest outcome rather than a gap. The refusal means
// the call returned an error, so there is no response body at all -- which is the point. Before this,
// net/http followed the hop and the GET's body (a LIST) was read as the created object, clearStatusFields
// having already wiped the old status, so every declared identifier was silently absent via a bare
// `continue`. Refusing leaves status untouched instead of replacing it with the wrong document.
//
// WHAT HAPPENS NEXT, by design and not by accident: the runtime stamps external-create-succeeded, so
// issue 692's createHasBeenAttempted sees a marker and Observe does NOT report not-exists -- no
// re-create. Observe then reaches the no-identifier refusal and reports
// Ready=False/NoIdentifierRecorded, which is exactly true of this resource: it exists, and this endpoint
// shape cannot tell us which one it is. Three fixes composing rather than one doing everything.
//
// THE REMEDY IS A DECLARATION CHANGE, so the message says so: the vendor is serving this path from
// somewhere else, and the RestDefinition should name that path directly.
func (h *handler) createLandedAtARedirect(mg *unstructured.Unstructured, cerr error, log logging.Logger) (controller.CreateResult, error) {
	log.Error(cerr, "The create was answered with a method-rewriting redirect, so the resource exists "+
		"but its identifier cannot be read from this response; reporting the create as requested",
		"kind", mg.GetKind(), "name", mg.GetName())
	h.eventRecorder.Event(mg, event.Warning(reasonCreated, "Create", fmt.Errorf(
		"the vendor answered the create with a redirect that would change the request method (%w); the "+
			"external resource EXISTS but its identifier cannot be read from a redirected response, so "+
			"status is left empty and the create will not be retried. Point the RestDefinition's create "+
			"path at the endpoint the vendor redirects to", cerr)))
	return controller.CreateResult{Requested: true, RecheckAfter: recheckAfter(pathCreateRequested, nil)}, nil
}

func (h *handler) createReachedTheVendor(mg *unstructured.Unstructured, res getter.Resource, werr error, log logging.Logger) (controller.CreateResult, error) {
	// WHAT HAPPENS NEXT DEPENDS ON THE KIND (issue 1203). "Status will be repopulated" is true only if the
	// next observe can build its request without the identifier this create just failed to record. For a
	// kind whose every get/findby is addressed by a create-populated status field it cannot, and the
	// external resource is orphaned. Both channels carry the same claim, chosen once here.
	if hasRecoveryRoute(res, mg) {
		log.Error(werr, "The create reached the vendor but its status write failed; reporting the create as "+
			"requested so it is not retried. Status will be repopulated by the next observe",
			"kind", mg.GetKind(), "name", mg.GetName())
		h.eventRecorder.Event(mg, event.Warning(reasonCreated, "Create", fmt.Errorf(
			"the external resource was created but its status could not be written (%w); the create will not "+
				"be retried and status will be repopulated on the next reconcile", werr)))
	} else {
		log.Error(werr, "The create reached the vendor but its status write failed, and this kind has no "+
			"route to find the object again without that status; the external resource is ORPHANED. "+
			"Reporting the create as requested so it is not retried, but status will NOT be repopulated",
			"kind", mg.GetKind(), "name", mg.GetName())
		h.eventRecorder.Event(mg, event.Warning(reasonCreated, "Create", fmt.Errorf(
			"the external resource was created but its status could not be written (%w); the create will not "+
				"be retried and status will NOT be repopulated, because every get/findby of this kind is "+
				"addressed by a field only the create's response records: the external resource is ORPHANED. "+
				"Find it at the vendor and either reconcile it manually or delete it", werr)))
	}
	return controller.CreateResult{Requested: true, RecheckAfter: recheckAfter(pathCreateRequested, nil)}, nil
}

func (h *handler) CreateWithResult(ctx context.Context, mg *unstructured.Unstructured) (controller.CreateResult, error) {
	log := h.logger.WithValues("op", "Create").
		WithValues("apiVersion", mg.GetAPIVersion()).
		WithValues("kind", mg.GetKind()).
		WithValues("name", mg.GetName()).
		WithValues("namespace", mg.GetNamespace())

	// REFUSE TO CREATE AN OBJECT THAT IS BEING DELETED (#279).
	//
	// A Create event queued before the object acquired a deletionTimestamp is still dispatched after it:
	// unstructured-runtime's worker consults WasDeleted only to decide whether to ADD a finalizer
	// (worker.go:454 in v1.6.1) and not to gate the dispatch switch below it, so a restart or requeue
	// mid-delete runs handleCreate. Measured on a live cluster: three creates at 13:58:33, 13:58:53 and
	// 13:59:22 against a CR whose deletionTimestamp was 13:58:27, interleaved with the delete attempts --
	// it re-dispatches for as long as the delete is in flight, not once.
	//
	// Harmless when the vendor refuses the create. Where it SUCCEEDS: the create lands, the delete
	// completes, the finalizer is released, the CR is reaped, and the external resource remains with
	// nothing referencing it -- its identifier possibly never persisted, because the create's status write
	// races the deletion. On billable infrastructure that is one orphan per reconcile for the duration of
	// the delete, and no reconcile will ever notice.
	//
	// Fixed upstream in unstructured-runtime #25 (merged, untagged as of writing). This guard is kept
	// REGARDLESS, and not as a stopgap: a controller should not create external infrastructure it is in
	// the middle of deleting, whoever asked. It also covers every deployment pinned below whatever version
	// carries that fix, which is all of them today.
	//
	// Create ONLY. Update is deliberately not gated: an update during deletion is wasteful rather than
	// destructive, and the runtime's create-recovery path intentionally reconciles annotations on objects
	// in odd states, so gating the whole dispatch would break it.
	//
	// Returns nil, not an error: the object is going away, so there is no later moment at which creating
	// becomes correct and nothing is served by requeueing.
	if !mg.GetDeletionTimestamp().IsZero() {
		log.Info("Refusing to create: the resource is being deleted",
			"deletionTimestamp", mg.GetDeletionTimestamp().String())
		h.eventRecorder.Event(mg, event.Warning(reasonCreated, "Create",
			fmt.Errorf("refused to create an external resource for a custom resource that is being "+
				"deleted: creating now would leave it orphaned once the delete completes")))
		return controller.CreateResult{Requested: false, Reason: "ResourceBeingDeleted"}, nil
	}

	if h.swaggerInfoGetter == nil {
		return controller.CreateResult{}, fmt.Errorf("swagger info getter must be specified")
	}

	clientInfo, err := h.swaggerInfoGetter.Get(mg)
	if err != nil {
		log.Error(err, "Getting REST client info")
		return controller.CreateResult{}, err
	}

	// One set per reconcile, resolving each verb to the document IT declares (#220). Configuration lives
	// in the set, so every client it hands out carries SetAuth -- a second client for a second document
	// would otherwise go out unauthenticated.
	cs := newClientSet(h.dynamicClient, clientInfo, mg, h.prettyJSONDebug, h.hostPolicyCfg, h.logger)
	cli, err := cs.For(ctx, string(apiaction.Create))
	if err != nil {
		log.Error(err, "Building REST client")
		return controller.CreateResult{}, err
	}

	// If create is delegated to a RESTAction, invoke the provisioning sequence instead of the create verb
	// and mark the resource Creating; convergence is by re-invocation (the RESTAction must be idempotent)
	// until Observe reports the resource exists — which requires a get/findby observe that can report
	// non-existence. Without one, the resource is marked Available after a single unverified invocation.
	if ref := clientInfo.Resource.CreateApiRef; ref != nil {
		if !hasObserveVerb(clientInfo.Resource.VerbsDescription) {
			log.Warn("createApiRef is set but the resource has no get/findby verb: create success cannot be verified and the resource will be marked Available after one invocation", "restAction", ref.Namespace+"/"+ref.Name)
		}
		if err := h.mutateViaRestAction(ctx, mg, ref, clientInfo.Resource.Identifiers, "create", log); err != nil {
			log.Error(err, "Creating via RESTAction")
			h.eventRecorder.Event(mg, event.Warning(reasonCreated, "Create", err))
			// statusCode 0: delegated, so the vendor's status is snowplow's to report, not ours.
			h.emitDelegatedAudit(ctx, mg, cli.ServerURL(), ref, err)
			return controller.CreateResult{Requested: true}, err
		}
		h.emitDelegatedAudit(ctx, mg, cli.ServerURL(), ref, nil)
		if err := unstructuredtools.SetConditions(mg, condition.Creating()); err != nil {
			return controller.CreateResult{Requested: true}, err
		}
		if _, err := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); err != nil {
			// The RESTAction was already invoked, so this is issue 676's shape.
			return h.createReachedTheVendor(mg, clientInfo.Resource, err, log)
		}
		h.eventRecorder.Event(mg, event.Normal(reasonCreated, "Create", fmt.Sprintf("Invoked create RESTAction for: %s", mg.GetName())))
		return controller.CreateResult{Requested: true, RecheckAfter: recheckAfter(pathCreateRequested, nil)}, nil
	}

	// A dispatch resource has no create verb -- the dispatch IS its create -- so this must come before the
	// create builder, which would otherwise find nothing and report a missing action for a resource that
	// correctly declares none (#199).
	if handled, derr := h.createDispatch(ctx, mg, cs, cli, &http.Client{}, clientInfo, log); handled {
		// #718's reasoning -- a resolver whose referent does not exist yet means NOTHING WAS SENT, so
		// auditing it would assert an external write that never happened -- NO LONGER LIVES HERE. This
		// branch used to be the one pre-send error taken out before the audit below, which left the other
		// seven asserting a failed vendor write that was never issued. The audit now sits in
		// createDispatch, immediately after the request returns, where "was anything sent" is not a
		// question any caller has to answer. See the comment at that emit.
		//
		// A WAIT, NOT A FAILURE, so this mirrors the Create path exactly: the Ready condition is RETURNED
		// for the runtime to upsert (#258) and no Synced is sent, which leaves the runtime's
		// ReconcileSuccess in place. No error, so this is not a requeue-as-failure; the next reconcile
		// retries once the referent appears. No Warning event either: a Warning here would page someone
		// for an ordering race that resolves itself.
		if derr != nil && isLookupReferentMissing(derr) {
			log.Debug("A dispatch's dependent lookup has no referent yet; waiting", "kind", mg.GetKind(), "reason", derr.Error())
			return controller.CreateResult{
				Reason:     "PendingReferent",
				Conditions: []metav1.Condition{customcondition.PendingReferent(derr.Error())},
				// Reachable only under onMissing: requeue (see pathReferentMissingDispatch).
				RecheckAfter: recheckAfter(pathReferentMissingDispatch, &clientInfo.Resource),
			}, nil
		}

		if derr != nil {
			log.Error(derr, "Dispatching")
			h.eventRecorder.Event(mg, event.Warning(reasonCreated, "Dispatch", derr))

			// A DISPATCH THAT REACHED THE VENDOR IS A REQUESTED CREATE (#776). This block used to return
			// the ZERO CreateResult for every dispatch error, so Requested was false even when the
			// request had gone out and the vendor had stored the object. The runtime then read
			// "nothing was sent", skipped the existence-confirm gate, and re-entered Create: the acmp
			// session measured SIX dispatches of one CR against a fake that stores and then answers 500,
			// with external-create-failed stamped at the same instant as external-create-pending on
			// every attempt.
			//
			// MIRRORS THE ORDINARY CREATE PATH rather than inventing a second policy: post-send is
			// always Requested: true, and createRefusedWithoutCreating only decides whether the runtime
			// may retry DIRECTLY instead of confirming the negative with an existence check first.
			// AUTHORIZATION DENIED IS HANDLED FIRST, exactly as the ordinary create path handles it
			// before any classification (#783). The dispatch block had no such branch, so after #776
			// gave it a Requested: true path a 403 landed there and held the CR at
			// CreateOutcomeUnknown -- waiting for a human on what is an ordinary operational event, a
			// rotated or expired credential.
			//
			// THE FIX FOR 403 IS NOT ADDING IT TO createRefusedWithoutCreating: that function's own
			// comment says 403 would be dead code there, because the ordinary path never reaches it with
			// one. For 403 the gap was the MISSING EARLIER BRANCH, not the list.
			//
			// AN EARLIER VERSION OF THIS COMMENT SAID "a 401 or 403" AND THE CODE HANDLED ONLY 403,
			// because IsAuthorizationDenied is 403-only -- correctly, since a 401 is how rotation in
			// flight looks and must stay retryable. So the sentence asserting both halves sat above a
			// branch that fixed one, and the 401 half stayed broken behind it until a consumer measured
			// it. 401 is now handled by createRefusedWithoutCreating, which RETRIES rather than resting
			// terminal -- see its doc comment for why that is the right home for it and this branch is
			// not.
			//
			// createAuthorizationDeniedResult returns Requested: false with BOTH condition halves and NO
			// error, so the runtime retries nothing and the CR says what is wrong. Rotating the
			// credential makes the next pass file the request -- which is the recovery an operator
			// actually has. Identity rotation is a secret manager's job, so this controller only has to
			// tolerate it.
			if restclient.IsAuthorizationDenied(derr) {
				return h.createAuthorizationDeniedResult(mg, "dispatch", derr, log), nil
			}

			if errors.Is(derr, errDispatchReachedTheVendor) {
				// #1006: keep the status where a later existence-check error can read it.
				h.recordCreateAttemptStatus(ctx, mg, externalStatusCode(nil, derr), log)
				if code := externalStatusCode(nil, derr); createNotCommitted(ctx, clientInfo.Resource.VerbsDescription, string(apiaction.Dispatch), code, derr, mg, log) {
					log.Debug("Classifying the dispatch error as definitely-not-committed, so the runtime "+
						"retries directly instead of confirming the negative first", "status", code)
					return controller.CreateResult{
						Requested:  true,
						Conditions: h.recordAndReportCreateRefusal(ctx, mg, code, derr.Error(), log),
					}, controller.CreateNotCommitted(derr)
				}
				return controller.CreateResult{Requested: true}, derr
			}
			// PRE-SEND: no dispatch verb usable, a resolver that could not resolve, a call configuration
			// that would not build. Nothing went out, so Requested stays false.
			return controller.CreateResult{}, derr
		}
		// Creating, not Available: the invocation is not confirmed until the next Observe finds the token
		// in the collection, which is the only evidence a 204-empty trigger leaves behind.
		if err := unstructuredtools.SetConditions(mg, condition.Creating()); err != nil {
			// POST-SEND (issue 1208): the dispatch already fired, so this is the same shape as the status
			// write below. CreateResult{} would be Requested:false, which the runtime reads as a create
			// failure, skipping the existence-confirm gate and retrying a non-idempotent dispatch directly.
			return h.createReachedTheVendor(mg, clientInfo.Resource, err, log)
		}
		if _, err := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); err != nil {
			// The dispatch already fired, so this is issue 676's shape -- and a dispatch is NOT
			// idempotent the way a delegated RESTAction is required to be, so a retry would invoke the
			// action a second time.
			return h.createReachedTheVendor(mg, clientInfo.Resource, err, log)
		}
		return controller.CreateResult{Requested: true, RecheckAfter: recheckAfter(pathCreateRequested, nil)}, nil
	}

	apiCall, callInfo, err := builder.APICallBuilder(cli, clientInfo, apiaction.Create)
	if err != nil {
		log.Error(err, "Building API call")
		return controller.CreateResult{}, err
	}
	if apiCall == nil || callInfo == nil {
		// NO CREATE ACTION OF ANY KIND, AND THAT IS NOT A SUCCESS (#624).
		//
		// This used to `return nil` after logging. Returning nil tells the runtime the create
		// SUCCEEDED, and the runtime then records exactly that: a Normal `CreatedExternalResource`
		// event reading "Successfully requested creation of external resource"
		// (unstructured-runtime worker.go:1296). So the old behaviour did not merely fail to report
		// a problem -- it affirmatively reported a success that never happened, once per poll,
		// forever, for a resource absent at the vendor. The log line was the only contrary signal,
		// and a log line's level comes from the chart, so it is not sweepable after the fact.
		//
		// The two shapes that legitimately declare no create verb are handled ABOVE and return
		// before here: createApiRef (delegated to a RESTAction) and a dispatch resource (whose
		// comment at the dispatch branch says it must come first for exactly this reason, #199). So
		// reaching this point means none of the three applies.
		//
		// The error stops the runtime reporting a creation it never performed. A findby-only resource
		// is a legitimate shape, so the wording says the Kind cannot create rather than that its
		// author erred.
		//
		// NO CONDITION IS SET HERE, AND THAT IS A CORRECTION RATHER THAN AN OMISSION.
		//
		// This branch used to set customcondition.NoCreateVerbDeclared(). That write was INERT and
		// shipped inert in 0.64.0: returning an error sends the runtime down its own failure path,
		// which does
		//
		//	SetConditions(el, condition.WithMessage(condition.Creating(), wrapped.Error()), ...)
		//
		// at unstructured-runtime worker.go:1213. Both are TypeReady and SetConditions upserts by
		// TYPE, so the runtime's Creating() replaces ours every time. Measured by a consumer on
		// shipped 0.64.0: Ready=False/Creating and Synced=False/ReconcileError, with
		// `NoCreateVerbDeclared` appearing nowhere in the conditions or the events.
		//
		// THE DETAIL SURVIVES, which is why the behaviour is still right: the runtime wraps this
		// function's error into the condition message and emits CannotCreateExternalResource with the
		// same text, so the cause is named and the false "Successfully requested creation" event is
		// gone. What does not survive is the REASON, so nothing should be documented as grepping for
		// it.
		//
		// This is the same overwrite hazard that #636 was restructured to avoid -- there the verdict
		// is returned to the one site that decides Ready, instead of being written earlier. The
		// difference is that on THAT path we own the final write and on this one the runtime does.
		// Having found the hazard and fixed it next door, shipping it here is the part worth
		// recording.
		// REQUESTED: FALSE WITH A NIL ERROR, not an error return (#657, #660).
		//
		// The error return was #624's fix: it stopped the runtime recording a phantom
		// "Successfully requested creation of external resource" for a resource that was never
		// created. It worked, and it cost two things -- the runtime's create-failure branch replaced
		// Ready with `Creating` (so #645 removed the reason as unwinnable), and it scheduled a
		// rate-limited retry of something no retry can change.
		//
		// CreateResult{Requested: false} buys the same event suppression from the runtime directly,
		// and the conditions below SURVIVE, so the reason is reportable again. Returning nil is
		// therefore not a regression of #624: the phantom event is suppressed by
		// createNotRequested rather than by an error.
		log.Info("Cannot create: the definition declares no create action; nothing will be created",
			"action", apiaction.Create, "kind", mg.GetKind(), "name", mg.GetName())
		// The findby declaration selects the message's second sentence (#920). It is read from the
		// definition's own verbs rather than inferred, because an adopt-only Kind and a Kind whose
		// author forgot its create verb are indistinguishable here -- so neither is diagnosed, and
		// each is told what will happen to IT.
		findByDeclared := false
		for _, verb := range clientInfo.Resource.VerbsDescription {
			if strings.EqualFold(verb.Action, string(apiaction.FindBy)) {
				findByDeclared = true
				break
			}
		}
		return controller.CreateResult{
			Requested:  false,
			Reason:     customcondition.ReasonNoCreateVerbDeclared,
			Conditions: customcondition.NoCreateVerbDeclaredConditions(findByDeclared),
			// Adopt-only waits for its findby to match; a kind with no findby gets zero from the same predicate.
			RecheckAfter: recheckAfter(pathNoCreateVerbAdopt, &clientInfo.Resource),
		}, nil
	}

	resolved, err := h.resolveRequestFields(ctx, cs, clientInfo, callInfo.FieldMapping, mg)
	if err != nil {
		// A match that found no item, on a lookup declaring onMissing: requeue, is the expected state while
		// the CR defining the referent is still converging -- not a failure. Report Pending and return
		// cleanly so the next reconcile retries; returning the error instead would surface a permanent
		// failure for an ordering race that resolves itself.
		if isLookupReferentMissing(err) {
			log.Debug("A dependent lookup's referent does not exist yet; waiting", "kind", mg.GetKind(), "reason", err.Error())
			// The referent goes on the CR, not just in this Debug line (#323): Pending alone cannot be
			// acted on, and this path has no operation to poll, so a referent that never appears waits
			// forever indistinguishably from an async create in flight.
			// RETURNED, NOT WRITTEN FROM HERE (#258). The runtime upserts a CreateResult's conditions
			// and persists them itself, so writing status inside this call would be a second write of
			// the same thing -- and the status write this replaced existed only because a nil return
			// had no other channel to carry the reason.
			//
			// A WAIT, NOT A REFUSAL, so this returns its Ready condition and NO Synced. The runtime
			// stamps Synced=ReconcileSuccess when a handler returns no TypeSynced, which is correct
			// here: the reconcile did its job and the resource may yet exist once the referent
			// appears. A refusal (no create action declared) returns both halves instead, because
			// reporting a successful sync on a resource that can never exist would be the opposite of
			// the truth.
			return controller.CreateResult{
				Requested: false,
				// Log-only (the runtime logs CreateResult.Reason), so this names the SITE. The
				// condition's own Reason stays "Pending" deliberately: Observe guards on
				// IsConditionSet(mg, Pending()), which compares Type, Status and Reason, so a
				// distinct condition reason would silently turn a waiting resource into one
				// reported as not existing.
				Reason:     "PendingReferent",
				Conditions: []metav1.Condition{customcondition.PendingReferent(err.Error())},
				// Reachable only under onMissing: requeue (see pathReferentMissingFields).
				RecheckAfter: recheckAfter(pathReferentMissingFields, &clientInfo.Resource),
			}, nil
		}
		log.Error(err, "Provisioning secretRef RBAC / resolving field mapping resolvers")
		return controller.CreateResult{}, err
	}

	// Build-and-transform are one step, shared with Update, Delete and dispatch (issue 718).
	reqConfiguration, terr := buildTransformedCallConfig(ctx, callInfo, mg, clientInfo.ConfigurationSpec, resolved)
	if terr != nil {
		log.Error(terr, "Applying requestTransform")
		return controller.CreateResult{}, terr
	}
	response, err := apiCall(ctx, &http.Client{}, callInfo.Path, reqConfiguration)
	// NATIVE Create, so the vendor's own status is in hand -- unlike the delegated path, which can
	// only see snowplow's. On failure it travels on *restclient.StatusError; on success it is on
	// the Response. Either way this is the real external status code, not a stand-in (#253).
	h.emitAudit(ctx, mg, cli.ServerURL(), callInfo.Method, externalStatusCode(&response, err), err)
	if err != nil {
		// `handled || cerr != nil` reads the contract directly: cerr is nil when the condition
		// persisted (so this returns nil and stops retrying) and carries the conflict when the write
		// deferred (so the runtime requeues). Falling through means neither applied.
		// CLASSIFY AND RETURN, rather than classify-and-persist. A refused create called nothing, so
		// Requested:false is what stops the runtime stamping external-create-succeeded and emitting the
		// Normal CreatedExternalResource event for a resource that does not exist (#657).
		//
		// This deliberately does NOT reuse stopOnAuthorizationDenied: that helper PERSISTS the
		// condition, which Observe's observeAuthorizationDenied depends on (the object handleObserve
		// writes Synced onto is a fresh re-fetch, so a condition only set in memory is simply absent) --
		// and persisting here would be the same write twice, since the runtime writes a CreateResult's
		// conditions itself.
		if errors.Is(err, hostpolicy.ErrMethodChangingRedirect) {
			return h.createLandedAtARedirect(mg, err, log)
		}
		if restclient.IsAuthorizationDenied(err) {
			return h.createAuthorizationDeniedResult(mg, "create", err, log), nil
		}
		if res, handled, cerr := h.createEndpointRefusedResult(ctx, mg, err, log); handled || cerr != nil {
			if handled {
				// #1115: remember which policy refused, so a later change to it can lift the refusal.
				h.recordRefusedPolicy(ctx, mg, cli.PolicyDigest(), log)
			}
			return res, cerr
		}
		log.Error(err, "Performing REST call")
		logVendorBody(log, "create", mg, err)

		// #1006: the status CODE goes on the resource though the body must not (see
		// annotationCreateLastStatus). It is what the runtime's later CreateOutcomeUnknown message is
		// built from, via Exists; this pass's own conditions are replaced within a second.
		h.recordCreateAttemptStatus(ctx, mg, externalStatusCode(&response, err), log)

		// TELL THE RUNTIME WHEN THE VENDOR DEFINITELY DID NOT CREATE ANYTHING.
		//
		// Without this, every create error leaves `krateo.io/external-create-pending` as the newest
		// tracking marker, so the runtime's confirm-the-negative recovery runs an existence check before
		// any second attempt. That is correct and it is the whole point of the v1.22.0 bump -- but it is
		// a wasted round trip for an error that CANNOT have created anything, and on a kind whose
		// existence cannot be answered it ends in a CreateOutcomeUnknown refusal that needs a human. A
		// vendor that refused the request outright should simply be retried.
		//
		// THE ASYMMETRY DECIDES THE LIST, and it is core-provider's statement of it rather than mine: an
		// unclassified error costs one existence check (plus the two-minute grace if the resource is
		// absent); a WRONGLY classified one costs a duplicate external resource. So this classifies only
		// what the vendor answered having rejected the request, and leaves everything else alone.
		//
		//	400 Bad Request         the request was malformed; nothing was created
		//	422 Unprocessable       the request was understood and refused on content
		//
		// NOT 409 Conflict, and that is the important exclusion: some vendors answer 409 BECAUSE the
		// resource now exists, which makes "not committed" false for exactly the case that would
		// duplicate. NOT 404 either -- on a create it usually means a parent is missing, but a vendor
		// that answers 404 from a route that nevertheless wrote something would be unrecoverable, and the
		// cost of leaving it unclassified is one existence check.
		//
		// AND NOT 403, which never reaches this line: restclient.IsAuthorizationDenied is handled above
		// and returns a NIL error, so the runtime sees no failure and retries nothing. I proposed 403 to
		// core-provider before reading this path; it is already short-circuited, and classifying it here
		// would be dead code that implied otherwise.
		//
		// A ResultCreator reporting Requested=false already counts as not committed in the runtime, so
		// the "nothing was sent" cases -- an endpoint refusal, a policy rejection -- are not wrapped here
		// either. Wrapping them would be a second source of truth for the same fact.
		if code := externalStatusCode(&response, err); createNotCommitted(ctx, clientInfo.Resource.VerbsDescription, string(apiaction.Create), code, err, mg, log) {
			log.Debug("Classifying the create error as definitely-not-committed, so the runtime retries "+
				"directly instead of confirming the negative first", "status", code)
			return controller.CreateResult{
				Requested:  true,
				Conditions: h.recordAndReportCreateRefusal(ctx, mg, code, err.Error(), log),
			}, controller.CreateNotCommitted(err)
		}
		// Requested:TRUE, AND IT WAS FALSE UNTIL ISSUE 746 -- which disabled v1.22.0's entire recovery.
		//
		// The runtime's gate is `createCommittedNot(actionErr) || !created.Requested`. A zero-value
		// CreateResult means Requested=false, so EVERY unclassified create error here -- a 5xx, a
		// transport failure, a timeout, a lost response -- read as "nothing was sent", stamped
		// external-create-failed, made ExternalCreateIncomplete false, and the next pass POSTed again.
		// The existence-confirm branch was unreachable from this controller, so the defect 0.75.0
		// shipped to fix was still open in it.
		//
		// THE COMMENT ABOVE HAD THE MECHANISM RIGHT AND THE VALUE WRONG. It says, correctly, that
		// "a ResultCreator reporting Requested=false already counts as not committed in the runtime,
		// so the 'nothing was sent' cases are not wrapped here either" -- and then returned exactly
		// that value on the path where something HAD been sent. Found by github-provider-kog, who
		// read it and measured it, and confirmed independently by azuredevops-provider-kog.
		//
		// THE INVARIANT, which TestNoCreateResultAfterTheRequestClaimsNothingWasSent now enforces:
		// every error return AFTER the request leaves this process reports Requested:true. Only the
		// setup failures above it -- no swagger getter, no client info, a client that would not build
		// -- may report false, because for those nothing reached the vendor.
		return controller.CreateResult{Requested: true}, err
	}

	// The request went out and succeeded: an earlier failed attempt's status no longer describes this CR.
	h.clearCreateAttemptStatus(ctx, mg, log)

	// If create is asynchronous, drive the long-running operation. Two modes:
	//   - Model A (blocking, default): poll to completion inline here. If the controller restarts mid-poll the
	//     create verb re-runs, so the trigger must be idempotent (tolerate a duplicate via successCodes/409
	//     or a server-side upsert).
	//   - Model B (requeue): record the operation handle and return; the resource stays Pending and each
	//     subsequent Observe polls the operation once until it terminates — no worker is blocked, and the
	//     create is not re-triggered on restart.
	asyncRequeued := false
	if cfg := asyncConfigForAction(clientInfo.Resource.VerbsDescription, string(apiaction.Create)); cfg != nil {
		if asyncRequeueEnabled(cfg) {
			if err := h.recordAsyncOperation(ctx, mg, cfg, string(apiaction.Create), response, reqConfiguration, log); err != nil {
				log.Error(err, "Recording async create operation")
				return controller.CreateResult{Requested: true}, err
			}
			asyncRequeued = true
		} else {
			response, err = driveAsync(ctx, cli, clientInfo, mg, cfg, string(apiaction.Create), response, reqConfiguration, log)
			if err != nil {
				log.Error(err, "Driving async create operation")
				return controller.CreateResult{Requested: true}, err
			}
		}
	}

	// Clear status before populating with new values to ensure no stale values remain.
	// This prevents, for instance, using outdated identifiers (e.g., status.id from a previously deleted
	// external resource) that would cause reconciliation deadlock on subsequent Observe operations.
	clearStatusFields(mg)
	log.Debug("Cleared status before populating with create response", "kind", mg.GetKind())

	var statusBody map[string]interface{}
	if response.ResponseBody != nil {
		body := response.ResponseBody
		b, ok := body.(map[string]interface{})
		if !ok {
			log.Error(fmt.Errorf("body is not an object"), "Performing REST call")
			return controller.CreateResult{Requested: true}, fmt.Errorf("body is not an object")
		}

		if err := fieldmapping.NormalizeResponseBody(ctx, clientInfo.Resource.VerbsDescription, []string{"create"}, b); err != nil {
			log.Error(err, "Normalizing response body (fieldMapping)")
			return controller.CreateResult{Requested: true}, err
		}

		err = populateStatusFields(clientInfo, mg, b)
		if err != nil {
			log.Error(err, "Populating status fields (identifiers and additionalStatusFields)")
			return controller.CreateResult{Requested: true}, err
		}
		statusBody = b
	} else {
		log.Debug("Create response has no body, status will remain empty until discovered by next observe", "kind", mg.GetKind())
	}
	log.Debug("Creating external resource", "kind", mg.GetKind())

	// Set condition for pending responses to indicate async creation operation in progress. A Model B
	// (requeue) operation is always pending on create — its handle was recorded and Observe will poll it.
	if response.IsPending() || asyncRequeued {
		log.Debug("External resource is pending", "kind", mg.GetKind())
		err = unstructuredtools.SetConditions(mg, customcondition.Pending())
		if err != nil {
			log.Error(err, "Setting condition")
			return controller.CreateResult{Requested: true}, err
		}
	} else { // Set creating condition if not pending
		err = unstructuredtools.SetConditions(mg, condition.Creating())
		if err != nil {
			log.Error(err, "Setting condition")
			return controller.CreateResult{Requested: true}, err
		}
	}

	_, err = h.updateStatusRetrying(ctx, mg, reapplyAll(reapplyConditionTypes(mg, condition.TypeReady), reapplyResponseStatus(clientInfo, statusBody)))
	if err != nil {
		// The POST already landed -- this is issue 676's measured shape.
		return h.createReachedTheVendor(mg, clientInfo.Resource, err, log)
	}

	// The create sent the spec: record its digest as the applied baseline (#1050). After the status write,
	// because the annotation patch rebinds mg.
	h.recordAppliedSpec(ctx, mg, nil, log)

	h.eventRecorder.Event(mg, event.Normal(reasonCreated, "Create", fmt.Sprintf("Created external resource: %s", mg.GetName())))
	return controller.CreateResult{Requested: true, RecheckAfter: recheckAfter(pathCreateRequested, nil)}, nil
}

func (h *handler) Update(ctx context.Context, mg *unstructured.Unstructured) error {
	log := h.logger.WithValues("op", "Update").
		WithValues("apiVersion", mg.GetAPIVersion()).
		WithValues("kind", mg.GetKind()).
		WithValues("name", mg.GetName()).
		WithValues("namespace", mg.GetNamespace())

	log.Debug("Handling custom resource values update.")
	if h.swaggerInfoGetter == nil {
		return fmt.Errorf("swagger info getter must be specified")
	}

	clientInfo, err := h.swaggerInfoGetter.Get(mg)
	if err != nil {
		log.Error(err, "Getting REST client info")
		return err
	}

	// One set per reconcile, resolving each verb to the document IT declares (#220). Configuration lives
	// in the set, so every client it hands out carries SetAuth -- a second client for a second document
	// would otherwise go out unauthenticated.
	cs := newClientSet(h.dynamicClient, clientInfo, mg, h.prettyJSONDebug, h.hostPolicyCfg, h.logger)
	cli, err := cs.For(ctx, string(apiaction.Update))
	if err != nil {
		log.Error(err, "Building REST client")
		return err
	}

	// A SPEC EDIT NO UPDATE FIELD CAN CARRY IS NOT SENT (issue 1224). The runtime dispatches a spec edit
	// straight here, so this is where it is judged; see updateCarriesNoEditedField for why the test is
	// "carried" and not "outside compareScope", and what is deliberately left to Observe. Returning here,
	// before the applied digest is recorded, is what keeps the edit visible: Observe reports it.
	if h.updateCarriesNoEditedField(ctx, cs, &clientInfo.Resource, mg) {
		log.Info("Not sending an update: every spec field edited since the last applied digest is one the update verb cannot carry",
			"kind", mg.GetKind(), "name", mg.GetName())
		return nil
	}

	// If update is delegated to a RESTAction, invoke the re-apply sequence instead of the update verb (it
	// forwards the whole spec — the desired state — and must be idempotent), project any composed result,
	// and return.
	if ref := clientInfo.Resource.UpdateApiRef; ref != nil {
		if err := h.mutateViaRestAction(ctx, mg, ref, clientInfo.Resource.Identifiers, "update", log); err != nil {
			log.Error(err, "Updating via RESTAction")
			h.eventRecorder.Event(mg, event.Warning(reasonUpdated, "Update", err))
			h.emitDelegatedAudit(ctx, mg, cli.ServerURL(), ref, err)
			return err
		}
		h.emitDelegatedAudit(ctx, mg, cli.ServerURL(), ref, nil)
		// UPDATING, NOT AVAILABLE (#1282). The RESTAction was REQUESTED, not confirmed. snowplow answers
		// 200 even when a stage failed -- which is why mutateViaRestAction only WARNS on failedStages and
		// leaves the outcome to the next observe -- and the post-write confirmation that actually decides
		// runs about five seconds later.
		//
		// This used to write Available, stamping Ready=True/Available at the moment of the request. The
		// resulting sequence, measured by keycloak-provider-kog on a KeycloakUserRealmRoleMapping:
		//
		//	23:47:12.436Z  update requested      -> Ready True/Available
		//	23:47:17.481Z  post-write confirmation found it not yet converged -> Ready False/Unavailable
		//
		// so for five seconds the CR asserted a convergence nothing had checked. Keeping Status=True with
		// a different Reason would NOT fix that: consumers read Status, not Reason -- `kubectl wait
		// --for=condition=Ready` and a parent composition's health rollup both do.
		//
		// The native update path already writes Updating() at the same point (see the else branch near the
		// end of this function), carrying the drift message Observe recorded. The two paths were answering
		// the same question differently, which is the defect one level up; this makes the delegated path
		// say what the native one says. The status write below is kept: mutateViaRestAction projected the
		// RESTAction's composed result into status and that still has to persist.
		updating := customcondition.Updating()
		// Carry the drift progress Observe wrote, which this replacement would otherwise erase (issue 964).
		updating.Message = observedDriftMessage(mg)
		if err := unstructuredtools.SetConditions(mg, updating); err != nil {
			return err
		}
		if _, err := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); err != nil {
			log.Error(err, "Updating status")
			h.eventRecorder.Event(mg, event.Warning(reasonUpdated, "Update", err))
			return err
		}
		// The RESTAction forwards the whole spec, so the whole spec is what was applied (#1050).
		h.recordAppliedSpec(ctx, mg, nil, log)
		return nil
	}

	apiCall, callInfo, err := builder.APICallBuilder(cli, clientInfo, apiaction.Update)
	if err != nil {
		log.Error(err, "Building API call")
		return err
	}
	if apiCall == nil || callInfo == nil {
		log.Error(fmt.Errorf("API action update not found"), "action", apiaction.Update)
		return nil
	}

	// THIS PATH USED TO DEMAND A ROLE THAT ONLY Create CREATES, which is why adoption never converged for
	// any secretRef kind (#540): an adopted resource never runs Create, so Update hard-failed forever with
	// "secretRef RBAC Role ... is missing but was expected to already exist". The grant is the provider's
	// now, so there is nothing for Update to expect.
	resolved, err := h.resolveRequestFields(ctx, cs, clientInfo, callInfo.FieldMapping, mg)
	if err != nil {
		// A match that found no item, on a lookup declaring onMissing: requeue, is the expected state while
		// the CR defining the referent is still converging -- not a failure. Report Pending and return
		// cleanly so the next reconcile retries; returning the error instead would surface a permanent
		// failure for an ordering race that resolves itself.
		if isLookupReferentMissing(err) {
			log.Debug("A dependent lookup's referent does not exist yet; waiting", "kind", mg.GetKind(), "reason", err.Error())
			// The referent goes on the CR, not just in this Debug line (#323): Pending alone cannot be
			// acted on, and this path has no operation to poll, so a referent that never appears waits
			// forever indistinguishably from an async create in flight.
			if cerr := unstructuredtools.SetConditions(mg, customcondition.PendingReferent(err.Error())); cerr != nil {
				log.Error(cerr, "Setting condition")
				return cerr
			}
			_, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady))
			return uerr
		}
		log.Error(err, "Refreshing secretRef RBAC / resolving field mapping resolvers")
		return err
	}

	// FINGERPRINT THE RESOLVER SOURCES BEFORE THE CALL, not after it (#598).
	//
	// This is taken here, next to the resolve that produced the values this request will carry, and
	// recorded further down only if the call succeeds. The ordering is the whole point, because the
	// two directions fail differently:
	//
	//	fingerprint BEFORE the send -- if a Secret rotates between here and the response, we sent the
	//	    new value and recorded the old fingerprint. The next observe sees a difference and issues
	//	    one more update, re-sending the same value. Harmless.
	//	fingerprint AFTER the send  -- if a Secret rotates in that same window, we sent the OLD value
	//	    and recorded the NEW fingerprint. The next observe sees no difference and the rotation is
	//	    lost PERMANENTLY, which is precisely the defect this feature exists to fix.
	//
	// The window cannot be closed -- a Secret can change while the request is in flight -- so the
	// only choice is which way it errs, and it must err towards a redundant write.
	//
	// A failure to fingerprint is logged and does not fail the update: the update is the thing that
	// matters, and Observe adopts a digest on the next pass if none was recorded.
	digestToRecord, digestInScope, derr := h.resolverDigestNow(ctx, &clientInfo.Resource, mg)
	if derr != nil {
		log.Error(derr, "Could not fingerprint the resolver sources before the update; the next observe "+
			"will adopt the current value instead", "kind", mg.GetKind())
		digestInScope = false
	}

	// Build-and-transform are one step, shared with Create, Delete and dispatch (issue 718).
	reqConfiguration, terr := buildTransformedCallConfig(ctx, callInfo, mg, clientInfo.ConfigurationSpec, resolved)
	if terr != nil {
		log.Error(terr, "Applying requestTransform")
		return terr
	}
	// Say what the update prune removed (issue 972). Visibility only: it reads a report and cannot reach
	// the body, and a failure to record it never fails the update.
	h.announcePrune(ctx, mg, reqConfiguration, log)
	// And the spec fields the update has no destination for, which the prune cannot see (issue 1213).
	announceUnsendable(mg, reqConfiguration, log)
	// A PARTIAL FIELD IS MERGED, NOT REPLAYED (issue 400).
	//
	// This is the only place the merge can happen: the body is assembled and transformed, so it is the
	// exact object about to be sent, and nothing after this point can put back a key the request omits.
	//
	// WHY THE READ IS HERE AND NOT IN Observe. The write that deletes the keys is this one, and a spec
	// edit reaches this method WITHOUT an Observe: the informer's three-way split enqueues CRUpdated on
	// a spec change and handleUpdate calls the external Update directly. A merge driven by Observe's read
	// would therefore miss exactly the case an author triggers by editing their CR -- the same window
	// that makes the DETECTION half resync-only (#734).
	if partial := partialFieldsFor(clientInfo.Resource.VerbsDescription, string(apiaction.Update)); len(partial) > 0 {
		if body, isObject := reqConfiguration.Body.(map[string]interface{}); isObject {
			remote, rerr := h.readRemoteForMerge(ctx, cs, clientInfo, mg, log)
			switch {
			case rerr != nil:
				// THE READ FAILED, SO THE FIELD IS OMITTED rather than sent whole. Nothing is sent under
				// that key, so the vendor replaces nothing. The CR's own changes to it wait for a
				// successful read, and that delay is reported rather than folded into a clean update.
				dropped := dropPartialFields(body, partial)
				log.Error(rerr, "Could not read the current value to merge a partial field; the field is "+
					"omitted from this update instead of replacing what the vendor holds",
					"kind", mg.GetKind(), "fields", strings.Join(dropped, ","))
				if len(dropped) > 0 {
					h.eventRecorder.Event(mg, event.Warning(reasonPartialMergeUnavailable, "Update",
						fmt.Errorf("%s omitted from this update: the current value could not be read (%w). "+
							"Nothing was sent for %s, so no server-held key was deleted, and the change to "+
							"it will be applied once the read succeeds",
							strings.Join(dropped, ", "), rerr, strings.Join(dropped, ", "))))
				}
			default:
				if merged := mergePartialFields(body, remote, partial); len(merged) > 0 {
					log.Debug("Merged a partial field onto the vendor's current value instead of replacing it",
						"kind", mg.GetKind(), "fields", strings.Join(merged, ","))
				}
			}
		}
	}

	// LEAVE OUT AN UNCHANGED FIELD THE VENDOR ACTS ON BY PRESENCE (issue 1314).
	//
	// LAST, and after the partial merge, for the reason that block states about itself: this is the exact
	// object about to be sent and nothing after it can put back a key the request omits. Running before the
	// merge would mean merging a remote value into a key that is then deleted -- harmless, but it would
	// leave two places deciding what the body holds.
	//
	// A SPEC EDIT REACHES THIS METHOD WITHOUT AN OBSERVE (the informer enqueues CRUpdated on a spec change
	// and handleUpdate calls Update directly), so the agreement record can predate the edit. The edited
	// field is still carried, because its digest differs from the one last applied -- that is what
	// fieldsToOmit's unchanged-since check is for, and it is why the decision cannot rest on the agreement
	// alone.
	//
	// A DECLARED FIELD MISSING FROM THE BODY IS REPORTED, NOT IGNORED. omitUnchanged names top-level SPEC
	// fields, and a requestTransform or a fieldMapping can rename what the body carries. Deleting a key the
	// body does not hold would then be a silent no-op: the feature would look configured and do nothing. So
	// a field that the spec sets and the body does not carry under its own name is logged as a declaration
	// that cannot take effect -- the author's name for it does not reach the request.
	if listed := omitUnchangedFields(clientInfo.Resource.VerbsDescription); len(listed) > 0 {
		if body, isObject := reqConfiguration.Body.(map[string]interface{}); isObject {
			spec := specFields(mg)
			var omitted, unreachable []string
			for _, field := range fieldsToOmit(mg, listed) {
				if _, present := body[field]; present {
					delete(body, field)
					omitted = append(omitted, field)
					continue
				}
				if _, inSpec, serr := unstructured.NestedFieldNoCopy(spec, field); serr == nil && inSpec {
					unreachable = append(unreachable, field)
				}
			}
			if len(omitted) > 0 {
				log.Debug("Left unchanged fields out of the update body: the vendor already holds these values "+
					"and acts on their presence",
					"kind", mg.GetKind(), "fields", strings.Join(omitted, ","))
			}
			if len(unreachable) > 0 {
				log.Info("omitUnchanged names a spec field the request body does not carry under that name, so "+
					"the declaration cannot take effect; a requestTransform or fieldMapping has renamed it",
					"kind", mg.GetKind(), "fields", strings.Join(unreachable, ","))
			}
		}
	}

	response, err := apiCall(ctx, &http.Client{}, callInfo.Path, reqConfiguration)
	// NATIVE Update, so the vendor's own status is in hand -- unlike the delegated path, which can
	// only see snowplow's. On failure it travels on *restclient.StatusError; on success it is on
	// the Response. Either way this is the real external status code, not a stand-in (#253).
	h.emitAudit(ctx, mg, cli.ServerURL(), callInfo.Method, externalStatusCode(&response, err), err)
	if err != nil {
		// `handled || cerr != nil` reads the contract directly: cerr is nil when the condition
		// persisted (so this returns nil and stops retrying) and carries the conflict when the write
		// deferred (so the runtime requeues). Falling through means neither applied.
		if handled, cerr := h.stopOnAuthorizationDenied(ctx, mg, "update", err, log); handled || cerr != nil {
			return cerr
		}
		if handled, cerr := h.stopOnEndpointRefusal(ctx, mg, "update", err, log); handled || cerr != nil {
			return cerr
		}
		if handled, cerr := h.waitOnUnresolvedPath(ctx, mg, "update", err, log); handled || cerr != nil {
			return cerr
		}
		log.Error(err, "Performing REST call")
		logVendorBody(log, "update", mg, err)
		return err
	}

	// If update is asynchronous, drive the long-running operation. Model A (blocking) polls to completion
	// inline; Model B (requeue) records the operation handle and returns, letting each subsequent Observe
	// poll it once until terminal (see the create path for the full rationale).
	asyncRequeued := false
	if cfg := asyncConfigForAction(clientInfo.Resource.VerbsDescription, string(apiaction.Update)); cfg != nil {
		if asyncRequeueEnabled(cfg) {
			if err := h.recordAsyncOperation(ctx, mg, cfg, string(apiaction.Update), response, reqConfiguration, log); err != nil {
				log.Error(err, "Recording async update operation")
				return err
			}
			asyncRequeued = true
		} else {
			response, err = driveAsync(ctx, cli, clientInfo, mg, cfg, string(apiaction.Update), response, reqConfiguration, log)
			if err != nil {
				log.Error(err, "Driving async update operation")
				return err
			}
		}
	}

	// A PENDING UPDATE HAS NOT LANDED, SO ITS BODY IS NOT THE RESOURCE (#506). The trigger response of
	// an accepted-but-unfinished update describes the OPERATION -- typically {id, status, url}, where
	// `id` is the operation's, not the resource's. Clearing status and repopulating from it therefore
	// replaces the resource's identity with a description of the work being done to it.
	//
	// WHY THAT ENDS IN A DUPLICATE, measured on a stub vendor at 1.20.0, 4 of 4 accepted-then-failed
	// renames: status.id is dropped here and nothing puts it back (a responseTransform that keeps the
	// operation's id out of status.id leaves it absent; one that maps it in is worse, since `get` then
	// 404s against a well-formed operation id). The operation reports failure, Observe has no id, and
	// falls back to findby -- on the NEW name, while the vendor still holds the OLD one, because the
	// rename never landed. The findby is thus structurally guaranteed to miss: it keys on exactly the
	// field the update was changing. "Not found" is read as "does not exist" and a SECOND resource is
	// created, leaving the original at the vendor, unmanaged, with nothing on the CR saying so.
	//
	// THE SAME BRANCH WAS ALREADY FIXED ONCE, for a different field. #667 kept
	// status.resolvedResolversDigest out of what clearStatusFields touches, and wrote down why:
	// "the branch that was missed is the one that only occurs when an update is SLOW -- so the rotation
	// was retired by the act of being slow, and slowness is a vendor property, not a code path anyone
	// here controls". The identifier sits next to that digest and never got the same treatment. Hence
	// the guard here rather than another entry in controllerOwnedStatusKeys: this is not about which
	// keys are the controller's own, it is that a pending response is not a description of the resource
	// at all, so NOTHING should be projected from it.
	//
	// MODEL A (BLOCKING) IS COVERED TOO, and not in the way a first reading suggests. driveAsync returns
	// the TRIGGER response unchanged (async_handler.go: `return triggerResp, nil`) unless postGet is set,
	// in which case it returns the re-read resource. So:
	//
	//   - blocking, postGet false -> `response` is still the 202 and still the operation's body, so
	//     projecting it was wrong here in exactly the way it is wrong for requeue. The guard now keeps
	//     the known identity instead of overwriting it with an operation id. This is a FIX for blocking
	//     kinds, not merely a carve-out for requeue ones.
	//   - blocking, postGet true -> the response is the GET's, status 200, IsPending false: projection
	//     happens as before, which is right, because that body really is the resource.
	//
	// A test arm covers each, because the difference is invisible in the call here and lives two files
	// away in a branch of driveAsync.
	pendingUpdate := asyncRequeued || response.IsPending()

	// Clear status before populating with new values, unless the response has empty body.
	// If response body is empty (e.g., 204 responses), we keep the existing status
	// since the API indicates success without returning data (edge case).
	var statusBody map[string]interface{}
	if pendingUpdate {
		// Keeping the existing status is what the empty-body branch below already does; a pending
		// update wants the same treatment, not new machinery. The operation handle itself is safe
		// either way -- recordAsyncOperation persists it in ANNOTATIONS, which status writes never
		// touch -- so polling still finds it and Observe still settles the operation.
		log.Debug("Update is pending, keeping existing status until the operation settles",
			"kind", mg.GetKind(), "asyncRequeued", asyncRequeued)
	} else if response.ResponseBody != nil {
		clearStatusFields(mg)
		log.Debug("Cleared status before populating with update response", "kind", mg.GetKind())

		body := response.ResponseBody
		b, ok := body.(map[string]interface{})
		if !ok {
			log.Error(fmt.Errorf("body is not an object"), "Performing REST call")
			return fmt.Errorf("body is not an object")
		}

		if err := fieldmapping.NormalizeResponseBody(ctx, clientInfo.Resource.VerbsDescription, []string{"update"}, b); err != nil {
			log.Error(err, "Normalizing response body (fieldMapping)")
			return err
		}

		err = populateStatusFields(clientInfo, mg, b)
		if err != nil {
			log.Error(err, "Populating status fields (identifiers and additionalStatusFields)")
			return err
		}
		statusBody = b
	} else {
		log.Debug("Update response has no body, keeping existing status", "kind", mg.GetKind())
	}
	log.Debug("Updating external resource", "kind", mg.GetKind())

	// Set condition for pending responses to indicate async update operation in progress. A Model B
	// (requeue) operation is always pending on update — its handle was recorded and Observe will poll it.
	//
	// The SAME `pendingUpdate` the status guard above uses, deliberately: these two sites must agree on
	// what "pending" means, and when the rule lived twice in the source they could be changed apart.
	// That is the defect one level up that controllerOwnedStatusKeys was also written to settle.
	if pendingUpdate {
		log.Debug("External resource update is pending", "kind", mg.GetKind())
		err = unstructuredtools.SetConditions(mg, customcondition.Pending())
		if err != nil {
			log.Error(err, "Setting condition")
			return err
		}
	} else {
		// Updating, not Creating. A resource that has existed for days is not being created, and saying
		// it is sends whoever reads the condition looking for a creation that already happened -- which
		// is exactly how a permanent drift loop came to look like a slow create (#213).
		updating := customcondition.Updating()
		// Carry the drift progress Observe wrote, which this replacement would otherwise erase (issue 964).
		updating.Message = observedDriftMessage(mg)
		err = unstructuredtools.SetConditions(mg, updating)
		if err != nil {
			log.Error(err, "Setting condition")
			return err
		}

		// THE ONE PLACE THE DIGEST IS RECORDED AS A CLAIM ABOUT WHAT WAS SENT (#598). The status write
		// below carries it.
		//
		// On this branch only. A PENDING update has not landed, so recording here would retire a
		// difference the API has not yet accepted -- and if the async operation then failed, the
		// rotation would be lost rather than retried on the next poll. Pending leaves the digest
		// alone, so the difference survives until an update actually completes.
		//
		// Observe ADOPTS a digest when none is recorded, which is a weaker claim -- "assume what is
		// there now is what was sent" -- and the only one available for a resource that predates this
		// feature. This is the real claim, which is why the two must not be confused.
		if digestInScope {
			if serr := setResolverDigest(mg, digestToRecord); serr != nil {
				// Logged, not returned: the update already succeeded at the API, so failing here would
				// make the runtime retry a write that has landed.
				log.Error(serr, "Recording the resolver digest after a successful update", "kind", mg.GetKind())
			}
		}
	}

	// UNCONDITIONAL HERE, AND THAT IS NOT AN OVERSIGHT -- the Observe path's write of this same field is
	// a compare-and-set (reapplyDigestCompareAndSet) and this one deliberately is not.
	//
	// The distinction is the one the comment above draws: Observe ADOPTS ("assume what is there now is
	// what was sent"), this records a CLAIM ABOUT WHAT WAS SENT. An operator who wrote the field by hand
	// to force a push has had that push satisfied by the update that just succeeded, so retiring their
	// value is correct. Guarding here instead would leave the sentinel in place, and since the sentinel
	// never matches a computed digest, every subsequent poll would push again -- forever.
	mg, err = h.updateStatusRetrying(ctx, mg, reapplyAll(reapplyConditionTypes(mg, condition.TypeReady, customcondition.TypeUpdateBodyComplete), reapplyResponseStatus(clientInfo, statusBody), reapplyStatusKeys(mg, statusResolvedResolversDigest)))
	if err != nil {
		log.Error(err, "Updating status")
		h.eventRecorder.Event(mg, event.Warning(reasonUpdated, "Update", err))
		return err
	}

	// Record what this update SENT (#1050), after the status write because the annotation patch rebinds mg.
	// Recorded for a pending update too, unlike the resolver digest above: that digest guards a difference
	// that must survive until the write lands, whereas this records that the spec was SENT, and Observe
	// ignores a carried field until then. Fields the update body cannot carry keep their old digest, so an
	// edit to one of those stays visible.
	h.recordAppliedSpec(ctx, mg, h.updateCarriedField(ctx, cs, &clientInfo.Resource), log)

	log.Debug("Custom resource values updated", "kind", mg.GetKind())

	return nil
}

func (h *handler) Delete(ctx context.Context, mg *unstructured.Unstructured) error {
	log := h.logger.WithValues("op", "Delete").
		WithValues("apiVersion", mg.GetAPIVersion()).
		WithValues("kind", mg.GetKind()).
		WithValues("name", mg.GetName()).
		WithValues("namespace", mg.GetNamespace())

	log.Debug("Handling custom resource values deletion.")

	if h.swaggerInfoGetter == nil {
		return fmt.Errorf("swagger info getter must be specified")
	}

	clientInfo, err := h.swaggerInfoGetter.Get(mg)
	if err != nil {
		// Only proceed to delete the CR without teardown when the RestDefinition is GENUINELY absent. A
		// transient failure to list/read definitions must HOLD the finalizer and retry, otherwise a
		// momentary control-plane blip during a delete reconcile would orphan the external resource.
		if !errors.Is(err, getter.ErrDefinitionNotFound) {
			log.Error(err, "Getting REST client info; holding finalizer and retrying")
			return err
		}
		log.Debug("Getting REST client info", "error", err)
		log.Info("RestDefinition not found, CR will be deleted but real external resource will not be deleted due to missing information")
		// We can still delete the CR, but we cannot delete the external resource.
		err = unstructuredtools.SetConditions(mg, condition.Deleting())
		if err != nil {
			log.Error(err, "Setting condition")
			return err
		}
		// Teardown of a per-CR secretRef Role left by an older release never depends on the RestDefinition
		// existing. Best-effort: a failure here must not block releasing the CR's finalizer.
		if derr := h.deleteSecretRefRBAC(ctx, mg); derr != nil {
			log.Warn("secretRef RBAC teardown failed, continuing", "error", derr)
		}
		return nil
	}

	// One set per reconcile, resolving each verb to the document IT declares. Delete is the clearest case
	// for why a single client per entry point will not do: it verifies itself with the GET verb, so the
	// verification read must address the get verb's document even when the delete verb declares another
	// (#220).
	cs := newClientSet(h.dynamicClient, clientInfo, mg, h.prettyJSONDebug, h.hostPolicyCfg, h.logger)
	cli, err := cs.For(ctx, string(apiaction.Delete))
	if err != nil {
		log.Error(err, "Building REST client")
		return err
	}

	// A dispatch resource's delete is a no-op that releases the finalizer: the invocation its token names
	// is immutable history, not an object, so there is nothing to tear down and nothing to verify gone.
	// Before the delegated and OAS delete paths, both of which would look for a delete verb a dispatch
	// kind does not declare (#199).
	if handled := h.deleteDispatch(mg, clientInfo, log); handled {
		if err := unstructuredtools.SetConditions(mg, condition.Deleting()); err != nil {
			log.Warn("Setting condition", "error", err)
		}
		return nil
	}

	// If delete is delegated to a RESTAction, invoke the teardown sequence, then VERIFY the resource is
	// actually gone before releasing the finalizer — a RESTAction returns 200 even if a teardown stage
	// failed, so a bare success is not proof of deletion. Hold the finalizer (return the error) on a
	// transport failure or while the resource still exists, so the teardown is retried; release it (return
	// nil) only once verified gone.
	if ref := clientInfo.Resource.DeleteApiRef; ref != nil {
		if err := h.mutateViaRestAction(ctx, mg, ref, clientInfo.Resource.Identifiers, "delete", log); err != nil {
			log.Error(err, "Deleting via RESTAction")
			h.eventRecorder.Event(mg, event.Warning(reasonDeleted, "Delete", err))
			h.emitDelegatedAudit(ctx, mg, cli.ServerURL(), ref, err)
			return err
		}
		h.emitDelegatedAudit(ctx, mg, cli.ServerURL(), ref, nil)
		// One arbiter for every delete path (see resolveDeleteOutcome). The RESTAction reported success,
		// so deleteErr is nil: an unverifiable resource falls back to trusting that result, as before.
		if outcome := h.resolveDeleteOutcome(ctx, cs, clientInfo, mg, nil, log); outcome != nil {
			h.eventRecorder.Event(mg, event.Warning(reasonDeleted, "Delete", outcome))
			return outcome
		}
		if err := unstructuredtools.SetConditions(mg, condition.Deleting()); err != nil {
			log.Warn("Setting condition", "error", err)
		}
		if derr := h.deleteSecretRefRBAC(ctx, mg); derr != nil {
			log.Warn("secretRef RBAC teardown failed, continuing", "error", derr)
		}
		return nil
	}

	apiCall, callInfo, err := builder.APICallBuilder(cli, clientInfo, apiaction.Delete)
	if err != nil {
		log.Error(err, "Building API call")
		return err
	}
	if apiCall == nil || callInfo == nil {
		// A RestDefinition that declares no delete verb is a legitimate, supported shape: a kind whose
		// external resource is deliberately NOT removed by Krateo. This branch IS that outcome -- the
		// finalizer is released and the external resource is left alone on purpose -- so it is logged at
		// Info, naming the deliberate consequence.
		//
		// It used to log at ERROR ("API action delete not found") on this same path. An operator deleting a
		// batch of such CRs saw one ERROR line per resource at exactly the moment their correct instinct was
		// to stop at the first error, and had to be told in advance to ignore them (#291).
		log.Info("No delete verb is declared for this kind, so the external resource is intentionally left in place; releasing the finalizer",
			"kind", mg.GetKind(), "action", apiaction.Delete)
		if derr := h.deleteSecretRefRBAC(ctx, mg); derr != nil {
			log.Warn("secretRef RBAC teardown failed, continuing", "error", derr)
		}
		return nil
	}

	// A failure here is a WARNING on the delete path, not a hard stop. Resolver sources live on the CR's
	// spec, and a CR that never created successfully routinely carries a spec the resolvers cannot read —
	// making this fatal would hold the finalizer for a resource that does not exist. Whether the resource
	// is still addressable is decided below, from the path parameters; if it is, the delete proceeds
	// without the unresolved values, which for a delete request are almost never part of the call.
	resolved, err := h.resolveRequestFields(ctx, cs, clientInfo, callInfo.FieldMapping, mg)
	if err != nil {
		log.Warn("Resolving dependent lookups / field mapping resolvers, continuing", "error", err)
		resolved = nil
	}

	// Build-and-transform are one step, shared with Create, Update and dispatch (issue 718). Done here
	// AND at the rebuild below, so the single standalone transform that used to sit after both is gone --
	// that ordering was correct and was also the thing that made a fourth caller easy to forget.
	reqConfiguration, terr := buildTransformedCallConfig(ctx, callInfo, mg, clientInfo.ConfigurationSpec, resolved)
	if terr != nil {
		log.Error(terr, "Applying requestTransform")
		h.eventRecorder.Event(mg, event.Warning(reasonDeleted, "Delete", terr))
		return terr
	}
	if reqConfiguration == nil {
		log.Error(fmt.Errorf("error building call configuration"), "Building call configuration")
		return fmt.Errorf("building call configuration")
	}

	// If the delete path still has unpopulated {placeholder}s, the external resource is not addressable —
	// typically because the create never succeeded, so no identifier was ever written to status. Sending the
	// request is impossible (it is rejected before it leaves, "missing path parameter: id"), and returning
	// that error would hold the finalizer on EVERY retry: the CR would sit in Deleting forever and block its
	// namespace with it. Release the finalizer instead.
	//
	// "NOTHING CAN RE-DERIVE THE IDENTIFIER" WAS FALSE, AND IT WAS THE WHOLE OF #548.
	//
	// This branch used to release unconditionally, on the premise above. It is wrong twice over:
	//
	//   * the kind may declare FINDBY, whose identifiers routinely live on spec -- a username, a name --
	//     and are still there at delete time. The controller holds everything it needs to find the object.
	//   * and this controller HAS ALREADY DONE IT. unstructured-runtime's incomplete-create recovery
	//     (worker.go:552) calls externalResourceExists, which prefers our ExistenceChecker, whose
	//     implementation answers the not-addressable case by running findby -- and on success the runtime
	//     writes SetExternalCreateSucceeded. So in the window this issue is about, the controller resolved
	//     the resource by findby, recorded that it had, and this line then released the finalizer without
	//     consulting either the note or the mechanism.
	//
	// Measured by keycloak-provider-kog on two versions with a control: a CR deleted in the window between
	// its create landing at the vendor and its identifier reaching status left an ENABLED Keycloak user
	// with a working password after the CR was gone. The window needs nothing unusual to have gone wrong --
	// the create lands before status is written, so a `kubectl delete` moments after an apply is enough.
	//
	// The branch is ALSO reached in the common case it was written for, a create that never succeeded,
	// where releasing is correct. The two were indistinguishable here, which is why one honest behaviour
	// was chosen for both; the create-tracking annotations distinguish them, so now they are.
	if missing := pathparsing.UnresolvedPathParams(callInfo.Path, reqConfiguration.Parameters); len(missing) > 0 {
		outcome := classifyCreateOutcome(mg)
		recovered := false
		var recoveryErr error

		if outcome == createSucceeded {
			// A create landed, so something plausibly exists at the vendor. This is the only branch worth
			// spending an API call on.
			ok, rerr := h.recoverDeleteIdentifier(ctx, cs, clientInfo, mg, log)
			recoveryErr = rerr
			if ok {
				// recoverDeleteIdentifier wrote the resolved identifier into status IN MEMORY. Rebuilding
				// is what turns that into an addressable request, and it is re-checked rather than assumed:
				// populateStatusFields writes the identifiers it was given, which need not be the ones this
				// path binds.
				// The rebuild is transformed too: it is a FRESH config from the same declaration, so it
				// needs the same whole-document program the first build got. A rebuild error here is not
				// fatal -- the branch already treats a failed rebuild as "stay unrecovered" -- so it
				// leaves reqConfiguration alone rather than raising.
				rebuilt, rerr := buildTransformedCallConfig(ctx, callInfo, mg, clientInfo.ConfigurationSpec, resolved)
				if rerr != nil {
					log.Error(rerr, "Applying requestTransform to the rebuilt delete request")
				}
				if rerr == nil && rebuilt != nil {
					if still := pathparsing.UnresolvedPathParams(callInfo.Path, rebuilt.Parameters); len(still) == 0 {
						reqConfiguration = rebuilt
						recovered = true
						log.Info("Delete: the identifier was re-derived through findby, so the external resource is addressable after all",
							"kind", mg.GetKind(), "name", mg.GetName(), "path", callInfo.Path)
					} else {
						recoveryErr = fmt.Errorf("findby resolved an object but the delete path is still unresolved (%v)", still)
					}
				} else {
					recoveryErr = fmt.Errorf("findby resolved an object but the delete call configuration could not be rebuilt")
				}
			}
		}

		if !recovered {
			// RELEASE, ALWAYS. Holding the finalizer here would turn one vendor hiccup into a CR that
			// cannot be deleted and a namespace that cannot be emptied -- measured by a consumer as
			// requiring a human. An orphan that is REPORTED is recoverable; an undeletable CR is not.
			//
			// What is reported depends on whether anything can actually have been left behind, because a
			// signal that fires when nothing is wrong is one nobody reads:
			//
			//   createSucceeded + an error   -> an object may exist and we could not address it. ORPHAN.
			//   createSucceeded + no error   -> the VENDOR said not-found. Proven absent; nothing to say.
			//   never attempted / failed     -> no create landed under this CR. Nothing to orphan.
			//   incomplete                   -> unreachable; see classifyCreateOutcome.
			if shouldReportPossibleOrphan(outcome, recoveryErr) {
				ids := identifierSummary(clientInfo, mg)
				log.Warn("External resource may survive this deletion: a create succeeded but the resource could not be addressed or re-derived",
					"kind", mg.GetKind(), "name", mg.GetName(), "identifiers", ids,
					"unresolvedPathParams", strings.Join(missing, ","), "error", recoveryErr.Error())
				// The EVENT is the durable artifact, not a condition: the CR is deleted in this same pass,
				// so a condition set here would live for milliseconds. involvedObject plus the kind, name
				// and namespace repeated in the text, because the object will not exist when this is read.
				//
				// Identifiers come from the CR and never from the vendor's response.
				h.eventRecorder.Event(mg, event.Warning(reasonPossibleOrphan, "Delete", fmt.Errorf(
					"released %s/%s in namespace %q while its external resource may still exist: the create "+
						"succeeded but the resource could not be addressed (%s) and findby could not re-derive "+
						"it (%v). Check the external system for an object matching these identifiers",
					mg.GetKind(), mg.GetName(), mg.GetNamespace(), ids, recoveryErr)))
			} else {
				log.Warn("External resource is not addressable, releasing finalizer without calling the API",
					"kind", mg.GetKind(), "path", callInfo.Path,
					"unresolvedPathParams", strings.Join(missing, ","), "createOutcome", outcome.String())
			}

			if serr := unstructuredtools.SetConditions(mg, condition.Deleting()); serr != nil {
				log.Warn("Setting condition", "error", serr)
			}
			if derr := h.deleteSecretRefRBAC(ctx, mg); derr != nil {
				log.Warn("secretRef RBAC teardown failed, continuing", "error", derr)
			}
			return nil
		}
		// Recovered: fall through with a rebuilt, addressable request and delete the resource properly.
	}

	// A 404 on DELETE is the SUCCESS condition, not a failure: it means the resource is already gone.
	// Observe() a few hundred lines above already treats not-found this way; the delete path did not, and
	// that inconsistency was harmless only while the delete was issued exactly once. Holding the finalizer
	// until the resource is verified gone (#77) introduced the retry that reaches it: the first DELETE
	// succeeds, the resource disappears asynchronously, and every retry then 404s, returns an error, and
	// never releases the finalizer -- so the CR hangs in Deleting forever and the resource cannot be
	// deleted through Kubernetes at all (#98). Reported against 0.22.1 on an API with no async block
	// declared for delete.
	// The delete call is now BEST EFFORT: its status code no longer decides the finalizer's fate on its
	// own. Whatever it returns, resolveDeleteOutcome below asks the observe verb and applies one rule.
	response, err := apiCall(ctx, &http.Client{}, callInfo.Path, reqConfiguration)
	// NATIVE Delete, so the vendor's own status is in hand -- unlike the delegated path, which can
	// only see snowplow's. On failure it travels on *restclient.StatusError; on success it is on
	// the Response. Either way this is the real external status code, not a stand-in (#253).
	h.emitAudit(ctx, mg, cli.ServerURL(), callInfo.Method, externalStatusCode(&response, err), err)
	alreadyGone := false
	var deleteErr error
	if err != nil {
		if restclient.IsNotFoundError(err) {
			// Not a special case so much as the common one: every retry after a delete that took effect
			// lands here. Recorded so the async block below is skipped -- there is no operation to poll
			// and `response` holds the 404, not a handle.
			alreadyGone = true
			log.Debug("External resource already absent on delete; treating as deleted", "kind", mg.GetKind())
		} else {
			// Do NOT decide here. A failed delete is not proof the resource survived, any more than a
			// successful one is proof it is gone -- both are proxies. Record the error and let the single
			// arbiter weigh it against what the observe verb reports.
			log.Debug("Delete call failed; deferring to the observe verb", "kind", mg.GetKind(), "error", err.Error())
			deleteErr = err
		}
	}

	// If delete is asynchronous, poll the operation to completion so the resource is actually gone before
	// we report success. PostGet is not meaningful for delete (the resource no longer exists).
	//
	// Skipped when the resource was already absent: there is no operation to poll, and `response` carries
	// the 404 rather than an operation handle, so driving async over it would fail on a delete that has in
	// fact completed.
	if cfg := asyncConfigForAction(clientInfo.Resource.VerbsDescription, string(apiaction.Delete)); cfg != nil && !alreadyGone {
		if _, aerr := driveAsync(ctx, cli, clientInfo, mg, cfg, string(apiaction.Delete), response, reqConfiguration, log); aerr != nil {
			log.Error(aerr, "Driving async delete operation")
			h.eventRecorder.Event(mg, event.Warning(reasonDeleted, "Delete", aerr))
			return aerr
		}
	}

	// VERIFY the resource is actually gone before releasing the finalizer, exactly as the RESTAction branch
	// above does. A 2xx on DELETE means the deletion was REQUESTED, not that it completed: an API that
	// deletes asynchronously and declares no pollable operation in its OAS answers 200 (or 204) immediately
	// and keeps the resource in a "Deleting" state afterwards. Releasing on that response makes the CR
	// disappear while the resource still exists, and if the deletion then fails there is nothing left to
	// retry — the resource is orphaned silently and, for billable kinds, indefinitely.
	//
	// Holding the finalizer (returning the error) means the delete is retried until the resource is
	// verifiably absent. Where an async operation IS declared, driveAsync above has already polled it to
	// completion and this check simply confirms it. Where the API has no get verb to probe with,
	// resolveDeleteOutcome reports "not verifiable" and we trust the delete result, as before.
	// THE decision, for every native delete: success, 404, or any other error. resolveDeleteOutcome asks
	// the observe verb and applies one rule, so no branch above needs to reason about the finalizer.
	if outcome := h.resolveDeleteOutcome(ctx, cs, clientInfo, mg, deleteErr, log); outcome != nil {
		h.eventRecorder.Event(mg, event.Warning(reasonDeleted, "Delete", outcome))
		return outcome
	}

	log.Debug("Setting condition", "kind", mg.GetKind())

	err = unstructuredtools.SetConditions(mg, condition.Deleting())
	if err != nil {
		log.Error(err, "Setting condition")
		return err
	}

	h.eventRecorder.Event(mg, event.Normal(reasonDeleted, "Delete", fmt.Sprintf("Deleted external resource: %s", mg.GetName())))
	if derr := h.deleteSecretRefRBAC(ctx, mg); derr != nil {
		log.Warn("secretRef RBAC teardown failed, continuing", "error", derr)
	}
	return nil
}

// observeDrift answers an observe whose comparison found a difference: it records the drift bookkeeping,
// applies the latch, sets and persists the Ready condition, and returns the observation.
//
// EXTRACTED from Observe unchanged (bar the update-not-declared skip below) so the latch can be driven by a
// test through the real unstructured-runtime controller without standing up an OAS document and a vendor.
func (h *handler) observeDrift(ctx context.Context, mg *unstructured.Unstructured, res comparison.ComparisonResult, log logging.Logger) (controller.ExternalObservation, error) {
	field := res.Reason.FieldPath()
	// The VALUES go to the log; the condition gets the field and the kind of difference. A
	// condition is readable by anyone who can get the resource, and the response side of a
	// comparison is not otherwise visible there, so putting observed values in it would publish
	// them -- and an array or object value would publish a lot of them.
	log.Debug("External resource not up-to-date", "kind", mg.GetKind(), "field", field, "reason", res.String())

	// A KIND THAT CANNOT UPDATE HAS NOTHING FOR THE LATCH TO STOP (#1046).
	//
	// The latch below exists to stop issuing futile updates. With no update verb declared the runtime
	// issues none (it withholds Update on the declared verb set, #1044), so the counter and the latch are
	// meaningless work -- and worse than meaningless: the latch returns ResourceUpToDate=true, which is
	// the one input that stops the runtime writing Ready=True/UpdateNotDeclared
	// (updateWithheld := exists && !upToDate && !May(Update)). So after maxDriftRepeats checks the
	// handler's DriftNotConverging stood alone, and a kind that cannot update BY DESIGN went from
	// healthy to failed about eleven minutes in, permanently.
	//
	// Skipped entirely: nothing is counted, no signature or repeat annotation is written, no latch. The
	// drift is reported honestly (ResourceUpToDate=false) and the runtime's UpdateNotDeclared stands for
	// as long as the drift does. The unlatched path never dispatches an Update for such a kind: the
	// runtime's follow-up is gated on !updateWithheld, and an informer-sourced Update event is rewritten
	// to Observe when !May(Update) (worker.go, "Dispatching as Observe").
	noUpdate := h.updateNotDeclared()

	// THE POST-WRITE CONFIRMATION IS NOT A DRIFT CHECK (#1052).
	//
	// After a successful Update the runtime queues ONE Observe to see whether the vendor converged. It
	// dispatches nothing from that pass, but it still calls this handler, and counting it charged every
	// update two of maxDriftRepeats instead of one: the latch fired after 2 updates in about 5 minutes
	// against a budget drift.go sizes as a 15-minute settling window, and a vendor that drops writes during
	// that window was left stuck. The pass reports the observation but records NOTHING -- no count, no
	// signature -- and never latches (a latch needs a count that has just been advanced). It reads the
	// stored count, read-only, so the message still says where the budget stands.
	confirmation := !noUpdate && controller.IsPostWriteObserve(ctx)

	var sig, prevSig string
	var repeats int
	if !noUpdate {
		sig = driftSignature(mg, res)
		// Read BEFORE recording: recordDriftRepeat overwrites it, and the exposure below needs to
		// tell a restarted count from a first report.
		prevSig = mg.GetAnnotations()[annotationDriftSignature]
		if confirmation {
			repeats = driftRepeats(mg, sig)
		} else {
			var rerr error
			repeats, rerr = h.recordDriftRepeat(ctx, mg, sig)
			if rerr != nil {
				return controller.ExternalObservation{}, rerr
			}
		}
	}

	if !noUpdate && !confirmation && driftLatched(repeats) {
		// The same difference, this many times running, means the update issued for it is not
		// resolving it -- so issuing it again only repeats a write that has already been shown
		// not to work. Reported as not-Ready with the field named, and NOT as drift, because
		// reporting drift is what makes the reconciler call Update.
		//
		// This is the only place the controller declines to act on a difference it can see. It
		// is recoverable without operator action on the CR: observe still runs every poll, and
		// a different difference, or an edited spec (generation), produces a new signature and
		// a fresh attempt.
		// COUNTS CHECKS, NOT UPDATES, because that is what `repeats` is. recordDriftRepeat
		// increments on every observe reporting the same signature -- including the one that
		// latches, and every one after it, when no update is being issued at all. So "the update
		// has been issued N times" overstated it by one at the moment of latching and then kept
		// climbing while the number of updates stayed fixed: github-provider-kog measured:
		// 4 update PUTs; the message's count read 5 at the latch and 7 two resyncs later, with no further PUTs.
		//
		// The event a few lines below has always phrased this same number correctly, which is
		// why only one string changes here. Updates-issued is a DIFFERENT quantity that nothing
		// tracks, so this does not try to report it -- after latching it is a constant and would
		// need its own bookkeeping to state honestly.
		detail := driftNotConvergingDetail(res.Reason.Reason, repeats)
		if serr := unstructuredtools.SetConditions(mg, customcondition.DriftNotConverging(field, detail)); serr != nil {
			log.Error(serr, "Setting condition")
			return controller.ExternalObservation{}, serr
		}
		// ONE EVENT PER LATCH, NOT ONE PER OBSERVE (#1053). A latched resource is observed every resync for
		// life, and the message embeds the running count, so each repeat would differ and the apiserver
		// could never aggregate them. recordDriftRepeat has already persisted the count for this signature,
		// and it advances by one per observe, so it passes through maxDriftRepeats exactly once per
		// signature: that observe is the latch, every later one is a repeat of it. A new signature (another
		// generation or field) restarts the count and so emits again. The bookkeeping is the one the latch
		// already depends on, so there is nothing further to read or write that could fail the reconcile
		// over an event. The condition above is set on every observe and keeps the running count.
		if repeats == maxDriftRepeats {
			h.eventRecorder.Event(mg, event.Warning(reasonDriftNotConverging, "Update", fmt.Errorf(
				"%s", driftNotConvergingEvent(mg.GetName(), field, repeats))))
		}
		log.Info("Drift is not converging; no longer issuing the update for it",
			"kind", mg.GetKind(), "field", field, "checks", repeats)
		// Persisted here, not left to the caller. The runtime RE-FETCHES the object as soon as
		// Observe returns, so a condition that is only set in memory is discarded whichever
		// branch it then takes -- which is the other half of why the drift reason never reached
		// a CR (#213).
		if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); uerr != nil {
			log.Error(uerr, "Updating status")
			return controller.ExternalObservation{}, uerr
		}
		// exists=true, upToDate=true so no Update is queued. Not a claim that the resource
		// matches its spec -- the Ready condition just persisted says it does not.
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: true,
		}, nil
	}

	cond := condition.Unavailable()
	cond.Reason = reasonResourceNotUpToDate
	progress := driftProgress(prevSig, sig, repeats)
	if confirmation {
		progress = driftConfirmationProgress(repeats)
	}
	if noUpdate {
		progress = driftNoUpdateProgress
	}
	cond.Message = driftNotUpToDateMessage(field, res.Reason.Reason, progress)
	if serr := unstructuredtools.SetConditions(mg, cond); serr != nil {
		log.Error(serr, "Setting condition")
		return controller.ExternalObservation{}, serr
	}
	// Persisted here, because the caller does not: the runtime answers !ResourceUpToDate by
	// queueing an Update and returning, with no status write on that path. Without this the
	// reason was computed, set on an in-memory object and dropped, so a resource looping here
	// showed only whatever the Update leg last wrote (#213).
	if _, uerr := h.updateStatusRetrying(ctx, mg, reapplyConditionTypes(mg, condition.TypeReady)); uerr != nil {
		log.Error(uerr, "Updating status")
		return controller.ExternalObservation{}, uerr
	}
	return controller.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: false,
	}, nil
}
