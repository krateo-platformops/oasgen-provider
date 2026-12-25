//go:build unit
// +build unit

package restResources

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
)

// THE ADOPTION WORDING IS A SHARED CONTRACT, and nothing held it until this test.
//
// Two consumer sessions compare the condition message and the event word for word in their own
// suites, against a controller they install rather than import. A change here is invisible to them
// until their run goes red for a reason that is not their bug, and it cost one round of exactly that:
// the condition message was made cause-neutral and the event and the log were left saying
// "pre-upgrade", which is wrong whenever adoption was caused by a lost key instead of an upgrade.
//
// So the literals are pinned, and a change to one is a change to this test -- which is the signal to
// tell the consumers before they measure, not after.
func TestTheAdoptionWordingIsPinned(t *testing.T) {
	const wantCondition = "The recorded digest could not be compared with this controller's current " +
		"one, so the current values were adopted as the baseline without being compared. Changes from " +
		"now on are compared."
	const wantEvent = "Adopted a resolver digest that could not be compared with this controller's current one."

	require.Equal(t, wantCondition, customcondition.ResolverDigestAdoptedWithoutComparison().Message,
		"the adoption condition's message is compared word for word by consumers that install this controller")

	src, err := os.ReadFile("restResources.go")
	require.NoError(t, err, "the event literal is read from source; a read failure must fail, not pass vacuously")
	body := string(src)

	// POSITIVE CONTROL: the file really is the one that emits the event, so a wrong path cannot
	// make the assertions below pass by finding nothing.
	require.Contains(t, body, "reasonAdoptedWithoutComparison", "control: wrong file, or the event was moved")

	require.Contains(t, body, wantEvent, "the adoption event is compared word for word by consumers")

	// NEITHER MAY CLAIM AN UPGRADE. Adoption has two causes and only one of them is an upgrade;
	// after a key is lost there was no upgrade, and that wording sends a reader hunting for one.
	for _, s := range []string{
		customcondition.ResolverDigestAdoptedWithoutComparison().Message,
		wantEvent,
	} {
		require.NotContains(t, strings.ToLower(s), "pre-upgrade",
			"adoption is also caused by a lost key, when no upgrade happened at all")
		require.NotContains(t, strings.ToLower(s), "upgrade",
			"same reason: the text must name what happened, not one of its two causes")
	}
}
