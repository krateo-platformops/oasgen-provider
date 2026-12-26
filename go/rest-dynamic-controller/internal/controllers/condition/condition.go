package condition

import (
	"fmt"
	"strings"
	"time"

	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Reasons a resource is or is not ready.
const (
	ReasonPending string = "Pending"
	// ReasonUpdating is set after an update has been issued, until the next observe decides whether it
	// converged. It replaces the use of the runtime's "Creating" reason on that path: a resource that has
	// existed for days is not being created, and reporting that it is sent whoever reads the condition
	// looking for a creation that already happened (#213).
	ReasonUpdating string = "Updating"
	// ReasonDriftNotConverging is set when the same difference has been reported, and the same update
	// issued, enough times in a row that the update is evidently not able to fix it. The controller stops
	// issuing that update; the resource stays NOT ready, with the field named.
	ReasonDriftNotConverging string = "DriftNotConverging"
	// ReasonSpecChangeNoUpdateVerb is set when a spec field was edited after the spec was last applied and
	// this kind declares no update verb at all, so the edit can never be sent. Nothing was sent to the vendor
	// and no comparison looks at the field, so without this the CR reads Ready=True/Available (#1050).
	// The remedy is to declare an update verb in the RestDefinition, or revert the edit.
	//
	// THIS LITERAL IS A CROSS-REPO CONTRACT. A consumer rollup maps it to `failed` and pins THIS constant's
	// value, so it is exported rather than copied. It is a sibling of ReasonSpecChangeOutsideCompareScope:
	// the two causes have different remedies, so a consumer picks the remedy by reason and never parses the
	// message. It clears when the spec is reverted to what was last applied, which is why the table row is
	// not terminal.
	ReasonSpecChangeNoUpdateVerb string = "SpecChangeNoUpdateVerb"
	// ReasonSpecChangeOutsideCompareScope is set when a spec field was edited after the spec was last applied,
	// the kind DOES declare an update, but the edited field is outside its compareScope and outside what its
	// update body carries: no comparison looks at it and no update sends it (#1050). The remedy is to widen
	// compareScope, or revert the edit. Same cross-repo contract and clearing behaviour as
	// ReasonSpecChangeNoUpdateVerb.
	ReasonSpecChangeOutsideCompareScope string = "SpecChangeOutsideCompareScope"
	// ReasonCreateRefusedPersistently is set when a create has been refused long enough that the
	// refusal is evidently not transient. It reports; it does not change the retry behaviour, which the
	// runtime already bounds. See CreateRefusedPersistently for why those are separate.
	//
	// THIS LITERAL IS A CROSS-REPO CONTRACT. core-provider's cdc rollup keys an arm on this exact string
	// (core-provider#619) to map an affected composition to `childFailed` NAMED, rather than letting it
	// fall to the converging default (krateoEval's `default:` arm; core-provider's cdc, childhealth.go, read
	// 2026-12-08) -- which reported `Creating` forever for a state that is not converging.
	//
	// SO A RENAME IS A BREAKING CHANGE FOR A REPO THAT DOES NOT BUILD AGAINST US. Their arm matches the
	// reason only, and they pass our message through verbatim beside the child, deliberately -- the
	// message's wording has already changed once, after a consumer measurement falsified it, so nothing
	// parses it. Renaming this const compiles here, passes every test here, and silently drops their arm
	// back to the default.
	//
	// If it must change: tell core-provider the new literal BEFORE the release, not after.
	ReasonCreateRefusedPersistently string = "CreateRefusedPersistently"
	// ReasonCreateUnreachable is set when a resource's create is its ONLY write verb and its findby
	// matches, so the runtime can never queue that create -- it queues one only on !ResourceExists.
	// The resource's single effect cannot fire, and no reconcile will change that.
	//
	// IT REQUIRES THAT NO CREATE HAS EVER SUCCEEDED, which is what separates it from the healthy
	// terminal state. After a successful create the external object exists, so findby matches
	// forever -- correctly. Keying on a matched findby alone would report every provisioned resource
	// as broken (#629, and the false-positive family of #625).
	ReasonCreateUnreachable string = "CreateUnreachable"

	// ReasonAuthorizationDenied is set when the API answered 403 to a verb and the response carried no
	// rate-limit signal, so the refusal is a decision about this credential rather than a limit that
	// clears. The controller stops issuing that verb; the resource stays NOT ready.
	//
	// Distinct from a 401, which is deliberately NOT in this family: a 401 is what a credential being
	// rotated under us looks like, and retrying it is how rotation is tolerated (#313).
	ReasonAuthorizationDenied string = "AuthorizationDenied"

	// ReasonPaginationNotWalkable is set when a findby is refused because its pagination block is
	// misdeclared (issue 1251): no end signal, or a total that is a page count rather than a collection
	// size. It is a fact about the RestDefinition, so only an edit to it clears it (clearsBy: spec).
	//
	// NOT written for a walk outcome -- a declared header absent from one response, maxPages exhausted --
	// which a later pass may not repeat. See pagination.DeclarationError for the line.
	//
	// THE NAME describes a situation, not a verdict, like the other reasons here.
	//
	// NARROWED IN issue 1266: it used to cover the page-count contradiction as well. That case moved to
	// ReasonPaginationTotalContradicted, because it is read off vendor responses and this reason is
	// reported as clearing only by a spec edit.
	ReasonPaginationNotWalkable string = "PaginationNotWalkable"

	// ReasonPaginationTotalContradicted is set when a declared total equalled the first page's item count
	// and the NEXT page came back non-empty, so the declared "total" is a per-page count and cannot end
	// the walk (issue 1248, split out of PaginationNotWalkable by issue 1266).
	//
	// IT IS A SEPARATE REASON BECAUSE ITS EVIDENCE IS A RESPONSE, NOT A DECLARATION. A server that clamps
	// the page size below the requested one produces this contradiction with a correct RestDefinition, so
	// the routes are controller, outside AND spec: a wrong total served once clears on the next observe
	// with nothing edited. That is why it is kept OFF plumbing's terminal table and reads converging --
	// slower to fail a wait, but never wrong, which is the right trade for a string a generic consumer
	// keys on.
	//
	// It shares PaginationNotWalkable's shape and differs in exactly that: what clears it.
	ReasonPaginationTotalContradicted string = "PaginationTotalContradicted"

	// ReasonPaginationIncompleteAtMaxPages and ReasonPaginationPageUnreadable are the two outcomes of a
	// COLLECTING walk -- a 'get' that mirrors a whole collection (issue 1379) -- that did not reach the end
	// of the collection. Both leave the previous status exactly as it was, so the reason is the only thing
	// that tells an operator which happened:
	//
	//   IncompleteAtMaxPages  the collection is longer than the declared page bound
	//   PageUnreadable        a page could not be read: an error, or a missing or unreadable end signal
	//
	// THEY FOLLOW PaginationTotalContradicted, NOT PaginationNotWalkable. Their evidence is a response and
	// not a declaration: a bound that is too low today is a spec fix, but a page that failed once clears on
	// the next observe with nothing edited. So both stay OFF plumbing's terminal table and read as
	// converging -- slower to fail a wait, never wrong.
	//
	// THE WORD "Exhausted" IS DELIBERATELY ABSENT. The walker uses it for the collection genuinely ending,
	// which is this feature's SUCCESS case, so spending it on a failure would invert the vocabulary at the
	// one point where the distinction decides what an operator does next.
	//
	// Mirrored as client.ReasonPaginationIncompleteAtMaxPages / client.ReasonPaginationPageUnreadable,
	// which the walk stamps on its error; TestCollectingWalkReasonsMatchConditionVocabulary asserts the two
	// spellings have not drifted.
	ReasonPaginationIncompleteAtMaxPages string = "PaginationIncompleteAtMaxPages"
	ReasonPaginationPageUnreadable       string = "PaginationPageUnreadable"
	// ReasonCreateFailed and ReasonUpdateFailed say the verb was attempted and failed in a way that
	// retrying cannot change -- today, an endpoint the host policy refuses, which no reconcile will
	// permit until an operator edits the allowlist or the document.
	//
	// THEY EXIST BECAUSE "Creating" READS AS PROGRESS. The runtime sets Creating on both create outcomes
	// and separates them only on Synced, so a permanently stuck resource reported Ready=False/Creating --
	// and a composition rollup, a portal pill and an operator all read that as "still working on it".
	// The distinction was living in the MESSAGE, which consumers cannot branch on because it is ours to
	// reword freely; a reason is a contract and a message is prose (#42, requested by the portal).
	//
	// Named so they cannot be read as transient: "CreateError" would imply a retry is coming, which is
	// the one thing that is not true here. Mapped to childFailed by core-provider#323.
	//
	// There is deliberately NO DeleteFailed. A refused delete holds its finalizer (#261) and a
	// terminal-looking Ready reason there invites the finalizer removal that orphans a resource which
	// still exists and still costs money.
	ReasonCreateFailed string = "CreateFailed"
	ReasonUpdateFailed string = "UpdateFailed"
	// ReasonResponseObtained and ReasonNoResponseBody are the two states of TypeObserved below.
	// ReasonNoIdentifierRecorded says the create reported success but the response carried none of the
	// declared identifiers, so the external resource cannot be addressed. It is NOT "the create failed"
	// -- the create may well have landed, which is exactly why this is dangerous: the resource can exist
	// with nothing referencing it (issue 682).
	ReasonNoIdentifierRecorded string = "NoIdentifierRecorded"
	ReasonAssumedUpToDate      string = "AssumedUpToDate"
	ReasonResponseObtained     string = "ResponseObtained"
	ReasonNoResponseBody       string = "NoResponseBody"
)

// TypeObserved reports whether the last observe obtained a response body to populate status FROM, which is
// a different question from whether the resource is Ready.
//
// It exists because a CR could not distinguish three situations that look identical from outside -- a
// declared status field simply absent in all of them (#233):
//
//  1. the API returned a body and genuinely had no diagnostic to report -- healthy;
//  2. the API returned a body and the diagnostic was at a path the RestDefinition does not name --
//     mis-declared;
//  3. the observe obtained no body at all -- the diagnostic exists and is NOT being read.
//
// Case 3 is the one with consequences: a resource whose failure reason is being dropped looks exactly
// like a healthy one. TypeObserved separates it from the other two without claiming anything about any
// individual field, which matters because absence is the COMMON case: measured across five live Aruba
// resources, every healthy payload omitted both failureReason and error even though both are declared in
// the vendor's published specs. A per-field warning would therefore fire constantly on correct input,
// which is the mistake #228 was -- a warning about a shape the verb is defined not to have.
//
// It is deliberately a condition that TRANSITIONS rather than a marker that is only ever set. A condition
// whose status never changes carries a lastTransitionTime from the first time it was set, forever, so an
// always-True "Observed" would answer "populated from a response obtained WHEN?" with the wrong date. By
// flipping to False when no body is obtained, the timestamp means what a reader assumes it means.
const TypeObserved string = "Observed"

// Pending returns a metav1.Condition indicating that a resource is pending. This means that the resource has been created or updated, but is not yet ready for use.
func Pending() metav1.Condition {
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonPending,
	}
}

// PendingReferent returns the SAME condition as Pending, with a message naming what the resource is
// waiting for.
//
// Identical Type, Status and Reason, deliberately. `IsConditionSet` compares those three and NOT the
// message, so the `notfound && IsConditionSet(mg, Pending())` guard in Observe keeps matching and no
// control flow changes -- this adds information to the CR and nothing else. A distinct Reason would stop
// that guard matching and silently turn a waiting resource into one reported as not existing, which is a
// behaviour change masquerading as a diagnostic improvement.
//
// It exists because `Pending` alone cannot be acted on (#323). Four code paths set it, and two of them are
// not async at all: a dependentLookup whose referent is missing sets Pending with NO operation handle, so
// nothing in the async machinery will ever move it off. If that referent never appears -- a typo in a
// lookup, a CR nobody created -- the resource waits forever, correctly reporting Ready=False/Pending, and
// an operator cannot tell it apart from an async create that is thirty seconds in and about to succeed.
//
// The detail is already structured where it is produced: errLookupReferentMissing names the lookup and the
// value it was matching. It reached only a Debug log, which is off by default.
func PendingReferent(detail string) metav1.Condition {
	c := Pending()
	c.Message = detail
	return c
}

// Updating returns a condition indicating that an update has been issued and its effect is not yet
// observed. Not Ready: the resource is known to differ from its spec, and whether the update fixed that is
// exactly what the next observe decides.
func Updating() metav1.Condition {
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonUpdating,
	}
}

// DriftNotConverging returns a condition indicating that a difference has been reported repeatedly and the
// update issued for it has not resolved it, so the controller has stopped issuing that update.
//
// Deliberately NOT Ready and deliberately not an error. The resource genuinely does not match its spec, so
// claiming Ready would be false; but nothing is retryable either, because the one action available has been
// tried and changed nothing. The remedy is a declaration change (usually a responseTransform reconciling a
// request/response shape divergence), which is a human's decision, so the condition's job is to say which
// field and stop.
// CreateRefusedPersistently returns a condition saying this resource has been not-Ready long enough
// that the refusal is evidently not transient, so an operator should look at it.
//
// IT ANNOUNCES; IT DOES NOT CHANGE THE RETRY BEHAVIOUR, and that separation is the whole point. The
// runtime already bounds the retries: rest-dynamic-controller passes WithMaxRetries(5) and an
// exponential limiter (1s base, 90s ceiling), and worker.go drops the event once NumRequeues reaches
// the budget. Because the limiter's Forget runs on SUCCESS ONLY, a resource that keeps failing never has
// its count reset -- so the budget is spent once per object LIFETIME, not per cycle, and every later
// resync is dropped immediately.
//
// The drop logs at DEBUG and sets nothing. The log level comes from the chart, so on a default install
// nothing visible happens at all: "stopped retrying" and "still retrying" look identical from
// `kubectl get`. THAT is the gap this condition closes, and it is the only one -- suppressing further
// requests here would mean not returning controller.CreateNotCommitted, which hands the create to the
// runtime's existence-confirm path, where a kind that cannot answer existence sits at
// CreateOutcomeUnknown and cannot even be deleted (issue 818). A signal is additive; a behaviour change
// there is a regression.
//
// THE MESSAGE SAYS "not Ready for <d>" RATHER THAN "retried for <d>", and <d> is not a retry count:
// the clock is the krateo.io/create-refused-since annotation, and has been since release 0.96.0 (issue
// 929, #940). Before 0.96.0 it was the Ready condition's lastTransitionTime, whose Upsert compares
// STATUS and not Reason; anything that still calls Ready's stamp the anchor is describing a release
// before 0.96.0.
//
// WHAT THE WORDING IS EXACT ABOUT, AND WHAT IT APPROXIMATES. A resource that reports is not Ready at
// that moment -- createRefusedLongerThan vetoes a Ready=True resource outright -- so the state the
// message names is observable rather than inferred. The INTERVAL, though, is measured from the first
// refusal, so a Ready interlude between that stamp and now would not be subtracted, and the wording
// would overstate by its length. The wording is kept because the alternative, "retried for <d>", is
// not observable at all: the limiter's count is spent once per object lifetime and nothing publishes
// it. See createRefusedLongerThan for the clock's derivation and why the two external-create-* stamps
// cannot serve.
func CreateRefusedPersistently(d time.Duration, code int, detail string) metav1.Condition {
	msg := fmt.Sprintf("the vendor has refused this create and the resource has not been Ready for %s", d.Round(time.Second))
	if code != 0 {
		msg += fmt.Sprintf(" (last status %d)", code)
	}
	if detail != "" {
		msg += ": " + detail
	}
	// THE RETRY BUDGET RESETS EVERY RESYNC, so this must not say the controller has stopped.
	//
	// The previous wording was "The retry budget is spent, so the controller is no longer re-sending
	// within each cycle", written on a reading of the limiter that a consumer's measurement
	// falsified: a full retry series runs in EVERY resync cycle, indefinitely. The limiter keys its
	// failure map on the boxed Event VALUE, and Event carries a QueuedAt timestamp -- so a retry
	// re-adds the identical value and its attempts accumulate, while each fresh enqueue is a NEW key
	// whose count starts at one. MAX_ERROR_RETRIES caps retries PER ENQUEUED EVENT.
	//
	// A reader of the old sentence would conclude the system had given up. It had not, and it never
	// does: a consumer measured ~6 refused calls per CR per cycle with no taper.
	msg += ". The in-cycle retry budget is spent, and the controller will try again on the next " +
		"resync -- it has NOT stopped retrying"
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonCreateRefusedPersistently,
		Message:            msg,
	}
}

func DriftNotConverging(field, detail string) metav1.Condition {
	msg := detail
	if field != "" {
		msg = "field " + field + ": " + detail
	}
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonDriftNotConverging,
		Message:            msg,
	}
}

// SpecChangeNoUpdateVerb returns the Ready=False condition for a spec edit on a kind that declares no update
// verb (#1050). Ready only: Synced is deliberately left alone, because the reconcile itself succeeded.
//
// The message is the only guidance an operator gets when the composition goes red, so the caller builds it
// to name the changed field(s) AND the remedy (see specChangeMessage).
func SpecChangeNoUpdateVerb(message string) metav1.Condition {
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonSpecChangeNoUpdateVerb,
		Message:            message,
	}
}

// SpecChangeOutsideCompareScope returns the Ready=False condition for a spec edit to a field outside the
// kind's compareScope that no update body carries (#1050). Ready only, like SpecChangeNoUpdateVerb.
//
// The literal is spelled out here rather than shared through a helper: the reason census resolves a
// condition literal's Reason only when it is a named constant at the literal.
func SpecChangeOutsideCompareScope(message string) metav1.Condition {
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonSpecChangeOutsideCompareScope,
		Message:            message,
	}
}

// CreateUnreachable returns a condition indicating that this resource's create is its only write verb
// and can never be queued, so its one effect will never fire.
//
// Deliberately NOT Ready, and deliberately not an error, matching DriftNotConverging: nothing failed
// and nothing is retryable. The runtime queues a Create only on !ResourceExists, so a findby that
// matches closes the only door. The remedy is a declaration change -- identifiers the findby response
// does not carry, or expressing the action as a dispatch verb -- which is a human's decision.
//
// WHY THIS CONDITION EXISTS AT ALL, rather than just the event that accompanies it. The measured
// symptom (#629) is an INVERTED health signal: the stuck resource reported Ready=True/Synced while a
// working one reported Ready=False/Pending, so triaging by CR health picked the broken one. An event
// does not appear in `kubectl get`, so an event alone would leave that table unchanged -- it would
// close the issue on the half it did not complain about.
//
// Note both now read Ready=False, for different reasons; the REASON is what distinguishes a stuck
// resource from one with a create in flight. That is the deliberate cost of making the stuck one
// visible at all.
func CreateUnreachable(detail string) metav1.Condition {
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonCreateUnreachable,
		Message:            detail,
	}
}

// PaginationNotWalkable returns Ready=False for a findby whose pagination declaration cannot be
// used. detail is the paginator's own refusal, which names the field to edit; it is built from the
// declaration alone and carries no vendor response text (#334).
//
// It exists because the alternative, left to unstructured-runtime, is Ready=Unknown/ObserveFailed, which a
// composition rollup reads as converging: a declaration fault that no pass will clear presents as an
// install still in progress, indefinitely.
func PaginationNotWalkable(detail string) metav1.Condition {
	msg := "the findby's pagination declaration cannot be used, so the search is refused rather than guessed"
	if detail != "" {
		msg = msg + ": " + strings.TrimRight(detail, ".")
	}
	msg = msg + ". THIS WILL NOT CLEAR ON ITS OWN: edit the RestDefinition's pagination block."
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonPaginationNotWalkable,
		Message:            msg,
	}
}

// PaginationIncompleteAtMaxPages reports a COLLECTING walk that stopped at the declared page bound with
// the collection still going (issue 1379). The previous status is kept untouched, so this reason is the
// only thing that distinguishes it from a page that could not be read.
//
// Ready=False and NOT terminal: raising maxPages is a spec fix, but a collection that grew past the bound
// today may fit tomorrow, and a vendor serving fewer items per page than it did yesterday produces this
// from a correct declaration.
func PaginationIncompleteAtMaxPages(detail string) metav1.Condition {
	msg := "the collection is longer than the declared maxPages, so the previous list is kept rather than replaced by a short one"
	if detail != "" {
		msg = msg + ": " + strings.TrimRight(detail, ".")
	}
	msg = msg + ". Raise pagination's maxPages for this verb, or narrow the read; the list already published is " +
		"unchanged and a later pass may complete on its own."
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonPaginationIncompleteAtMaxPages,
		Message:            msg,
	}
}

// PaginationPageUnreadable reports a COLLECTING walk that could not read a page (issue 1379) -- the request
// failed, the body could not be parsed, or a declared end signal was missing or unreadable.
//
// Ready=False and NOT terminal, deliberately: the evidence is one response. A page that failed once
// usually succeeds on the next pass with nothing edited, so a terminal reading would fail an install that
// would have worked.
func PaginationPageUnreadable(detail string) metav1.Condition {
	msg := "a page of the collection could not be read, so the previous list is kept rather than replaced by a short one"
	if detail != "" {
		msg = msg + ": " + strings.TrimRight(detail, ".")
	}
	msg = msg + ". No list is published from an unfinished walk; the next resync starts again from the first page."
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonPaginationPageUnreadable,
		Message:            msg,
	}
}

// PaginationTotalContradicted returns Ready=False for a findby whose declared total was contradicted by
// the pages themselves: the total equalled the first page's item count and the next page was non-empty.
//
// DELIBERATELY WORDED WITHOUT "THIS WILL NOT CLEAR ON ITS OWN", which PaginationNotWalkable's message
// carries. This one MAY clear on its own -- a clamped page size produces it from a correct declaration --
// so a message promising otherwise would send an operator to edit a field that is right (issue 1266).
func PaginationTotalContradicted(detail string) metav1.Condition {
	msg := "the findby's declared total was contradicted by the pages read, so the search is refused rather than guessed"
	if detail != "" {
		msg = msg + ": " + strings.TrimRight(detail, ".")
	}
	msg = msg + ". If the server clamps the page size, the declaration may be correct and a later pass may " +
		"succeed; if it does not, declare a field holding the size of the whole collection."
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonPaginationTotalContradicted,
		Message:            msg,
	}
}

// AuthorizationDenied returns a condition indicating that the API refused a verb for this credential, so
// the controller has stopped issuing it.
//
// Deliberately NOT Ready and deliberately not an error, matching DriftNotConverging: the resource does not
// match its spec, so Ready would be false, and nothing is retryable because the only action available has
// been refused by a decision the controller cannot influence. The remedy is a credential or policy change,
// which is a human's, so this condition's job is to name the verb and stop.
//
// THE VENDOR'S EXPLANATION IS NOT IN THE MESSAGE, deliberately. A 403 body routinely names the required
// scope or role, which is exactly what an operator wants -- but a condition is readable by anyone with
// `get` on the CR while an error reaches logs and events, which are operator-only. #334 made that call for
// error bodies generally and this follows it rather than carving out an exception for the one body most
// likely to describe someone's permission model. The message says where to look instead.
// CreateFailed and UpdateFailed report a verb that failed permanently, carrying the cause in the message
// while the REASON carries the only distinction a consumer can key on: this is not converging.
//
// The detail goes in the message rather than into more reasons on purpose. A refused endpoint, a malformed
// request and a rejected payload are all "attempted, failed, will not self-correct" to every consumer of
// the rollup, and splitting them would multiply a cross-repo contract to say something only a human reads.
func CreateFailed(detail string) metav1.Condition {
	return permanentVerbFailure(ReasonCreateFailed, "create", detail,
		"Correct the endpoint allowlist and restart the controller, then DELETE AND RECREATE this resource.")
}

func UpdateFailed(detail string) metav1.Condition {
	// An update refusal does not imply nothing exists: the resource was created, so recreating it would
	// be the wrong advice. Only the remedy differs from CreateFailed.
	return permanentVerbFailure(ReasonUpdateFailed, "update", detail,
		"Correct the endpoint allowlist and restart the controller; the external resource exists and need not be recreated.")
}

// permanentVerbFailure's message states that NOTHING retries the verb on its own, not merely that the
// verb will not be retried: the allowlist is read at process start, so correcting it clears nothing
// until the operator acts. The remedy is passed in because it differs per verb. The detail is the
// controller's own refusal text; no vendor response text belongs here (#334).
func permanentVerbFailure(reason, verb, detail, remedy string) metav1.Condition {
	msg := "the " + verb + " request will not be retried because it cannot succeed as declared"
	if detail != "" {
		msg = msg + ": " + strings.TrimRight(detail, ".")
	}
	msg = msg + ". THIS WILL NOT CLEAR ON ITS OWN. " + remedy
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            msg,
	}
}

func AuthorizationDenied(verb string) metav1.Condition {
	msg := "the API refused this request for the configured credential; see the controller log for the API's explanation"
	if verb != "" {
		msg = "the API refused the " + verb + " request for the configured credential; see the controller log for the API's explanation"
	}
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonAuthorizationDenied,
		Message:            msg,
	}
}

// Observed reports that the last observe obtained a response body, so the declared status fields were
// populated from it. A status field still absent after this is absent because the API did not send it.
func Observed() metav1.Condition {
	return metav1.Condition{
		Type:               TypeObserved,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonResponseObtained,
	}
}

// NotObserved reports that the last observe obtained NO response body, so nothing was populated and the
// absence of a declared status field says nothing about the external resource.
//
// Not expressed as Ready=False: the resource may well exist and be fine, and the observe may have decided
// that from a status code alone. What is unknown is the CONTENT of its status, which is a different claim
// from the resource not being ready, and conflating them would make every bodyless observe look like a
// failed one.
func NotObserved(detail string) metav1.Condition {
	msg := "the observe obtained no response body, so declared status fields were not populated and their absence is not evidence about the external resource"
	if detail != "" {
		msg = msg + ": " + detail
	}
	return metav1.Condition{
		Type:               TypeObserved,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonNoResponseBody,
		Message:            msg,
	}
}

// TypeResolverDigestRecorded reports whether this controller can actually RECORD the secretRef
// resolver digest it uses to detect a rotated Secret (#598) -- which is a different question from
// whether the resource is Ready, and must not be answered on TypeReady.
//
// WHY IT NEEDS A TYPE OF ITS OWN. SetConditions upserts by Type and replaces the entry wholesale, so
// anything written on TypeReady here would fight the one place Ready is decided on the observe path
// and whichever ran last would win. That is the defect #637 shipped: a condition set on a path the
// runtime later overwrites is inert, and inert in a way no test on the condition's constructor can
// see. A resource can be perfectly Ready and still have an undetectable rotation, so the two facts
// need two channels.
//
// IT SURVIVES EXACTLY WHERE THE DIGEST FIELD DOES NOT, which is the whole reason a condition is the
// carrier. Measured on a rendered CRD: status is a closed schema whose properties are
// [conditions, html_url, id, name, observedGeneration] with no preserve-unknown-fields, so an
// undeclared digest field is pruned -- but `conditions.items.properties.type` is a plain string with
// no enum, so a NEW condition type is storable on that same un-regenerated CRD. The report therefore
// gets through on precisely the clusters where the thing it is reporting about is broken.
const TypeResolverDigestRecorded string = "ResolverDigestRecorded"

// ReasonAdoptedWithoutComparison is the third state's reason, and the Event reason beside it. One string
// for both, so a single search finds every channel that reports the adoption.
const ReasonAdoptedWithoutComparison string = "AdoptedWithoutComparison"

// The four states of TypeResolverDigestRecorded.
const (
	ReasonResolverDigestRecorded    string = "DigestRecorded"
	ReasonResolverDigestFieldAbsent string = "DigestFieldAbsent"
	// ReasonResolverDigestKeyUnavailable: the detector cannot run at all, because this controller
	// cannot read the key it fingerprints values under.
	//
	// THIS STATE EXISTS BECAUSE IT WAS MISSING, and azuredevops-provider-kog asked the question that
	// found it. A key that could not be read made the controller log once per pass and write nothing
	// to the resource: credential resolution still works, every create and update succeeds, the
	// resource reads as healthy, and rotation detection is off indefinitely. That is the silence
	// issue 598 exists to prevent, reintroduced by 598's own fix -- and the comment at the call site
	// asserted the opposite, that "the write path reports it loudly", which is true of the REFERENCED
	// Secret failing and false of this key.
	ReasonResolverDigestKeyUnavailable string = "DigestKeyUnavailable"
)

// ResolverDigestRecorded says the digest was written and read back from the live object, so a
// rotation of a referenced Secret will be detected.
func ResolverDigestRecorded() metav1.Condition {
	return metav1.Condition{
		Type:               TypeResolverDigestRecorded,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonResolverDigestRecorded,
		Message: "the secretRef resolver digest is recorded on this resource, so a change to a " +
			"referenced Secret will be detected and pushed on the next reconcile",
	}
}

// ResolverDigestFieldAbsent says the digest was written and came back absent, so the apiserver
// pruned it and rotation detection cannot work for this resource.
//
// LOUD RATHER THAN SILENT IS THE ENTIRE POINT. A pruned write exits 0 and returns no error, so
// without this the feature would be exactly as inert as the defect it was built to fix, with nothing
// anywhere saying so. It does NOT make the resource un-Ready: the resource may be in perfect shape
// and this says only that one detector is unavailable for it.
//
// Not retryable, and deliberately not phrased as transient: the remedy is to regenerate the CRD,
// which is an operator's action.
func ResolverDigestFieldAbsent() metav1.Condition {
	return metav1.Condition{
		Type:               TypeResolverDigestRecorded,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonResolverDigestFieldAbsent,
		Message: "this resource's CRD does not declare status." + "resolvedResolversDigest" + ", so the " +
			"apiserver discarded it. A change to a referenced Secret will NOT be detected for this " +
			"resource until its CRD is regenerated -- re-apply its RestDefinition, or upgrade the " +
			"provider that generated it, so the field is declared",
	}
}

// ResolverDigestKeyUnavailable says this controller cannot read the Secret holding the key it
// fingerprints referenced values under, so no digest can be computed and no rotation will be noticed.
//
// FALSE, and deliberately not a degraded-but-working state: nothing about the detector is working. The
// resource itself may be perfectly healthy -- resolving, creating and updating never touch this key --
// which is precisely why the operator needs telling, because nothing else on the resource will look
// wrong.
//
// THE SECRET'S NAME IS IN THE MESSAGE because it is the one thing the operator cannot derive: the
// provider chooses it and hands it to the controller, which never builds it. An empty name falls back
// to a description rather than printing "Secret ", since a controller that was never given a name is a
// different fault from one whose named Secret is unreadable.
func ResolverDigestKeyUnavailable(secretName string) metav1.Condition {
	where := "the Secret holding its resolver-digest key, whose name it was not given"
	if secretName != "" {
		where = "Secret " + secretName
	}
	return metav1.Condition{
		Type:               TypeResolverDigestRecorded,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonResolverDigestKeyUnavailable,
		Message: "this controller cannot read " + where + ", so it cannot fingerprint the values it " +
			"resolves. A change to a referenced Secret will NOT be detected for this resource until " +
			"the key is readable again. The resource is otherwise unaffected: resolving, creating and " +
			"updating do not use this key",
	}
}

// ResolverDigestAdoptedWithoutComparison says the digest recorded on this resource was written by the
// unkeyed scheme that preceded the keyed comparison (issue 1365), so the current values were adopted as
// the new baseline rather than compared against it.
//
// A THIRD STATE OF TypeResolverDigestRecorded, NOT A TYPE OF ITS OWN -- and the first draft of this
// feature did add a separate `ResolversDigest` type, which was wrong twice over. Two condition types
// whose names differ by one letter and one word, both about the same detector, is a reader's problem on
// every CR; and this type already answers exactly the question being asked, "is rotation detection
// working for this resource, and how". Adoption is a third answer to that question, so it is a third
// reason on it. It also means the condition array does not grow, which matters because a consumer's page
// builder offers `.status.conditions[0].type` as a default Status column.
//
// STATUS True. Detection IS in place from here on; what was skipped is one comparison, once. A consumer
// audit found two displays that treat every non-True condition as not-good, so Unknown -- the more
// literal reading of "adopted without comparing" -- would report a fault where there is none.
//
// FieldAbsent WINS OVER THIS when both apply, which is why the choice is made at the read-back and not
// in the branch that adopts: a pruned field means detection is off entirely, which is strictly more
// important than how the value that was not stored had been arrived at.
//
// THE MESSAGE NAMES NO VALUE, NO DIGEST AND NO VENDOR TEXT. The condition is readable by anyone with
// `get` on the CR -- the same readership the keyed digest keeps secret values away from.
func ResolverDigestAdoptedWithoutComparison() metav1.Condition {
	return metav1.Condition{
		Type:               TypeResolverDigestRecorded,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonAdoptedWithoutComparison,
		// THE SECOND SENTENCE USED TO PROMISE SOMETHING THAT HAD ALREADY HAPPENED, and
		// azuredevops-provider-kog caught it: it said "the next successful update records a comparable
		// digest", while adoption writes a comparable digest in the very pass that sets this condition.
		// It also implied a transition a reader would wait for and never see, because the next update
		// does not touch this condition. The first sentence is now cause-neutral too -- adoption has two
		// causes, a pre-upgrade digest and a digest under a key that no longer exists.
		Message: "The recorded digest could not be compared with this controller's current one, so the " +
			"current values were adopted as the baseline without being compared. Changes from now on " +
			"are compared.",
	}
}

// ReasonNoCreateVerbDeclared is set when the runtime asked for a create and the definition declares
// no create action at all -- no create verb, no dispatch, no createApiRef.
//
// REMOVED IN 0.65.0 (#645) AND REVIVED HERE, and the round trip is the useful part of its history.
//
// It was written on TypeReady inside Create, persisted, and then replaced by the runtime's
// create-failure branch in the same reconcile -- so it existed for under a second and never reached a
// settled CR. #645 removed it on the grounds that a write which cannot win costs a status write per
// reconcile to produce a transient nobody can key on, and a reason whose visibility depends on poll
// timing is worse for an alert rule than no reason at all.
//
// What changed is not the condition but who owns the write. Under unstructured-runtime's
// ResultCreator (v1.17.0), a handler returning CreateResult{Requested: false} with a nil error has
// its conditions UPSERT and KEPT: setCreateConditions stamps the default Synced=ReconcileSuccess only
// when the handler returns no TypeSynced of its own. So the reason survives, and #645's argument no
// longer applies.
//
// THE COST #645 DID NOT ACCOUNT FOR, which is why reviving it matters rather than merely being
// possible: with no specific reason, such a resource settles at Ready=False/Creating, and
// core-provider's rollup classifies `Creating` as childConverging -- so a composition containing a
// kind that can never be created reports Ready=False/Creating FOREVER while nothing progresses
// (#660). That hole is not closable in the rollup, because `Creating` is genuinely ambiguous between
// a create in flight and a create that is impossible, and no arm can separate what the reason does
// not distinguish. Only a specific reason from this side closes it. core-provider's arm mapping this
// exact string to childFailed is merged ahead of its arrival.
//
// DISTINCT FROM ReasonCreateUnreachable on purpose, and both are mapped. There the create exists and
// cannot be queued, and the remedy is to change the identifiers or use a dispatch verb. Here there is
// nothing to queue, and the remedy is to declare a create verb or accept that the Kind only observes.
// Folding them together would give an operator one reason and two incompatible fixes.
const ReasonNoCreateVerbDeclared string = "NoCreateVerbDeclared"

// NoCreateVerbDeclaredConditions returns BOTH conditions a refusal must carry, for a handler
// returning CreateResult{Requested: false}.
//
// TWO, NOT ONE, and the Synced half is deliberate. The runtime stamps Synced=ReconcileSuccess when a
// handler returns no TypeSynced -- which is correct for a WAIT (the reconcile did its job and the
// resource may yet exist) and wrong for a REFUSAL, where reporting a successful sync on a resource
// that can never exist tells a reader the opposite of the truth. So a refusal returns its own Synced
// and the runtime leaves it.
//
// Not Ready-only, and not an error either: an error return would take the runtime's error path, which
// is what used to overwrite the reason, and would also reintroduce a rate-limited retry of something
// no retry can change.
// findByDeclared SELECTS THE SECOND SENTENCE, and the parameter exists because the first sentence
// alone is read as a diagnosis. An adopt-only Kind -- findby, get and update, no create, by design --
// is a supported shape, and issue 920 measured it reporting a message that named only what was
// MISSING. The code cannot tell that shape apart from an author who forgot a create verb, so neither
// message guesses: each states what will HAPPEN next for the definition it was given, and each still
// names the remedy for the other reading.
//
// The reason string is NOT varied with it. core-provider's rollup classifies children by reason, so a
// second reason here would need a matching classification there; that is what refuted renaming this
// one to WaitingForExternalResource (920's first proposal, withdrawn).
func NoCreateVerbDeclaredConditions(findByDeclared bool) []metav1.Condition {
	const prefix = "the runtime asked for this resource to be created, but its definition declares no " +
		"create action: no create verb, no dispatch verb and no createApiRef. Nothing will be " +
		"created for it"
	msg := prefix + ", and it declares no findby, so nothing can adopt an existing one either. If " +
		"the vendor exposes a creation endpoint, declare it in spec.resource.verbsDescription; if it " +
		"does not, this Kind can only observe"
	if findByDeclared {
		msg = prefix + ". It declares a findby, so it becomes Ready if and when that findby matches " +
			"an existing external resource. If instead this Kind should create its own, declare a " +
			"create endpoint in spec.resource.verbsDescription"
	}
	now := metav1.Now()
	return []metav1.Condition{
		{
			Type:               condition.TypeReady,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: now,
			Reason:             ReasonNoCreateVerbDeclared,
			Message:            msg,
		},
		{
			Type:               condition.TypeSynced,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: now,
			Reason:             ReasonNoCreateVerbDeclared,
			Message:            msg,
		},
	}
}

// NoIdentifierRecorded reports that this resource cannot be observed because no identifier was ever
// recorded for it, on a kind that DECLARES a get verb and so is observable in principle.
//
// WHY THIS IS NOT Available, WHICH IS WHAT IT REPLACED. The branch that returns this used to assume the
// resource was up to date, set Available, and return {exists: true, upToDate: true} -- WITHOUT MAKING ANY
// HTTP REQUEST. Measured on a cluster against real GitHub (issue 682): a duplicate create answered 303,
// the redirect's list body was read as the created object, every identifier was silently skipped, and the
// CR then sat at Ready=True/Available for as long as it existed with the external resource unmanaged. Two
// observes, zero requests. A spec edit would never have reached the vendor.
//
// WHY IT IS NOT "not exists" EITHER. Reporting not-exists sends the runtime back to Create, and on a
// vendor that mints the identifier that creates a duplicate on every pass. Both plausible answers are
// destructive in opposite directions, so the honest answer is neither: refuse, and say why.
//
// This is the FOURTH place in this codebase where "I could not determine this" has to be its own answer,
// after Exists (a synthesised 404 is not proof of absence), liveInstanceCount (a failed LIST is not zero
// instances) and the delete guard (unverifiable must not read as deleted). All four are paths where the
// plausible value is also the destructive one.
func NoIdentifierRecorded(detail string) metav1.Condition {
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonNoIdentifierRecorded,
		Message:            detail,
	}
}

// AssumedUpToDate reports a resource whose state was ASSERTED rather than observed.
//
// Status stays TRUE, deliberately. The honest status would arguably be Unknown -- nothing looked at the
// resource -- but Unknown is not a free choice downstream: core-provider's krateoReady keys Unknown on
// the REASON, so an Unknown it does not recognise falls to its default and holds every parent
// composition at Ready=False/Creating for as long as the assumed path lasts, which is forever. Swapping
// a false-healthy for a permanent false-converging is worse: the first is wrong and quiet, the second is
// wrong and looks like a stuck deploy. So the fix is to make the REASON distinguishable and leave the
// status alone (#709).
//
// core-provider's PR #538 maps Ready=True + AssumedUpToDate to childUnevaluated -- honest ignorance,
// the same answer ZeroEvidence gets -- and leaves every other True as childHealthy. Their arm matches
// status True ONLY, which they corrected explicitly: Ready=Unknown/AssumedUpToDate would miss it and
// fall through to converging. So this constructor must keep Status True, and a future change to Unknown
// is a cross-repo change rather than a local one.
//
// AND IT TAKES A CONSUMER VERSION, which a reader of this constructor cannot otherwise discover.
// Confirmed by the core-provider session from their own code, at their canonical ref
// (kp/main; note their `origin` is a stale fork, so a reader checking this must name the remote):
//
//	childhealth.go        krateoEval, case status == "True" && reason == "AssumedUpToDate": -> childUnevaluated
//	                      with cause causeAssertedReady (read 2026-12-08, no line number: they drift)
//	                      pinned by assumeduptodate_test.go
//	FIRST SERVED BY        core-provider 2.13.104
//	ON 2.13.103 AND EARLIER it falls through the generic `status == "True"` arm to childHealthy --
//	                      i.e. EXACTLY as the condition.Available() this replaced.
//
// So on a cluster below 2.13.104 this constructor changes what the CR SAYS and nothing about what any
// parent composition CONCLUDES. That is not a reason to withhold it -- their stated rule is that
// waiting for a consumer to map a reason is waiting for the defect -- but anyone citing #709 as "the
// false-healthy fix" must say which core-provider version they mean. The openstack-ironic-operator-kog
// session raised exactly this and was right to.
//
// EVERY REASON WE PUBLISH HAS SUCH A FLOOR, so they belong together rather than one per constructor.
// Bisected by openstack-ironic-operator-kog over core-provider's tags at their canonical remote, with
// `childHealthy` present at every tag as the control, and confirmed by core-provider themselves:
//
//	TerminalByDesign   mapped from core-provider 2.13.99    (not yet produced here)
//	AssumedUpToDate    mapped from core-provider 2.13.104   (produced here since 0.73.0)
//
// BELOW A FLOOR THE REASON IS NOT MATCHED AND FALLS TO THEIR `default: childConverging`. For
// TerminalByDesign that is indistinguishable from the Pending it would replace -- so, in that session's
// words, "the regression is not in the conditions, it is in the confidence": three repos' documents
// would say it reads healthy while the parent converges exactly as before.
//
// AND HOW THAT STAYED INVISIBLE, which is the reusable part: every repo verified its own half at its own
// version, and core-provider's arm reached a third repo as a LINE NUMBER. A line number carries no
// version. Cite a reason's mapping by the consumer's TAG, never by the file and line it lives on.
//
// Two further facts about the rollup, so nobody re-derives them from this file: an unevaluated child
// never holds a parent back (the parent is Ready=True/Available, or AvailablePartialCoverage once
// unevaluated*2 > total, and only Ready=Unknown/ZeroEvidence when ALL children are unevaluated); and
// from their #539 such children are counted under status.unevaluatedChildren.assertedReady, which makes
// this countable on a cluster instead of inferred.
//
// WHAT IT DOES NOT MEAN. This is not "the resource is fine". It is "nothing here looked, so take the
// True with that in mind". The only reader that could previously tell the difference was a human
// reading the message, and a rollup cannot key on prose.
func AssumedUpToDate(message string) metav1.Condition {
	return metav1.Condition{
		Type:               condition.TypeReady,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonAssumedUpToDate,
		Message:            message,
	}
}

// TypeUpdateBodyComplete reports whether the last update sent the whole body the CR expressed, or whether
// the update-body prune dropped some of it (issue 972).
//
// IT IS A TYPE OF ITS OWN AND NEVER Ready. A Ready=False with a reason a consumer does not map is read by
// composition-dynamic-controller's krateoEval as "converging", which holds the parent composition at
// Creating for as long as the state lasts -- and a prune is a STEADY state, so that is indefinitely, on a
// resource that is not unhealthy. krateoEval reads only a child's Ready condition and skips every other
// type, so a dedicated type is invisible to it. Same split as TypeObserved above.
//
// Status says what was DONE to the body: True = nothing was dropped (and something was inspected),
// False = at least one key was dropped (named in the message), Unknown = the question has no answer
// (the prune is switched off, or nothing was inspected). Unknown is never reported as True: "0 dropped"
// from a reporter that looked at nothing is not a clean result.
const TypeUpdateBodyComplete string = "UpdateBodyComplete"

const (
	ReasonUpdateBodyComplete         string = "UpdateBodyComplete"
	ReasonUpdateBodyPruned           string = "UpdateBodyPathsPruned" // NOT "UpdateBodyPruned": that string is the EVENT reason (prune_announce.go)
	ReasonUpdateBodyPruneDisabled    string = "UpdateBodyPruneDisabled"
	ReasonUpdateBodyNothingInspected string = "UpdateBodyNothingInspected"
	// ReasonUpdateBodyFieldsUnsendable: the body was demonstrably not complete, because a top-level spec
	// field has no destination in the update request (issue 1213). Written INSTEAD of
	// ReasonUpdateBodyComplete, never alongside the pruned reason.
	ReasonUpdateBodyFieldsUnsendable string = "UpdateBodyFieldsUnsendable"
)

// UpdateBodyComplete: the prune ran, inspected `inspected` keys, and dropped none.
func UpdateBodyComplete(inspected int) metav1.Condition {
	return metav1.Condition{
		Type:               TypeUpdateBodyComplete,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonUpdateBodyComplete,
		Message:            fmt.Sprintf("0 of %d request-body paths were pruned from the last update", inspected),
	}
}

// UpdateBodyFieldsUnsendable replaces UpdateBodyComplete's True when RequestBodyAddressable has found a
// top-level spec field the update has no destination for (issue 1213). The prune counts the paths of the
// ASSEMBLED body, and a section the builder never assembled is not in it, so "0 of N pruned" reads as clean
// on a body that was missing a whole section. False, not Unknown: unlike UpdateBodyNothingInspected the
// question HAS an answer here, and it is no. The fields are named so a reader of this condition alone is
// not sent hunting; the message points at the sibling for the cause.
func UpdateBodyFieldsUnsendable(fields []string, inspected int) metav1.Condition {
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		quoted = append(quoted, fmt.Sprintf("%q", f))
	}
	listed := strings.Join(quoted, ", ")
	if len(quoted) > MaxUnsendableFieldsListed {
		listed = fmt.Sprintf("%s, +%d more", strings.Join(quoted[:MaxUnsendableFieldsListed], ", "), len(quoted)-MaxUnsendableFieldsListed)
	}
	return metav1.Condition{
		Type:               TypeUpdateBodyComplete,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonUpdateBodyFieldsUnsendable,
		Message: fmt.Sprintf("the last update body is not complete: %d top-level spec field(s) have no destination in the update request and were not sent: %s. "+
			"The %d paths that were assembled and inspected had none pruned, which says nothing about these fields. See the %s condition",
			len(fields), listed, inspected, TypeRequestBodyAddressable),
	}
}

// MaxPrunedPathsListed caps how many removed paths the UpdateBodyComplete message names (issue 1160).
//
// A CAP IS A CORRECTNESS REQUIREMENT HERE, NOT TIDINESS. metav1.Condition.Message is declared
// +kubebuilder:validation:MaxLength=32768 (k8s.io/apimachinery types.go, the version this module compiles
// against), and over that bound the apiserver REJECTS the condition, so the whole status update fails and
// takes every other condition in the same write with it. The removed list is per array ELEMENT, bounded
// only by paths x elements, and these schemas mostly set no maxItems. A fixed COUNT, rather than a byte
// budget, is deliberate: a byte budget prints a different number of rows for one defect depending on the
// length of the field names. The true total is always stated in front of the list.
const MaxPrunedPathsListed = 20

// UpdateBodyPruned: the prune dropped `removed` of `inspected` paths. The paths are named: a count alone is
// not actionable. At most MaxPrunedPathsListed are listed, then `+N more` where N is the total minus those
// listed; the count in front is always the true total. `emptied` lists parents sent as {} because every key
// under them was dropped; those are normalised paths, bounded by the schema and not by array length.
func UpdateBodyPruned(removed []string, emptied []string, inspected int) metav1.Condition {
	listed := strings.Join(removed, ", ")
	if len(removed) > MaxPrunedPathsListed {
		listed = fmt.Sprintf("%s, +%d more", strings.Join(removed[:MaxPrunedPathsListed], ", "), len(removed)-MaxPrunedPathsListed)
	}
	msg := fmt.Sprintf("%d of %d request-body paths were pruned from the last update because the update "+
		"schema does not list them: %s", len(removed), inspected, listed)
	if len(emptied) > 0 {
		msg += fmt.Sprintf(". Sent as {} because every key under them was pruned: %s", strings.Join(emptied, ", "))
	}
	msg += ". They were not sent. That is intended if the omission is deliberate (for example a field the vendor masks on read). " +
		"If they must be sent, give each an explicit inBody fieldMapping, list it in the update schema, " +
		"or set spec.resource.pruneUpdateBody=false if the vendor accepts keys its document does not list"
	return metav1.Condition{
		Type:               TypeUpdateBodyComplete,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonUpdateBodyPruned,
		Message:            msg,
	}
}

// UpdateBodyPruneDisabled: the kind opted out, so the whole assembled body was sent and nothing was checked.
func UpdateBodyPruneDisabled() metav1.Condition {
	return metav1.Condition{
		Type:               TypeUpdateBodyComplete,
		Status:             metav1.ConditionUnknown,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonUpdateBodyPruneDisabled,
		Message:            "the update-body prune is OFF (spec.resource.pruneUpdateBody=false): the whole assembled body was sent and no path was checked against the update schema",
	}
}

// UpdateBodyNothingInspected: the prune ran but examined no path (an empty body, or a request-body schema
// that enumerates nothing). 0 pruned of 0 inspected is not a clean result.
func UpdateBodyNothingInspected() metav1.Condition {
	return metav1.Condition{
		Type:               TypeUpdateBodyComplete,
		Status:             metav1.ConditionUnknown,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonUpdateBodyNothingInspected,
		Message:            "0 of 0 request-body paths were inspected by the update-body prune, so nothing can be said about whether the body was complete",
	}
}

// TypeRequestBodyAddressable reports whether every top-level spec field the CR sets has a destination in the
// UPDATE request (issue 1213). It is False when one has none: the field is served on the CR and never sent.
//
// IT IS A TYPE OF ITS OWN AND NEVER Ready, for the reason TypeUpdateBodyComplete documents and which applies
// identically: a Ready=False with a reason composition-dynamic-controller's krateoEval does not map is read
// as "converging" and pins the parent composition at Creating for as long as the state lasts. This state is
// STEADY -- it holds until the vendor document changes -- so that would be indefinite, on a resource that is
// not unhealthy. krateoEval reads only a child's Ready condition, so a dedicated type does not reach it.
//
// THE TWO TYPES STAY SEPARATE and UpdateBodyComplete is not given this reason, because they have different
// lifetimes: the pruned list changes per request, while "this field can never be sent" holds until the
// document changes. One type would stop a consumer telling which half just flipped.
//
// BUT THEY ARE NO LONGER INDEPENDENT, in one direction only. The prune counts the paths of the ASSEMBLED
// body, so a section the builder never assembled counts as zero pruned, and UpdateBodyComplete read True on
// a body that was missing a whole section (measured by a consumer, issue 1213). UpdateBodyComplete is
// therefore not allowed to read True while this condition is set on the same resource: the announcer hands
// the sendability result to the prune decision (pruneConditionFor) and it emits
// ReasonUpdateBodyFieldsUnsendable instead. This condition does not read UpdateBodyComplete back, so
// suppressing one report can never suppress the other.
//
// WRITTEN ONLY WHEN THERE IS SOMETHING TO SAY. A clean update writes no condition; a False one is removed
// when a later update finds nothing unsendable. A field whose schema DOES declare the top-level object is not
// this state even if a leaf inside it is dropped: that is the prune's, and UpdateBodyComplete reports it.
const TypeRequestBodyAddressable string = "RequestBodyAddressable"

// ReasonSpecFieldNotSendable is the one reason of TypeRequestBodyAddressable.
const ReasonSpecFieldNotSendable string = "SpecFieldNotSendable"

// MaxUnsendableFieldsListed caps the names in the message for the same reason as MaxPrunedPathsListed: the
// apiserver rejects a condition message over 32768 bytes and takes the whole status write with it. The count
// in front is always the true total.
const MaxUnsendableFieldsListed = 20

// SpecFieldNotSendable names the top-level spec fields the update has no destination for, with N of M.
func SpecFieldNotSendable(fields []string, inspected int) metav1.Condition {
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		quoted = append(quoted, fmt.Sprintf("%q", f))
	}
	listed := strings.Join(quoted, ", ")
	if len(quoted) > MaxUnsendableFieldsListed {
		listed = fmt.Sprintf("%s, +%d more", strings.Join(quoted[:MaxUnsendableFieldsListed], ", "), len(quoted)-MaxUnsendableFieldsListed)
	}
	return metav1.Condition{
		Type:               TypeRequestBodyAddressable,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonSpecFieldNotSendable,
		Message: fmt.Sprintf("%d of %d top-level spec fields cannot be sent by the update verb: %s. "+
			"Each is in no destination of the update request (not a path, query, header or cookie "+
			"parameter, not in the update request body schema, and no fieldMapping reads it), so it is "+
			"never assembled and never pruned. Declared state cannot be reached. To send it, list it in "+
			"the update schema or give it an explicit inBody fieldMapping; leave it if the vendor does not "+
			"accept it on update", len(fields), inspected, listed),
	}
}
