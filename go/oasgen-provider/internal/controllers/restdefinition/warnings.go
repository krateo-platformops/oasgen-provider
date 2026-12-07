package restdefinition

import (
	"fmt"
	"strings"
)

// maxWarningsInEvent bounds how many warnings are named in the aggregated event.
//
// A Kubernetes event message is not an unbounded field, and a document with many unresolvable fields
// would otherwise produce one enormous unreadable line. Three is enough to recognise the problem and
// decide whether to go and read the log, which is where the full list is.
const maxWarningsInEvent = 3

// summariseWarnings renders warnings for an event message: the first few in full, then a count.
//
// "+N more" rather than silent truncation. A truncated list that does not say it was truncated is the
// kind of thing that has someone fix three problems and conclude they are done.
func summariseWarnings(warnings []error) string {
	if len(warnings) == 0 {
		return ""
	}

	shown := warnings
	if len(shown) > maxWarningsInEvent {
		shown = shown[:maxWarningsInEvent]
	}

	parts := make([]string, 0, len(shown))
	for _, w := range shown {
		if w == nil {
			continue
		}
		parts = append(parts, w.Error())
	}

	out := strings.Join(parts, "; ")
	if remaining := len(warnings) - len(shown); remaining > 0 {
		out += fmt.Sprintf(" (+%d more, see the controller log)", remaining)
	}
	return out
}

// warningEventMessage is the operator-facing text for the aggregated schema-warning event.
//
// Built here rather than inline at the Eventf call so a test asserts against the SAME string the
// controller emits. A test that rebuilds the format string itself proves only that the test's copy is
// what the test expects, and keeps passing after someone changes the real one.
//
// It states the CONSEQUENCE, not just the count. The failure these warnings exist to catch is silent --
// the RestDefinition reports Ready, findby never matches, nothing errors -- so a message saying only
// "2 warnings occurred" gives an operator no reason to act. "a field named here may never resolve at
// runtime" is the part that sends someone to look.
//
// THE COUNT MUST STAY FIRST. Do not move it after the list, and do not "fix" a long message by trimming
// or reordering what is in front of the list. Today this rule is CONTINGENCY, not active protection: it
// costs nothing and protects nothing on the current code path (see "Which recorder" below). It becomes
// load-bearing only if these Events are ever moved to the capped recorder. Do not delete it as dead, and
// do not trust it as protection that is operating now.
//
// Which recorder carries this Event. oasgen holds TWO, and they are different:
//
//	restdefinition.go:92   recorder := mgr.GetEventRecorderFor(name)
//	                       legacy k8s.io/client-go/tools/record (core/v1). UNCAPPED.
//	restdefinition.go:100  apiRecorder, err := eventrecorder.Create(...)
//	                       events.k8s.io/v1, plumbing's recorder. CAPPED from plumbing v1.129.0.
//	restdefinition.go:134  reconciler.WithRecorder(event.NewAPIRecorder(apiRecorder))
//	                       apiRecorder backs ONLY the reconciler.
//	restdefinition.go:1541 e.rec.Eventf(cr, corev1.EventTypeWarning, "SchemaWarnings", ...)
//	                       e.rec is the LEGACY recorder, so SchemaWarnings never pass through the cap.
//
// So the cap does not apply to this path at ANY pin. A consumer measured SchemaWarnings notes of 1346 to
// 1415 bytes arriving intact; that is explained by this path never having had a cap, NOT by the plumbing
// version. No core/v1 message size ceiling was measured, so none is stated here: only that notes of that
// size were observed arriving intact on this path.
//
// Context about plumbing's recorder (NOT an explanation of SchemaWarnings behaviour). plumbing's
// kubeutil/eventrecorder imports `record "k8s.io/client-go/tools/events"` (eventrecorder.go:12 at
// v1.102.0, :13 at v1.129.0 and v1.135.0). That is an ALIAS: its record.NewBroadcaster with an
// EventSinkImpl over clientset.EventsV1() is an events.k8s.io/v1 broadcaster, and its 1024-byte cap
// (EventsAPINoteLimit, note.go) is the correct bound for that API. TruncateNote keeps a PREFIX of the
// note and appends a marker stating the true byte total. The cap arrived at v1.129.0 (the pin at tag
// 1.9.0) and is unchanged at v1.135.0 (main), whose note.go files are byte-identical; at v1.102.0 (the
// pin at tag 1.8.7) note.go does not exist. It is applied inside the library (Create returns
// CapNotes(recorder, EventsAPINoteLimit)), so a grep of THIS repo for CapNotes finds only a comment and
// a test.
//
// If SchemaWarnings moves to apiRecorder, the cap applies and a message over 1024 bytes is truncated to
// its prefix. Then the START of this message is what survives, so with "N schema warning(s)" first the
// honest total survives even when the list after it does not. N is len(warnings), the whole slice, NOT
// the number of entries named after it. maxWarningsInEvent caps how many warnings are NAMED and says so
// ("+N more"); it does not make the message fit, because one warning can be several hundred bytes.
// A cap on the message is not the fix for length, and a pass that adds one, or reorders the count behind
// the list, removes the property that would keep the total honest.
// TestWarningEventMessageCountSurvivesTruncation pins the ordering.
//
// Why this comment was wrong twice. It first said an oversized note was rejected and the Event lost
// (unmeasured), then that plumbing's recorder was a core/v1 sink (also wrong). The mechanism turned on an
// import ALIAS, which neither a grep for the package name nor a reading of the call site reveals. The
// import block of eventrecorder.go is the only place that fact lives; open it before restating it.
func warningEventMessage(warnings []error) string {
	return fmt.Sprintf(
		"%d schema warning(s) while generating this CRD; the CRD was still generated, but a field "+
			"named here may never resolve at runtime: %s",
		len(warnings), summariseWarnings(warnings))
}
