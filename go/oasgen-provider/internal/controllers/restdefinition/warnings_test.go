package restdefinition

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func errs(n int) []error {
	out := make([]error, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, fmt.Errorf("warning number %d", i))
	}
	return out
}

// The reachability fix is only worth anything if the event message is readable, so these pin the two
// ways a summary normally goes wrong: unbounded length, and truncation that does not admit itself.
func TestSummariseWarningsNamesTheFirstFewAndCountsTheRest(t *testing.T) {
	got := summariseWarnings(errs(7))

	assert.Contains(t, got, "warning number 0")
	assert.Contains(t, got, "warning number 2")
	assert.NotContains(t, got, "warning number 3", "only the first few are named in full")
	assert.Contains(t, got, "+4 more",
		"silent truncation would have someone fix three problems and conclude they were done")
	assert.Contains(t, got, "see the controller log", "and it must say where the rest are")
}

func TestSummariseWarningsDoesNotTruncateWhenItNeedNot(t *testing.T) {
	got := summariseWarnings(errs(maxWarningsInEvent))

	assert.Contains(t, got, fmt.Sprintf("warning number %d", maxWarningsInEvent-1))
	assert.NotContains(t, got, "more", "nothing was omitted, so the message must not claim it was")
}

func TestSummariseWarningsHandlesEmptyAndNil(t *testing.T) {
	assert.Equal(t, "", summariseWarnings(nil))
	assert.Equal(t, "", summariseWarnings([]error{}))

	// A nil entry must not render as "%!s(<nil>)" in an operator-facing message.
	got := summariseWarnings([]error{nil, errors.New("real one")})
	assert.NotContains(t, got, "nil")
	assert.Contains(t, got, "real one")
}

// The whole point of #151: the message has to tell an operator what the warning MEANS for them, not
// merely that one occurred. A resource whose identifier never resolves reports Ready and then never
// converges, so "the CRD was still generated, but a field named here may never resolve" is the part
// that sends someone to look.
func TestTheEventMessageExplainsTheConsequenceNotJustTheCount(t *testing.T) {
	// The function the controller actually calls -- not a copy of its format string, which would keep
	// passing after someone changed the real message.
	msg := warningEventMessage(errs(2))

	assert.Contains(t, msg, "2 schema warning(s)")
	assert.Contains(t, msg, "may never resolve at runtime",
		"the consequence is what sends an operator to look; a bare count does not")
	assert.Contains(t, msg, "the CRD was still generated",
		"and it must say the resource is not broken, or this reads as a failure it is not")
	assert.True(t, strings.Contains(msg, "warning number 0"), "and it names them")
}

// The count comes FIRST so that it survives the recorder's byte cap. See the comment on
// warningEventMessage. The warnings are long on purpose: a few of ~500 bytes overflow 1024, so the
// recorder really does cut, and the question is what is left of the front of the message.
func TestWarningEventMessageCountSurvivesTruncation(t *testing.T) {
	const total = 40
	long := make([]error, 0, total)
	for i := 0; i < total; i++ {
		long = append(long, fmt.Errorf("warning %d: %s", i, strings.Repeat("x", 500)))
	}

	msg := warningEventMessage(long)
	require.Greater(t, len(msg), eventrecorder.EventsAPINoteLimit,
		"setup control: the message must overflow the cap, or the truncation below proves nothing")

	// The count is the first thing in the message, and it is the whole total, not the number named.
	prefix := fmt.Sprintf("%d schema warning(s)", total)
	assert.True(t, strings.HasPrefix(msg, prefix), msg[:60])

	// And it is what is left after the same truncation the real recorder applies.
	cut := eventrecorder.TruncateNote(msg, eventrecorder.EventsAPINoteLimit)
	assert.LessOrEqual(t, len(cut), eventrecorder.EventsAPINoteLimit)
	assert.NotEqual(t, msg, cut, "setup control: truncation must actually have happened")
	assert.True(t, strings.HasPrefix(cut, prefix),
		"the honest total must survive truncation even when the list does not")
	assert.NotContains(t, cut, "see the controller log",
		"the end of the message is what truncation drops; the count must not depend on it")
}

// Issue 1258: the Warning Event is a separate channel from status.schemaWarnings and must name the field
// too. This goes through warningEventMessage, the function the controller calls, and so summariseWarnings.
func TestTheEventMessageCarriesTheFieldPath(t *testing.T) {
	inner := errors.New(`spec fields "x" are not sendable`)
	msg := warningEventMessage([]error{
		oas2jsonschema.WithCodeAt(oas2jsonschema.CodeSpecFieldNotSendableByUpdate, "spec.resource.verbsDescription[2]", inner),
		oas2jsonschema.WithCode(oas2jsonschema.CodeSpecFieldNotSendableByUpdate, inner),
	})
	assert.Contains(t, msg, `[SpecFieldNotSendableByUpdate] at spec.resource.verbsDescription[2]: spec fields "x" are not sendable`)
	assert.Contains(t, msg, `[SpecFieldNotSendableByUpdate] spec fields "x" are not sendable`,
		"a warning with no path renders as before")
}
