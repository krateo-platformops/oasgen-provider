//go:build unit

package restResources

import (
	"fmt"
	"strings"
	"testing"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
)

const (
	// apiServerEventNoteLimit is the longest Event.message the API server accepts. It refuses a longer one and
	// does not retry, so the event is lost permanently (issue 967).
	apiServerEventNoteLimit = 1024

	// runtimeCreateIncompletePrefixLen is the length of the runtime's errCreateIncomplete constant, which
	// precedes this message as "<prefix>: <our error>". It is not ours and cannot be changed here. Measured
	// by json.loads of the controller's own log line, and cross-checked by assembling the constant from source
	// (428 literal characters + 33 for krateo.io/external-create-pending).
	runtimeCreateIncompletePrefixLen = 461

	// prefixSeparatorLen is the ": " the runtime puts between its text and ours.
	prefixSeparatorLen = len(": ")
)

// assembledNoMatchError builds the error exactly as Exists does, around the 404 the client synthesises on a
// single-page listing with no match.
func assembledNoMatchError() string {
	tail := &restclient.StatusError{
		StatusCode:  404,
		Inner:       fmt.Errorf("item not found after checking all %d page(s)", 1),
		Synthesised: true,
	}
	return fmt.Errorf(existenceNoMatchFormat, apiaction.FindBy, tail).Error()
}

// TestExistenceNoMatchMessageFitsEventLimit fails if the message is lengthened until the runtime's prefix plus
// ours exceeds what the API server accepts. The event would then be dropped silently (issue 967).
func TestExistenceNoMatchMessageFitsEventLimit(t *testing.T) {
	msg := assembledNoMatchError()
	total := runtimeCreateIncompletePrefixLen + prefixSeparatorLen + len(msg)
	budget := apiServerEventNoteLimit - runtimeCreateIncompletePrefixLen - prefixSeparatorLen

	if total > apiServerEventNoteLimit {
		t.Fatalf("the Event message would be %d characters (%d runtime prefix + %d separator + %d ours), over the "+
			"%d the API server accepts, so the event is dropped without retry. Our half may be at most %d; it is %d",
			total, runtimeCreateIncompletePrefixLen, prefixSeparatorLen, len(msg), apiServerEventNoteLimit, budget, len(msg))
	}
}

// TestExistenceNoMatchMessageKeepsItsMeaning guards the other direction: shortening must cut length, not the two
// statements an operator cannot get from anywhere else. It asserts on the meaning, not the sentence.
func TestExistenceNoMatchMessageKeepsItsMeaning(t *testing.T) {
	msg := assembledNoMatchError()

	for _, want := range []struct{ substr, why string }{
		{"not proof of absence", "a findby non-match does not show the resource is absent"},
		{"DUPLICATE", "the consequence of treating the non-match as absence"},
		{"synthesised", "the 404 was invented by this controller"},
		{"NOT received from the vendor", "an operator must not believe the vendor said 404"},
	} {
		if !strings.Contains(msg, want.substr) {
			t.Errorf("the message no longer conveys %q (%s): %s", want.substr, want.why, msg)
		}
	}
}
