package restResources

import (
	"strings"
	"testing"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
)

// The two reasons of a collecting walk are spelled in THREE places: the walk stamps one on its error, the
// condition package owns the vocabulary a consumer greps, and this package maps one to the other. They are
// separate constants because the client package must not import the controllers package.
//
// A drift between them is invisible to every other check: the code compiles, the walk still refuses, the
// condition is still written -- only with a reason nobody is watching for. A generic consumer keys on the
// STRING, so a silent rename is a broken contract that passes CI.
func TestCollectingWalkReasonsMatchConditionVocabulary(t *testing.T) {
	pairs := []struct {
		name   string
		client string
		cond   string
	}{
		{"IncompleteAtMaxPages", restclient.ReasonPaginationIncompleteAtMaxPages, customcondition.ReasonPaginationIncompleteAtMaxPages},
		{"PageUnreadable", restclient.ReasonPaginationPageUnreadable, customcondition.ReasonPaginationPageUnreadable},
	}
	for _, p := range pairs {
		if p.client != p.cond {
			t.Errorf("%s: the walk stamps %q and the condition vocabulary says %q; a consumer greps the condition and would never see the walk's",
				p.name, p.client, p.cond)
		}
		if p.client == "" {
			t.Errorf("%s: empty reason", p.name)
		}
	}

	// The literal spellings, asserted rather than compared to each other: two constants that drifted
	// TOGETHER would satisfy the check above and still break every consumer watching the published string.
	if got := restclient.ReasonPaginationIncompleteAtMaxPages; got != "PaginationIncompleteAtMaxPages" {
		t.Errorf("published reason = %q, want PaginationIncompleteAtMaxPages (issue 1379)", got)
	}
	if got := restclient.ReasonPaginationPageUnreadable; got != "PaginationPageUnreadable" {
		t.Errorf("published reason = %q, want PaginationPageUnreadable (issue 1379)", got)
	}
}

// The condition constructors must carry the reason they are named for. Setting the wrong one is a one-word
// mistake that no other test would catch: the condition is still False, still has a message, and still
// looks right in kubectl.
func TestCollectingWalkConditionsCarryTheirReason(t *testing.T) {
	if c := customcondition.PaginationIncompleteAtMaxPages("detail"); c.Reason != customcondition.ReasonPaginationIncompleteAtMaxPages {
		t.Errorf("PaginationIncompleteAtMaxPages sets reason %q", c.Reason)
	}
	if c := customcondition.PaginationPageUnreadable("detail"); c.Reason != customcondition.ReasonPaginationPageUnreadable {
		t.Errorf("PaginationPageUnreadable sets reason %q", c.Reason)
	}

	// Both say the previous list is kept: that is the operator-facing promise this feature makes, and a
	// message that drops it leaves an operator unsure whether a short list was published.
	for name, c := range map[string]string{
		"IncompleteAtMaxPages": customcondition.PaginationIncompleteAtMaxPages("").Message,
		"PageUnreadable":       customcondition.PaginationPageUnreadable("").Message,
	} {
		if !strings.Contains(c, "previous list is kept") {
			t.Errorf("%s message does not say the previous list is kept: %q", name, c)
		}
	}
}
