//go:build unit

package restResources

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/text"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

// Issues 967, 1001, 1002. EVERY ASSERTION HERE IS ON A LENGTH OR ON THE DELIVERED MESSAGE, never on the
// presence of wording: the older wording tests pass at any length, which is how this shipped twice.

// warnCapture records Warn calls; every other level is a no-op.
type warnCapture struct {
	logging.Logger
	mu    *sync.Mutex
	warns *[]warnLine
}

type warnLine struct {
	msg string
	kv  map[string]any
}

func newWarnCapture() warnCapture {
	return warnCapture{Logger: logging.NewNopLogger(), mu: &sync.Mutex{}, warns: &[]warnLine{}}
}

func (w warnCapture) Warn(msg string, kv ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[fmt.Sprint(kv[i])] = kv[i+1]
	}
	*w.warns = append(*w.warns, warnLine{msg, m})
}

func (w warnCapture) all() []warnLine {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]warnLine(nil), *w.warns...)
}

// clampedHandler wires the recorder the way production does: through handler.SetEventRecorder. A test that
// built a clampingRecorder by hand would pass with the wiring removed.
func clampedHandler(t *testing.T) (*handler, *recordingEvents, warnCapture) {
	t.Helper()
	mg := driftMG(1, nil)
	h, _ := driftHandler(t, mg)
	evs := &recordingEvents{}
	wl := newWarnCapture()
	h.logger = wl
	h.SetEventRecorder(evs)
	return h, evs, wl
}

func longNote(n int) string { return strings.Repeat("x", n) }

func TestAnOverLongNoteIsStillDeliveredClampedAndTheFullTextIsLogged(t *testing.T) {
	h, evs, wl := clampedHandler(t)
	mg := driftMG(1, nil)
	full := longNote(5000)

	h.eventRecorder.Event(mg, event.Warning("AnyReason", "Observe", fmt.Errorf("%s", full)))

	got := evs.all()
	require.Len(t, got, 1, "the event was dropped instead of clamped")
	assert.LessOrEqual(t, len(got[0].Message), eventNoteLimit, "the apiserver refuses a note over 1024 bytes")
	assert.True(t, strings.HasPrefix(got[0].Message, longNote(900)), "the head of the message must be kept")
	// The marker is byte-identical to unstructured-runtime's: U+2026 (e2 80 a6), not three dots.
	assert.Contains(t, got[0].Message, "\xe2\x80\xa6 [truncated ")
	assert.NotContains(t, got[0].Message, "... [truncated")
	assert.Regexp(t, `\[truncated \d+ bytes\]$`, got[0].Message)

	warns := wl.all()
	require.Len(t, warns, 1, "the truncation must be logged exactly once")
	assert.Equal(t, full, warns[0].kv["note"], "the log line must carry the FULL untruncated text")
	assert.Equal(t, 5000, warns[0].kv["originalBytes"])
	assert.Equal(t, "AnyReason", warns[0].kv["reason"])
}

func TestTheDeclaredCutCountMatchesWhatWasCut(t *testing.T) {
	full := longNote(3000)
	got, cut := clampEventNote(full)
	require.True(t, cut)
	var n int
	_, err := fmt.Sscanf(got[strings.Index(got, "[truncated"):], "[truncated %d bytes]", &n)
	require.NoError(t, err)
	kept := strings.Index(got, " \xe2\x80\xa6 [truncated")
	assert.Equal(t, len(full), kept+n, "the marker must say how many bytes were removed")
}

func TestANoteThatFitsIsDeliveredByteIdentical(t *testing.T) {
	for _, n := range []int{0, 1, 500, eventNoteLimit - 1, eventNoteLimit} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			h, evs, wl := clampedHandler(t)
			msg := longNote(n)
			h.eventRecorder.Event(driftMG(1, nil), event.Normal("R", "A", msg))
			require.Len(t, evs.all(), 1)
			assert.Equal(t, msg, evs.all()[0].Message, "a message that fits must not be altered")
			assert.Empty(t, wl.all(), "nothing was truncated, so nothing may be logged")
		})
	}
	t.Run("multibyte message that fits", func(t *testing.T) {
		h, evs, _ := clampedHandler(t)
		msg := strings.Repeat("世", eventNoteLimit/3) // 1023 bytes
		h.eventRecorder.Event(driftMG(1, nil), event.Normal("R", "A", msg))
		assert.Equal(t, msg, evs.all()[0].Message)
	})
}

func TestAMultiByteCharacterAtTheCutIsNotSplit(t *testing.T) {
	// Sweep the prefix length so that, across the sweep, the cut point lands on each byte of a 3-byte and
	// of a 2-byte character. A cut with no rune-boundary care fails on at least one of them.
	for _, glyph := range []string{"世", "é", "…"} {
		for pad := 0; pad < 6; pad++ {
			t.Run(fmt.Sprintf("%s/pad%d", glyph, pad), func(t *testing.T) {
				h, evs, _ := clampedHandler(t)
				full := strings.Repeat("a", 950+pad) + strings.Repeat(glyph, 300)
				require.True(t, utf8.ValidString(full), "fixture")
				h.eventRecorder.Event(driftMG(1, nil), event.Warning("R", "A", fmt.Errorf("%s", full)))
				msg := evs.all()[0].Message
				assert.True(t, utf8.ValidString(msg), "the clamp split a multi-byte character: %q", msg[len(msg)-60:])
				assert.LessOrEqual(t, len(msg), eventNoteLimit)
				require.Contains(t, msg, " \xe2\x80\xa6 [truncated", "an over-long note must carry the marker")
				head := msg[:strings.Index(msg, " \xe2\x80\xa6 [truncated")]
				assert.True(t, strings.HasPrefix(full, head), "the kept head must be a prefix of the original")
			})
		}
	}
}

func TestTheWrapperIsNotStackedTwice(t *testing.T) {
	h, evs, wl := clampedHandler(t)
	h.SetEventRecorder(h.eventRecorder) // re-wiring must not double-clamp or double-log
	h.eventRecorder.Event(driftMG(1, nil), event.Normal("R", "A", longNote(4000)))
	require.Len(t, evs.all(), 1)
	assert.Len(t, wl.all(), 1)
}

// ---- Layer 2 -----------------------------------------------------------------------------------------

func paths(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s.some.deeply.nested.field%03d", prefix, i)
	}
	return out
}

const pruneRemedy = "give each an explicit inBody fieldMapping or list it in the update schema."

func TestPruneNoteStaysWithinTheBudgetWithBothListsLarge(t *testing.T) {
	cases := map[string]restclient.PruneReport{
		"both large":       {Emptied: paths("webhook", 200), Removed: paths("config", 300)},
		"emptied large":    {Emptied: paths("webhook", 400), Removed: []string{"a.b"}},
		"removed large":    {Emptied: []string{"webhook"}, Removed: paths("config", 500)},
		"one huge removed": {Removed: []string{strings.Repeat("p", 4000)}},
		"one huge emptied": {Emptied: []string{strings.Repeat("p", 4000)}, Removed: []string{"a"}},
		"leaves only":      {Removed: paths("config", 300)},
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			_, msg := pruneEventMessage(r)
			assert.LessOrEqual(t, len(msg), eventMessageBudget, "the note exceeds the budget it derives")
			assert.LessOrEqual(t, len(msg), eventNoteLimit)
			assert.True(t, strings.HasSuffix(msg, pruneRemedy), "the remedy is the last thing the message says and must survive")
			assert.Contains(t, msg, fmt.Sprintf("omits %d field(s)", len(r.Removed)), "the count is never capped")
		})
	}
}

func TestPruneNoteIsNotCappedWhenItFits(t *testing.T) {
	_, msg := pruneEventMessage(restclient.PruneReport{Emptied: []string{"webhook"}, Removed: []string{"config.junk", "config.j2"}})
	assert.NotContains(t, msg, "more, see the controller log")
	assert.Contains(t, msg, "config.junk, config.j2")
}

func TestPruneNoteIsDeliveredWithoutTruncationEndToEnd(t *testing.T) {
	h, evs, wl := clampedHandler(t)
	mg := driftMG(1, nil)
	conf := &restclient.RequestConfiguration{Pruned: restclient.PruneReport{Emptied: paths("webhook", 200), Removed: paths("config", 300)}}
	require.True(t, h.announcePrune(context.Background(), mg, conf, wl))
	got := evs.all()
	require.Len(t, got, 1)
	assert.LessOrEqual(t, len(got[0].Message), eventNoteLimit)
	assert.NotContains(t, got[0].Message, "[truncated", "the budget keeps the message whole; the clamp must not have had to act")
	assert.True(t, strings.HasSuffix(got[0].Message, pruneRemedy))
}

func manyKeys(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("vendor_key_%03d", i)
	}
	return out
}

func TestUnmodelledKeysNotesStayWithinTheBudget(t *testing.T) {
	whole := []unmodelledPart{{"extra", manyKeys(150)}, {"labels", manyKeys(80)}, {"tags", manyKeys(5)}}
	replay := []unmodelledPart{{"config", manyKeys(150)}, {"secrets", manyKeys(60)}}
	cases := map[string]struct{ w, r []unmodelledPart }{
		"populated":                {whole, replay},
		"one field with 2000 keys": {[]unmodelledPart{{"extra", manyKeys(2000)}}, []unmodelledPart{{"config", manyKeys(2000)}}},
		"many fields":              {manyParts(60), manyParts(60)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := unmodelledWholeMessage(c.w)
			r := unmodelledReplayMessage(c.r)
			assert.LessOrEqual(t, len(w), eventMessageBudget, "the whole-sent note exceeds the budget it derives")
			assert.LessOrEqual(t, len(r), eventMessageBudget, "the replay note exceeds the budget it derives")
			assert.True(t, strings.HasSuffix(w, unmodelledWholeRemedy), "the whole-sent remedy must be the last words")
			assert.True(t, strings.HasSuffix(r, unmodelledReplayRemedy), "the replay remedy must be the last words")
			assert.Contains(t, w, "more, see the controller log", "a capped list must say so")
			assert.Contains(t, r, "more, see the controller log", "a capped list must say so")
		})
	}
}

func manyParts(n int) []unmodelledPart {
	out := make([]unmodelledPart, n)
	for i := range out {
		out[i] = unmodelledPart{fmt.Sprintf("field%02d", i), manyKeys(10)}
	}
	return out
}

func TestUnmodelledKeysNoteIsNotCappedWhenItFits(t *testing.T) {
	for _, msg := range []string{
		unmodelledWholeMessage([]unmodelledPart{{"config", []string{"a", "b"}}}),
		unmodelledReplayMessage([]unmodelledPart{{"config", []string{"a", "b"}}}),
	} {
		assert.NotContains(t, msg, "more, see the controller log")
		assert.Contains(t, msg, "spec.config: a, b")
	}
}

func TestUnmodelledKeysNoteIsDeliveredWithoutTruncationEndToEnd(t *testing.T) {
	h, evs, wl := clampedHandler(t)
	mg := driftMG(1, nil)
	found := map[string][]string{"extra": manyKeys(300), "labels": manyKeys(300), "config": manyKeys(300), "secrets": manyKeys(300)}
	partial := text.StringSet{"config": {}, "secrets": {}}
	require.True(t, h.reportUnmodelledKeys(context.Background(), mg, found, partial, wl))
	got := evs.all()
	require.Len(t, got, 2, "one Event per hazard class")
	for _, ev := range got {
		assert.LessOrEqual(t, len(ev.Message), eventNoteLimit)
		assert.NotContains(t, ev.Message, "[truncated")
	}
	byReason := map[string]string{}
	for _, ev := range got {
		byReason[string(ev.Reason)] = ev.Message
	}
	assert.True(t, strings.HasSuffix(byReason["UnmodelledKeysPresent"], unmodelledWholeRemedy))
	assert.True(t, strings.HasSuffix(byReason["UnmodelledKeysReplayed"], unmodelledReplayRemedy))
	assert.Empty(t, wl.all(), "the clamp must not have had to act")
}

// minListHeadroom is the least room the fixed prose of a list-bearing message may leave for its lists. It
// is a FLOOR on a measured quantity, not the budget: the budget is derived. Issue 1002's scaffolding went
// from comfortable to 922 of 1024 through ordinary prose edits with nothing reporting it; this fails the
// build on the edit that crosses the floor.
//
// The unmodelled-keys message used to be ONE message for two hazards, 918 fixed bytes with both branches
// firing and about 40 bytes per list. It is now two, each with its own prose, so the same floor applies to
// both and there is no longer a both-branches exception.
const minListHeadroom = 200

func TestFixedTextLeavesRoomForTheLists(t *testing.T) {
	cases := []struct {
		name  string
		fixed string
		floor int
	}{
		{"prune, leaves only", renderPruneMessage(false, "", 9999, ""), minListHeadroom},
		{"prune, emptied object", renderPruneMessage(true, "", 9999, ""), minListHeadroom},
		{"unmodelled, whole-sent", renderUnmodelledWhole(""), minListHeadroom},
		{"unmodelled, replayed", renderUnmodelledReplay(""), minListHeadroom},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			headroom := eventMessageBudget - len(c.fixed)
			t.Logf("fixed text %d bytes, headroom %d of %d (floor %d)", len(c.fixed), headroom, eventMessageBudget, c.floor)
			assert.GreaterOrEqual(t, headroom, c.floor,
				"the fixed prose now leaves only %d bytes for the lists; a capped list shows almost nothing", headroom)
		})
	}
}
