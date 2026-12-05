//go:build unit || integration

package condition

import (
	"strings"
	"testing"
)

const refusalDetail = "endpoint host not permitted by policy"

// A refused create must say that nothing retries it and that the resource must be recreated; the Reason
// is a cross-repo vocabulary and must not move.
func TestCreateFailedSaysItWillNotClearAndToRecreate(t *testing.T) {
	c := CreateFailed(refusalDetail)
	if c.Reason != "CreateFailed" {
		t.Fatalf("Reason changed: %q", c.Reason)
	}
	want := "the create request will not be retried because it cannot succeed as declared: " + refusalDetail +
		". THIS WILL NOT CLEAR ON ITS OWN. Correct the endpoint allowlist and restart the controller, then DELETE AND RECREATE this resource."
	if c.Message != want {
		t.Fatalf("message:\n got %q\nwant %q", c.Message, want)
	}
}

// An update refusal does not imply nothing exists, so it must NOT tell the operator to recreate.
func TestUpdateFailedDoesNotTellTheOperatorToRecreate(t *testing.T) {
	c := UpdateFailed(refusalDetail)
	if c.Reason != "UpdateFailed" {
		t.Fatalf("Reason changed: %q", c.Reason)
	}
	want := "the update request will not be retried because it cannot succeed as declared: " + refusalDetail +
		". THIS WILL NOT CLEAR ON ITS OWN. Correct the endpoint allowlist and restart the controller; the external resource exists and need not be recreated."
	if c.Message != want {
		t.Fatalf("message:\n got %q\nwant %q", c.Message, want)
	}
	if strings.Contains(c.Message, "DELETE AND RECREATE") {
		t.Fatalf("update wording must not advise recreation: %q", c.Message)
	}
}

func TestPermanentVerbFailureWithoutDetailAndTrailingPeriod(t *testing.T) {
	if m := CreateFailed("").Message; !strings.Contains(m, "as declared. THIS WILL NOT CLEAR ON ITS OWN.") {
		t.Fatalf("empty detail: %q", m)
	}
	if m := CreateFailed("x.").Message; strings.Contains(m, "..") {
		t.Fatalf("doubled period: %q", m)
	}
}
