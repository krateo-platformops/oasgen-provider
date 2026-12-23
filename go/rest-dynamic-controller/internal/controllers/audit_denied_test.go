package restResources

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusalError is shaped like the ones hostpolicy issues: a wrapped sentinel, several layers down,
// because that is how it reaches emitAudit -- through restclient's "making request: %w".
func refusalError() error {
	return fmt.Errorf("making request: %w",
		fmt.Errorf("refusing to send a credentialed request to %q: not in the operator's endpoint allowlist: %w",
			"api.arubacloud.com:443", hostpolicy.ErrEndpointNotPermitted))
}

// TestEndpointRefusalIsDeniedWithNoStatusCode is the correction observability asked for: the #379
// endpoint policy refuses before the request leaves the process, so the record must say DENIED and not
// FAILED. The two call for opposite responses -- edit the allowlist, or wait for the vendor -- and a
// consumer counting failures could not previously tell them apart.
func TestEndpointRefusalIsDeniedWithNoStatusCode(t *testing.T) {
	h, rec := newAuditTestHandler(t)

	h.emitAudit(context.Background(), auditTestCR(),
		"https://api.arubacloud.com/v1/servers/srv-1", "POST", 0, refusalError())

	got := rec.Only(t)
	attrs := attrMap(audittest.Attributes(got))

	assert.Equal(t, audit.OutcomeDenied, attrs["krateo.audit.outcome"],
		"a refusal is denied: nothing was sent and no retry can change it")

	// NOBODY ANSWERED, so there is no status to report.
	assert.NotContains(t, attrs, "http.response.status_code",
		"a denied record must carry no status code: no request reached the endpoint")

	// Denied deliberately carries no error class: it is a configuration decision, not a transport or
	// vendor error. Asserted now so a later error-class change cannot quietly attach one.
	assert.NotContains(t, attrs, "error.type",
		"denied is not an error class; the request was refused by policy")

	// No reason until audit v0.29.0's DenialReasonEndpointNotAllowed is pinned.
	assert.NotContains(t, attrs, "krateo.audit.denial_reason")

	// THE CHECK I OWED OBSERVABILITY RATHER THAN TAKING ON TRUST. The schema's docstring says
	// denial_reason "may" say why, which reads as optional -- but a reading is not a verification, and
	// if a denied controller record required a reason, every refusal would be emitting a non-conformant
	// record. This answers it the authoritative way.
	audittest.AssertConformant(t, audit.WriterController, got,
		audittest.AllowIncomplete("krateo.audit.preview"))
}

// TestAnOrdinaryFailureIsStillAFailure is the control. Without it the denied case cannot be read: a
// classifier that marked EVERY error denied would pass the test above and break the audit trail.
func TestAnOrdinaryFailureIsStillAFailure(t *testing.T) {
	h, rec := newAuditTestHandler(t)

	h.emitAudit(context.Background(), auditTestCR(),
		"https://api.arubacloud.com/v1/servers/srv-1", "POST", 500, errors.New("500 Internal Server Error"))

	attrs := attrMap(audittest.Attributes(rec.Only(t)))
	assert.Equal(t, audit.OutcomeFailure, attrs["krateo.audit.outcome"],
		"a vendor error is a failure, not a denial")
	assert.Equal(t, "500", attrs["http.response.status_code"],
		"a real answer keeps its status: only a refusal has none")
}

// TestTheClientReportsNoStatusForARefusal pins the claim the comment in emitAudit rests on: that a
// refusal arrives with no status code already, so nothing has to zero it.
//
// IT MATTERS BECAUSE OF THE REDIRECT CASE. hostpolicy also refuses through CheckRedirect, and there
// net/http hands the caller BOTH the 3xx response and the error -- so a 302 could have reached the
// record. restclient discards the response on any send error, which is what makes the status 0, and
// that is a property of restclient rather than of this package. Asserted here because emitAudit's
// comment asserts it.
func TestTheClientReportsNoStatusForARefusal(t *testing.T) {
	require.Equal(t, 0, externalStatusCode(&restclient.Response{}, refusalError()),
		"a refusal is not a *StatusError and the client returns an empty Response, so there is no status")

	// Control: the same function DOES report a status when one was really received, so the zero above is
	// a fact about refusals and not about a function that always returns zero.
	require.Equal(t, 409, externalStatusCode(&restclient.Response{}, &restclient.StatusError{StatusCode: 409}),
		"control: externalStatusCode reports a real status, so the 0 above is meaningful")
}
