package restclient

import (
	"errors"
	"fmt"
	"net/url"
)

// StripURL renders err without the request URL, by unwrapping a *url.Error to its Op and its underlying
// cause. A value that neither is nor wraps a *url.Error passes through unchanged.
//
// WHY IT EXISTS (issue 543). http.Client.Do wraps every transport failure -- a reset, a timeout, a DNS
// failure, a refused connection -- in a *url.Error whose Error() embeds THE FULL REQUEST URL, path and
// query included. A transport failure has no status code, so it never becomes a StatusError and never
// passes through the provenance split that keeps vendor response text out of our own error text (#433).
// It arrives at a caller as a bare *url.Error.
//
// The audit library's own contract on Event.Message states the consequence directly:
//
//	Never put a credential in any field. In particular Message must not echo an upstream response
//	body, and ServerAddress names an endpoint by host[:port] only: a path, query or userinfo can
//	carry a secret. Emit enforces the latter by reducing ServerAddress to host[:port], so passing
//	the request URL is safe, but that is defence in depth, not permission to put a secret in any
//	other field.
//
// Emit reduces ServerAddress centrally and leaves Message alone, because Message is free text and cannot
// be reduced generically. So a caller that renders a *url.Error into Message writes into one field exactly
// the path and query the library strips out of the field beside it -- in a record retained for 730 days.
// The reduction and the leak travel in the same event.
//
// WHAT IT KEEPS, and why that is contract-safe: the Op ("Post", "Get") and the underlying cause. A
// transport cause names addresses -- "read tcp ...->203.0.113.7:443: connection reset by peer" -- which is
// host[:port] granularity, which is what the contract permits for ServerAddress. No path, no query, no
// userinfo.
//
// WHY STRUCTURAL RATHER THAN A PATTERN OVER THE RENDERED TEXT: errors.As finds the *url.Error wherever it
// sits in the chain, and the URL is then dropped by construction rather than by being recognised. A pattern
// would have to decide what looks like a URL, and a miss is a silent leak that no test of ordinary inputs
// would surface.
//
// A nested *url.Error's OUTER wrapper text is discarded along with the URL. That loses context deliberately:
// a wrapper may itself have interpolated the URL it was handed, so keeping its text would reinstate what
// this removes.
// A SECOND, IDENTICAL COPY lives in internal/tools/snowplow as the unexported stripURL, which predates
// this one and keeps that package's dependency set small. Change both or neither.
func StripURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}
