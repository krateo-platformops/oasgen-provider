package restclient

import (
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The URL a transport failure carries, with a secret in every position the audit contract names:
// userinfo, a path segment and a query value.
const leakyURL = "https://user:s3cr3t@api.example.com:8443/v1/servers/tok_abc123?key=sensitive"

func TestStripURLDropsEveryPositionThatCanCarryASecret(t *testing.T) {
	// Exactly the shape http.Client.Do returns: Op, the full URL, and the transport cause.
	err := &url.Error{
		Op:  "Post",
		URL: leakyURL,
		Err: errors.New("read tcp 10.0.0.2:51000->203.0.113.7:443: read: connection reset by peer"),
	}

	// The control that gives the assertions below their meaning: unstripped, the URL IS in the text.
	require.Contains(t, err.Error(), "tok_abc123",
		"control: a *url.Error must render the URL, or this test proves nothing")

	got := StripURL(err).Error()

	assert.NotContains(t, got, "s3cr3t", "userinfo")
	assert.NotContains(t, got, "tok_abc123", "path segment")
	assert.NotContains(t, got, "sensitive", "query value")
	assert.NotContains(t, got, "api.example.com:8443/v1", "the path must not survive on the host")

	// The diagnosis must survive, or the strip costs more than it saves. host:port granularity is what
	// the audit contract permits for ServerAddress, so the transport cause may keep its addresses.
	assert.Contains(t, got, "Post", "the operation must survive")
	assert.Contains(t, got, "connection reset by peer", "the cause must survive")
	assert.Contains(t, got, "203.0.113.7:443", "host:port granularity is contract-safe and useful")
}

func TestStripURLFindsANestedURLError(t *testing.T) {
	inner := &url.Error{Op: "Get", URL: leakyURL, Err: errors.New("i/o timeout")}
	wrapped := fmt.Errorf("observing external state: %w", inner)

	got := StripURL(wrapped).Error()

	assert.NotContains(t, got, "tok_abc123", "errors.As must reach a wrapped *url.Error")
	assert.Contains(t, got, "i/o timeout")
	// Documented trade: the wrapper's own text goes with the URL, because a wrapper may have
	// interpolated the URL it was handed.
	assert.NotContains(t, got, "observing external state")
}

// The negative controls: values StripURL must not touch. Without these a function that returned a
// constant would pass the assertions above.
func TestStripURLLeavesEveryOtherErrorAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"a plain error", errors.New("unexpected status: 422: vendor rejected the request")},
		{"a wrapped plain error", fmt.Errorf("creating: %w", errors.New("boom"))},
		{"a StatusError", &StatusError{StatusCode: 422, Inner: errors.New("refused")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.err.Error(), StripURL(tc.err).Error(),
				"a non-url.Error must pass through byte-identical")
		})
	}
}

func TestStripURLHandlesAURLErrorWithNoCause(t *testing.T) {
	// ue.Err == nil: the guard must not dereference it, and with no cause to render there is nothing
	// better to return than the original.
	err := &url.Error{Op: "Post", URL: leakyURL}
	assert.NotPanics(t, func() { _ = StripURL(err) })
}
