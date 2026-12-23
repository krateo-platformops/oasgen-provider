package snowplow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TestTraceparentReachesSnowplowOnlyWithASampledContext pins what wrapping the transport actually does.
//
// WHAT THIS PINS AND WHAT IT DOES NOT. It pins the propagation: a sampled span context on ctx produces a
// traceparent ending in -01, an unsampled one produces -00, and no span context produces NO HEADER AT
// ALL. It does NOT pin which sampler the process uses -- that is the operator's, through
// OTEL_TRACES_SAMPLER, and the default (ParentBased(AlwaysSample), sdk@v1.47.0 trace/provider.go:551) is
// what makes the shipped behaviour -01. A test here cannot establish the operator's configuration, and
// saying so is the point: snowplow's span for the call is dropped along with ours below 1.0.
//
// It also does not establish that the two audit records are LINKED. The header is a precondition for
// that, not the thing itself; joining them on ids is observability's and snowplow's design.
//
// THE -00 CASE IS NOT AN EDGE, it is the case snowplow warned about: their sampler follows this flag, so
// an unsampled call makes their span disappear where today one always exists. It is pinned here so the
// behaviour is visible in the suite rather than only in a release note.
func TestTraceparentReachesSnowplowOnlyWithASampledContext(t *testing.T) {
	// The process installs the W3C propagator in unstructured-runtime's SetupTracing, which does so even
	// when tracing is disabled. This test sets it explicitly, so it does NOT prove that the process
	// installs one -- it establishes what the transport does once a propagator is in force.
	otel.SetTextMapPropagator(propagation.TraceContext{})

	traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	require.NoError(t, err)
	spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	require.NoError(t, err)

	sampled := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled, Remote: true,
	})
	unsampled := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, Remote: true,
	})

	for _, tc := range []struct {
		name       string
		ctx        func() context.Context
		wantHeader bool
		wantSuffix string
	}{
		{
			name:       "tracing on, sampled: traceparent ends in -01",
			ctx:        func() context.Context { return trace.ContextWithSpanContext(context.Background(), sampled) },
			wantHeader: true,
			wantSuffix: "-01",
		},
		{
			name:       "sampled=0: the header travels, and snowplow drops its span with ours",
			ctx:        func() context.Context { return trace.ContextWithSpanContext(context.Background(), unsampled) },
			wantHeader: true,
			wantSuffix: "-00",
		},
		{
			name:       "tracing off, no span context at all: no header",
			ctx:        func() context.Context { return context.Background() },
			wantHeader: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotHeader string
			var calls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				gotHeader = r.Header.Get("traceparent")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			// The resolve's own result is not the subject: a `{}` body carries no status map, so Resolve
			// may report that. What is asserted is the request that reached the server.
			_, _, _ = New(srv.URL, nil).Resolve(tc.ctx(), ApiRef{Name: "ra-1", Namespace: "demo-system"}, nil)

			// POSITIVE CONTROL, and the no-header case needs it: "no traceparent" and "no request was
			// made" produce the same empty string, so without this the third case would pass even if the
			// client never called the server at all.
			require.Equal(t, 1, calls, "the client must have reached the server exactly once; an absent "+
				"header proves nothing about propagation if no request was sent")

			if !tc.wantHeader {
				assert.Empty(t, gotHeader, "a context with no span must produce no traceparent: a header "+
					"with an invalid context would claim a trace that does not exist")
				return
			}
			require.NotEmpty(t, gotHeader, "the wrapped transport must inject a traceparent")
			assert.True(t, strings.HasSuffix(gotHeader, tc.wantSuffix),
				"traceparent %q must end in %s: snowplow's sampler follows this flag", gotHeader, tc.wantSuffix)
			assert.Contains(t, gotHeader, "4bf92f3577b34da6a3ce929d0e0e4736",
				"the trace id must be the caller's, or the reconcile and snowplow's part are not one trace")
		})
	}
}
