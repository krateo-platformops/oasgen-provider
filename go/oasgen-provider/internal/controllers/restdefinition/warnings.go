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
// or reordering what is in front of the list.
//
// Why: this Event is the ONLY channel for these warnings (Ready and Synced carry nothing about them),
// and an Event note is bounded. plumbing/kubeutil/eventrecorder has a 1024-byte limit
// (EventsAPINoteLimit, note.go): TruncateNote keeps a PREFIX of the note and appends a marker stating
// the true byte total, so what survives is the START of this message. With "N schema warning(s)" first,
// the honest total survives truncation even when the list after it does not. N is len(warnings), the
// whole slice, NOT the number of entries named after it.
//
// Two bounds exist and they are different things. maxWarningsInEvent caps how many warnings are NAMED
// and says so ("+N more"); it does not make the message fit, because one warning can be several hundred
// bytes and a few of them exceed 1024. The BYTE bound lives in plumbing's recorder, and it truncates
// rather than drops, at plumbing v1.129.0 (the pin at tag 1.9.0) and at v1.135.0 (main), whose note.go
// files are byte-identical and which both call CapNotes in eventrecorder.Create. At v1.102.0 (the pin
// at tag 1.8.7) note.go does not exist: a case-insensitive "truncat" finds 0 hits in
// kubeutil/eventrecorder there against 20 at v1.129.0, with eventrecorder.go present at both as the
// control.
//
// What that means for a reader on the older pin: the long notes arrived WHOLE. A consumer measured
// SchemaWarnings notes of 1346 to 1415 bytes arriving intact on releases pinned to v1.102.0; they were
// neither rejected nor lost. An earlier version of this comment claimed the apiserver rejected an
// oversized note and the Event was lost. That was unverified and is wrong. From 1.9.0 the same notes are
// TRUNCATED, with the marker, so the cap is a behaviour change that cuts notes that used to arrive
// whole.
//
// Why the cap looks unrequired: EventsAPINoteLimit is the note bound of the events.k8s.io/v1 API, but
// eventrecorder.go builds record.NewBroadcaster(&record.EventSinkImpl{...}), a core/v1 sink, and a
// core/v1 Event message tolerated at least 1415 bytes in that measurement. This does NOT establish the
// core/v1 ceiling, which was not measured: only that 1415 bytes passed. So the 1024-byte cap appears to
// be plumbing's own, applied to an API that does not require it. Whether plumbing's comment or its code
// is the intended one is an open question for that project, not a settled fact.
//
// The cap is applied inside the library (Create returns CapNotes(recorder, EventsAPINoteLimit)), and
// oasgen reaches it through eventrecorder.Create in restdefinition.go, so a grep of THIS repo for
// CapNotes finds only a comment and a test and cannot see it. That is why the truncation was easy to
// miss.
//
// Count-first is therefore right because the honest total should survive truncation, not because the
// alternative is a lost Event: nothing was measured to be lost.
//
// So a cap on the message is not the fix for length, and a safety pass that adds one, or reorders the
// count behind the list, removes the property that keeps the total honest.
// TestWarningEventMessageCountSurvivesTruncation pins the ordering.
func warningEventMessage(warnings []error) string {
	return fmt.Sprintf(
		"%d schema warning(s) while generating this CRD; the CRD was still generated, but a field "+
			"named here may never resolve at runtime: %s",
		len(warnings), summariseWarnings(warnings))
}
