package restResources

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/runtime"
)

// THE EVENT NOTE LIMIT, ENFORCED TWICE ON PURPOSE (issues 967, 1001, 1002).
//
// The API server refuses an Event whose note is over 1024 BYTES with a 400, and the recorder does not
// retry, so the Event is lost silently: `kubectl describe` shows nothing. unstructured-runtime clamps at
// its own Controller.recordEvent, but this handler's events never go through that function: main.go gives
// the handler its own recorder and about thirty call sites say h.eventRecorder.Event(...) directly. So the
// runtime's clamp never saw any of them.
//
// THERE ARE TWO LAYERS, AND NEITHER DOES BOTH JOBS. That is a decision, not an accident of history.
//
//	Layer 1, this file: a clamp on the recorder itself. It guarantees NOTHING IS EVER REFUSED, at every
//	  call site including the ones nobody budgeted, because it sits on the only path an event can take.
//	  But it cuts the TAIL, and the messages that carry a list put their REMEDY last: prune_announce ends
//	  "give each an explicit inBody fieldMapping or list it in the update schema", remote_only_keys ends "either model the missing keys in the
//	  CR or confirm the CR is meant to own the whole field". A clamp alone would deliver an Event that
//	  is accepted and has lost exactly the actionable half.
//
//	Layer 2, prune_announce.go and remote_only_keys.go: a per-message BUDGET that caps the unbounded
//	  lists and keeps the sentence whole, remedy included. But a budget is a promise each author must
//	  keep, and nothing forces the next call site to make it.
//
// The budget is the quality guarantee and the clamp is the safety net. Removing either re-opens a
// failure the other cannot cover.
const (
	// eventNoteLimit is the apiserver's NoteLengthLimit, in BYTES (Go's len), although its error text
	// says "characters".
	eventNoteLimit = 1024

	// eventTruncationMarkerFormat ends a clamped message. IDENTICAL to unstructured-runtime's marker
	// (worker.go), including the U+2026 ellipsis (bytes e2 80 a6, not three dots), so a consumer matches
	// one pattern across both layers.
	eventTruncationMarkerFormat = " … [truncated %d bytes]"

	// eventMessageBudget is what a budgeted message aims at. It is below eventNoteLimit so that a message
	// built to the budget is never touched by the clamp: the two layers do not overlap on a healthy path.
	eventMessageBudget = 1000

	// eventListMoreFormat names what a capped list left out. The full list is always in the log line.
	eventListMoreFormat = " (+%d more, see the controller log)"
)

// clampEventNote returns msg unchanged when it fits eventNoteLimit. Otherwise it keeps the head, cut on a
// UTF-8 rune boundary, and appends the marker; the result is at most eventNoteLimit bytes.
func clampEventNote(msg string) (string, bool) {
	if len(msg) <= eventNoteLimit {
		return msg, false
	}
	keep := eventNoteLimit
	for {
		for keep > 0 && !utf8.RuneStart(msg[keep]) {
			keep--
		}
		marker := fmt.Sprintf(eventTruncationMarkerFormat, len(msg)-keep)
		if keep+len(marker) <= eventNoteLimit {
			return msg[:keep] + marker, true
		}
		// The marker's length depends on the digits of the count, so make room for it and go round
		// again. keep strictly shrinks, so this ends.
		keep = eventNoteLimit - len(marker)
	}
}

// clampingRecorder wraps the recorder every handler event goes through. It is installed in
// handler.SetEventRecorder, the single place the handler's recorder is assigned, so every
// h.eventRecorder.Event call is covered by construction.
type clampingRecorder struct {
	next event.Recorder
	log  logging.Logger
}

func newClampingRecorder(next event.Recorder, log logging.Logger) event.Recorder {
	if _, already := next.(*clampingRecorder); already {
		return next
	}
	if log == nil {
		log = logging.NewNopLogger()
	}
	return &clampingRecorder{next: next, log: log}
}

func (c *clampingRecorder) Event(obj runtime.Object, e event.Event) {
	if clamped, cut := clampEventNote(e.Message); cut {
		// Without this line the clamp destroys information: the untruncated text is only here.
		c.log.Warn("Event note exceeds the apiserver's 1024-byte limit and was truncated; the full text is in this log line",
			"object", eventObjectRef(obj), "reason", string(e.Reason), "type", string(e.Type),
			"limitBytes", eventNoteLimit, "originalBytes", len(e.Message), "note", e.Message)
		e.Message = clamped
	}
	c.next.Event(obj, e)
}

func eventObjectRef(obj runtime.Object) string {
	if obj == nil {
		return "<nil>"
	}
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	if kind == "" {
		kind = fmt.Sprintf("%T", obj)
	}
	if n, ok := obj.(interface {
		GetNamespace() string
		GetName() string
	}); ok {
		return fmt.Sprintf("%s %s/%s", kind, n.GetNamespace(), n.GetName())
	}
	return kind
}

// capList joins items with sep within room bytes. When all of them fit it returns them as they are. When
// they do not it shows the longest prefix that fits together with the " (+N more, ...)" suffix, and shows
// NONE of them if not even one fits: the cap is HARD. An earlier version showed at least one item
// whatever its length, which let a single long path push the whole message past its budget (issue 1001).
func capList(items []string, sep string, room int) string {
	full := strings.Join(items, sep)
	if len(full) <= room {
		return full
	}
	room -= len(fmt.Sprintf(eventListMoreFormat, 99999))
	var b strings.Builder
	shown := 0
	for _, it := range items {
		add := len(it)
		if shown > 0 {
			add += len(sep)
		}
		if b.Len()+add > room {
			break
		}
		if shown > 0 {
			b.WriteString(sep)
		}
		b.WriteString(it)
		shown++
	}
	return b.String() + fmt.Sprintf(eventListMoreFormat, len(items)-shown)
}

// splitRoom divides total between two lists wanting needA and needB bytes: each gets at least half, and
// whatever one does not need goes to the other. Returns A's room; B gets the rest.
func splitRoom(total, needA, needB int) int {
	if total < 0 {
		total = 0
	}
	a := total / 2
	if needB < total-a {
		a = total - needB
	}
	if needA < a {
		a = needA
	}
	return a
}
