//go:build unit || integration

package restResources

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// #1067: on a first drift the stored count is 0 (the confirmation reads it without advancing), and
// "drift check 0 of 5 stands" read as a check that ran and scored zero.
const confirmationNeedle = "this check is not counted" // a consumer fleet asserts on this; it must survive both forms

func TestDriftConfirmationProgressAtZeroDoesNotClaimACheckScoredZero(t *testing.T) {
	got := driftConfirmationProgress(0)

	assert.Equal(t, "checked after an update was issued and the difference has not converged yet; "+
		fmt.Sprintf("this check is not counted; no drift check has been counted yet (0 of %d)", maxDriftRepeats), got)
	assert.NotContains(t, got, "drift check 0 of", "SUBJECT: '0 of 5' must not read as a check that ran")
	assert.Contains(t, got, confirmationNeedle)
}

func TestDriftConfirmationProgressAboveZeroIsUnchanged(t *testing.T) {
	for n := 1; n < maxDriftRepeats; n++ {
		got := driftConfirmationProgress(n)
		assert.Equal(t, fmt.Sprintf("checked after an update was issued and the difference has not converged yet; "+
			"this check is not counted (drift check %d of %d stands)", n, maxDriftRepeats), got)
		assert.Contains(t, got, confirmationNeedle)
	}
	// CONTROL: the two forms really differ, so the zero test cannot pass against a function that ignores its input.
	assert.NotEqual(t, driftConfirmationProgress(0), driftConfirmationProgress(1))
}
