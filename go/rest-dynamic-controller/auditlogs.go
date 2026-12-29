package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/krateo-platformops/audit"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	otellog "go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
)

// auditFlushLimit bounds how long the process keeps sending audit records once it has stopped
// working. It is a CEILING, not a wait: a reachable collector drains in well under it.
//
// IT MUST FIT INSIDE THE POD'S terminationGracePeriodSeconds TOGETHER WITH THE RECONCILE DRAIN, and
// the drain is allowed its own window first. The generated Deployment therefore declares
// terminationGracePeriodSeconds: 75, against a 30 s drain (the runtime's default, which this binary
// does not override) plus this 15 s -- 45 s of budget with 30 s of margin. Raising this number
// without raising the Deployment's is how the flush gets SIGKILLed instead of bounded; the two are
// one decision and neither moves alone. TestTheAuditFlushLimitFitsThePodsGracePeriod pins the sum.
//
// 15 s matches what snowplow allows itself for the same purpose, so an operator reading two Krateo
// components side by side sees one convention rather than two numbers.
const auditFlushLimit = 15 * time.Second

// metricsFlushLimit bounds the metrics provider's own shutdown on the exit paths that call os.Exit.
//
// The audit queue counts what it could not send in krateo.audit.queue.not_sent, and that counter is
// only of use if it leaves the process. It attaches to the global MeterProvider, whose shutdown is
// DEFERRED -- and a deferred shutdown does not run before os.Exit, so on those paths the count was
// recorded and never exported. The reading it is meant to supply ("exactly how many records were
// lost") was therefore unavailable in precisely the case where records are lost.
//
// Short on purpose. It runs AFTER the audit flush, so the pod's grace period has to cover
// 30s drain + auditFlushLimit + metricsFlushLimit, and TestTheAuditFlushLimitFitsThePodsGracePeriod
// asserts the Deployment declares at least that. It only has to push one counter, not a queue.
const metricsFlushLimit = 5 * time.Second

// setupAuditLogs builds the transport the C8 audit emitter writes through, and returns the Logger to
// hand audit.New plus a shutdown that drains what is still queued.
//
// IT DELIBERATELY DOES NOT USE telemetry.SetupOTLPLogs, AND DOES NOT INSTALL A GLOBAL PROVIDER.
// Two reasons, both about this transport belonging to audit alone:
//
//  1. AUDIT RECORDS NEED A PROCESSOR THAT REPEATS AND COUNTS. The shared helper installs a plain
//     batch processor, which reports nothing a monitor can match on when a record does not reach the
//     collector. The audit library's own queue (audit library 0.36.0) repeats on its own schedule,
//     counts what it could not send by reason, and writes a fixed line. For an audit trail, "sent"
//     and "accepted" have to be distinguishable after the fact; for ordinary telemetry they need not
//     be, which is why the shared helper is right for its own callers and not for this.
//
//  2. THE QUEUE MUST NOT SIT UNDER A PROVIDER ORDINARY LOG LINES ALSO USE. audit.Queue does not
//     filter: its OnEmit takes any record. unstructured-runtime offers NewOTelHandler, which bridges
//     general slog output into the GLOBAL LoggerProvider; under that handler, ordinary log lines would
//     share this queue's byte and record limits, block on its wait, and be counted under
//     krateo.audit.queue.not_sent. An audit queue that a debug-logging burst can evict is worse than
//     no queue, because it reports a number that looks like audit loss and is not.
//
// Nothing else in this binary emits through the global LoggerProvider -- its own logs go to stderr as
// JSON through logging.NewOTelJSONHandler -- so installing a global here would create an exporter and
// a processor that never receive a record.
//
// A nil/disabled configuration returns a no-op Logger and a no-op shutdown, so the caller wires this
// unconditionally and gates on its own flag, exactly as the helper it replaces did.
func setupAuditLogs(ctx context.Context, enabled bool, serviceName, serviceVersion string, logger *slog.Logger) (otellog.Logger, func(context.Context) error, error) {
	if !enabled {
		return lognoop.NewLoggerProvider().Logger(auditScopeName), func(context.Context) error { return nil }, nil
	}

	// RETRY OFF, ON PURPOSE. The queue classifies the exporter's answer itself and repeats on its own
	// schedule; leaving the exporter's retry on would put a second, blind 5 s-to-1 min backoff inside
	// each of the queue's attempts and make the queue's own timing unreadable. The audit module's
	// docs/usage.md asks for exactly this.
	exporter, err := otlploghttp.New(ctx, otlploghttp.WithRetry(otlploghttp.RetryConfig{Enabled: false}))
	if err != nil {
		return nil, nil, err
	}

	// service.version IS CARRIED ON THE AUDIT RECORDS, not only on metrics and traces. Without it a
	// reader of the trail cannot tell which build wrote a record, and the pod's own
	// app.kubernetes.io/version label does NOT answer that -- it carries the RESOURCE's apiVersion
	// (v1alpha1 and the like), so the label and this value mean different things and a consumer
	// reaching for "the version" will reach for the wrong one. Empty is omitted rather than written as
	// "": an absent version says unknown, and "" says the writer claimed one and had none.
	attrs := []attribute.KeyValue{attribute.String("service.name", serviceName)}
	if serviceVersion != "" {
		attrs = append(attrs, attribute.String("service.version", serviceVersion))
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(attrs...))
	if err != nil {
		// Same fallback as the helper this replaces: a schema-URL clash must not stop the audit trail.
		res = resource.Default()
	}

	// WithQueueLogger IS NOT OPTIONAL FOR US. Without it the queue's own reporting goes to
	// OpenTelemetry's default error handler as bare text under no stable key, while this process's
	// logs are structured JSON -- so a monitor has nothing to match on. With it the queue writes a
	// fixed "OTLP export failed" line carrying signal="audit" into the same handler as every other
	// line this binary emits.
	//
	// The meter provider is left to default to otel.GetMeterProvider(), which telemetry.Setup has
	// already installed by the time this runs, so krateo.audit.queue.not_sent and the two waiting
	// gauges are exported without further wiring. That ordering is load-bearing: build the queue
	// before the meter provider is installed and the counter attaches to a no-op meter.
	queue := audit.NewQueue(exporter,
		audit.WithQueueLogger(logger),
		audit.WithQueueExportTimeout(auditFlushLimit),
	)

	lp := sdklog.NewLoggerProvider(
		sdklog.WithProcessor(queue),
		sdklog.WithResource(res),
	)
	return lp.Logger(auditScopeName), lp.Shutdown, nil
}

// boundedAuditFlush wraps shutdown so it runs AT MOST ONCE and for AT MOST limit, and
// returns a function safe to call from both a defer and an exit path.
//
// ONCE, BECAUSE IT IS CALLED FROM TWO PLACES. The deferred call covers an ordinary return; the
// explicit call covers the paths that end in os.Exit, which does not run defers at all. audit.Queue's
// own Shutdown is already idempotent, but relying on that would make this function's correctness a
// property of the library version rather than of this file.
//
// BOUNDED, BECAUSE THE CALLER HAD NO DEADLINE. The shutdown it replaces was handed
// context.Background(), which cannot know how much of the pod's grace period is left -- so a
// collector that accepts the connection and then stalls could hold the process until SIGKILL, and the
// records would be lost anyway after looking like they were being sent.
func boundedAuditFlush(limit time.Duration, shutdown func(context.Context) error, onErr func(error)) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			if err := shutdown(ctx); err != nil && onErr != nil {
				onErr(err)
			}
		})
	}
}
