package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/plumbing/env"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	"github.com/krateo-platformops/plumbing/ptr"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller/builder"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/metrics/server"
	"github.com/krateo-platformops/unstructured-runtime/pkg/telemetry"

	restResources "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/health"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/authn"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/snowplow"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/pluralizer"
	"github.com/krateo-platformops/unstructured-runtime/pkg/workqueue"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	serviceName               = "rest-dynamic-controller"
	defaultOtelExportInterval = 30 * time.Second
	// auditScopeName is the OTel instrumentation scope this controller's audit rows carry. It is the
	// MODULE PATH plus "/audit", matching every other writer in the platform; see SetAuditEmitter.
	auditScopeName = "github.com/krateo-platformops/rest-dynamic-controller/audit"
)

// otelExportState names what the endpoint and the three channel switches add up to.
//
// EXTRACTED SO A TEST CAN ASSERT THE DECISION ITSELF. The first version of this lived inline in a switch
// in main(), and its test re-implemented the same switch -- which asserts a copy and proves nothing about
// the code that runs. Taking the decision out is the difference between a test of this logic and a test
// of the test's own arithmetic.
func otelExportState(hasEndpoint, metrics, traces, logs bool) string {
	anyChannel := metrics || traces || logs
	switch {
	case hasEndpoint && !anyChannel:
		return otelEndpointWithoutChannel
	case anyChannel && !hasEndpoint:
		return otelChannelWithoutEndpoint
	default:
		return otelExportConsistent
	}
}

const (
	// The endpoint says WHERE and nothing about WHETHER: a cluster that looks instrumented, exporting
	// nothing. 34 generated controllers on a live cluster were in this state (issue 729).
	otelEndpointWithoutChannel = "endpoint-without-channel"
	// Telemetry is produced and discarded. WORSE than the above, because a consumer sees no rows and
	// cannot distinguish "export broken" from "nothing happened" -- an audit trail that stops arriving
	// reads as an absence of activity.
	otelChannelWithoutEndpoint = "channel-without-endpoint"
	// Either both sides are configured, or neither is. Neither is a misconfiguration.
	otelExportConsistent = "consistent"
)

// otelEndpointForLog reports whether an OTLP endpoint is configured, WITHOUT printing it.
//
// The value itself is withheld deliberately: on a node-local collector it is derived from the pod's
// status.hostIP, so logging it would put a node address into every generated controller's startup line
// on every restart -- 34 of them here. "set" and "unset" is the whole of what a reader needs to decide
// whether the switches above can do anything, and it is the only part that cannot be guessed.
func otelEndpointForLog() string {
	if env.String("OTEL_EXPORTER_OTLP_ENDPOINT", "") == "" {
		return "unset"
	}
	return "set"
}

var (
	Build string
)

func main() {
	// Flags
	kubeconfig := flag.String("kubeconfig",
		env.String("KUBECONFIG", ""),
		"absolute path to the kubeconfig file")
	debug := flag.Bool("debug",
		env.Bool("REST_CONTROLLER_DEBUG", false),
		"dump verbose output")
	prettyJSONDebug := flag.Bool("pretty-json-debug",
		env.Bool("REST_CONTROLLER_PRETTY_JSON_DEBUG", false),
		"globally enable pretty-print JSON formatting in HTTP debug output (response bodies)")
	// #379: the operator half of the endpoint host policy. BOTH DEFAULT TO THE NO-OP: an empty allowlist
	// means "no override permitted; use the hosts the OAS document itself names", which is where requests
	// already go -- so an existing install needs no change and is still fixed. Requiring a value would
	// turn every single-host provider into a config error on upgrade for a capability it does not use.
	endpointAllowlist := flag.String("endpoint-allowlist",
		env.String("REST_CONTROLLER_ENDPOINT_ALLOWLIST", ""),
		"Comma-separated hosts a CREDENTIALED request may reach, in addition to the hosts the OAS document "+
			"names. Entries are host[:port], optionally prefixed http:// (no prefix means https only), and "+
			"may use a single leading *. wildcard. Empty (the default) permits only the document's hosts. "+
			"A comma is safe as the separator because a host[:port] never contains one.")
	// Separate from the allowlist rather than a `*` entry, so "permit anything" shows up in a values diff
	// instead of hiding as punctuation in a list. The unconditional refusals -- loopback, link-local,
	// multicast, unspecified -- still apply.
	allowAnyHost := flag.Bool("allow-any-host",
		env.Bool("REST_CONTROLLER_ALLOW_ANY_HOST", false),
		"Disable endpoint-allowlist matching entirely. The unconditional refusals (loopback, link-local, "+
			"multicast, unspecified) still apply.")
	snowplowURL := flag.String("snowplow-url",
		env.String("URL_SNOWPLOW", ""),
		"snowplow base URL for resolving observeApiRef RESTActions; empty disables observeApiRef resolution")
	authnURL := flag.String("authn-url",
		env.String("URL_AUTHN", ""),
		"authn base URL for exchanging the projected ServiceAccount token for a service JWT (empty = call snowplow unauthenticated)")
	saTokenPath := flag.String("serviceaccount-token-path",
		env.String("REST_CONTROLLER_SERVICEACCOUNT_TOKEN_PATH", authn.DefaultTokenPath),
		"path to the projected (authn-audience) ServiceAccount token used to authenticate to authn")
	workers := flag.Int("workers",
		env.Int("REST_CONTROLLER_WORKERS", 5),
		"number of workers")
	resyncInterval := flag.Duration("resync-interval",
		env.Duration("REST_CONTROLLER_RESYNC_INTERVAL", time.Minute*3),
		"resync interval")
	// ZERO WHEN UNSET, never a copied number (unstructured-runtime v1.37.0, its issue 140): zero is the
	// runtime's own default for Options.CreateOutcomeUnresolvedAfter (15m, documented there as unmeasured),
	// and it REFUSES a negative value or one above 24h at Build. Copying 15m here would drift from the
	// runtime's the first time either changed -- the same rule as the create-recovery grace period below.
	createOutcomeUnresolvedAfter := flag.Duration("create-outcome-unresolved-after",
		env.Duration("REST_CONTROLLER_CREATE_OUTCOME_UNRESOLVED_AFTER", 0),
		"how long an unanswered create outcome (krateo.io/external-create-pending) may last before Ready escalates "+
			"to CreateOutcomeUnresolved; 0 = the runtime's own default (15m), negative or above 24h is refused at startup")
	requestTimeout := flag.Duration("request-timeout",
		env.Duration("REST_CONTROLLER_REQUEST_TIMEOUT", restclient.DefaultRequestTimeout),
		"timeout for an external API request whose call site sets none -- every create, update, delete, "+
			"get, findby and dispatch. The async poll and lookup runner set their own and are unaffected")
	resourceGroup := flag.String("group",
		env.String("REST_CONTROLLER_GROUP", ""),
		"resource api group")
	// labelSelector scopes this controller's watch to the instances its version owns.
	//
	// Every served CRD version runs its own controller, and selecting by served apiVersion cannot separate
	// them: every served endpoint returns every object. The krateo.io/oas-version label is the contract
	// instead, and oasgen-provider computes the selector because it is the side that knows the whole
	// version topology (crd/generation.VersionSelector).
	//
	// Empty means watch everything, which is correct when only one version is served -- every instance is
	// then either unlabelled or labelled with it.
	labelSelector := flag.String("label-selector",
		env.String("REST_CONTROLLER_LABEL_SELECTOR", ""),
		"Label selector scoping this controller to the instances its CRD version owns.")
	resourceVersion := flag.String("version",
		env.String("REST_CONTROLLER_VERSION", ""),
		"resource api version")
	resourceName := flag.String("resource",
		env.String("REST_CONTROLLER_RESOURCE", ""),
		"resource plural name")
	// ownership makes this controller reconcile only while it holds a coordination.k8s.io Lease, so a
	// second process for the same Kind x version waits instead of reconciling alongside (issue 771).
	//
	// DEFAULT TRUE, because this is a correctness setting and not an availability one. A rolling update is
	// two writers by construction -- the old pod and the new one both reconcile until the old terminates --
	// so an opt-in default would leave the ordinary case unprotected. Same reasoning as the provider's own
	// leader election, which #781 defaulted on for the same reason.
	//
	// It needs the namespaced Lease grant in the generated Role, and POD_NAME / POD_NAMESPACE from the
	// downward API. Both ship in the same change; see the EXIT below for what happens when they do not.
	// leaseName is GIVEN by the provider, which builds it from the same rbacVersion the generated Role's
	// name uses. Deriving it here from -resource/-group/-version was wrong for one release: the Role is
	// named with a FIXED v1alpha1 while this Deployment is rendered with the OBSERVED version, so any kind
	// whose CR version is not v1alpha1 computed a name its Role does not grant -- could not acquire, and
	// EXITED. See generatedRBACName in oasgen-provider's deploy package.
	leaseName := flag.String("lease-name",
		env.String("REST_CONTROLLER_LEASE_NAME", ""),
		"The coordination.k8s.io Lease to hold while reconciling. Supplied by oasgen-provider; it is the generated Role's own name.")
	// THE DIGEST KEY SECRET IS GIVEN, NOT DERIVED, for exactly the reason stated above for the Lease
	// name: the generated Role grants it BY NAME, so a controller that computes the name itself can
	// compute one its Role does not grant, and the failure arrives on a consumer's cluster rather than
	// at render time. Empty leaves the secretRef resolver digest disabled (issue 1365).
	digestKeyGrace := flag.Duration("digest-key-grace",
		env.Duration("REST_CONTROLLER_DIGEST_KEY_GRACE", 2*time.Minute),
		"How long this controller's resolver-digest key may be unreadable before each resource is told "+
			"so on its own status. A fresh installation can fail the first pass or two on RBAC "+
			"propagation alone, and a scary condition on every resource of a healthy new install is an "+
			"alarm people learn to ignore. 0 reports on the first failure.")
	digestKeySecret := flag.String("digest-key-secret",
		env.String("REST_CONTROLLER_DIGEST_KEY_SECRET", ""),
		"The Secret holding this controller's resolver-digest HMAC key. Supplied by oasgen-provider; read from POD_NAMESPACE.")
	ownership := flag.Bool("ownership",
		env.Bool("REST_CONTROLLER_OWNERSHIP", true),
		"Hold a coordination.k8s.io Lease while reconciling, so only one process per Kind x version writes.")
	// THE OWNERSHIP LEASE'S TIMINGS (issue 1361). Zero means "keep the runtime's own default", which is
	// 15s/10s/2s -- client-go's leader-election values. DEFAULTING TO ZERO IS DELIBERATE: an upgrade must
	// not change anyone's failover behaviour, so these do nothing until an operator sets them.
	//
	// WHY THEY EXIST. A rolling replacement of a cluster's API servers takes a control plane away for
	// longer than the 10s renew deadline, so every generated controller loses its Lease in the same second
	// and exits 1. Nothing reconciles while the API is gone either way, so the cost is not lost work -- it
	// is the restart and the CrashLoopBackOff that follows, which is where the real downtime accumulates.
	//
	// THE TRADE-OFF THAT COMES WITH ANY VALUE. leaseDuration is written ON the Lease and a successor waits
	// out the HOLDER's value, so riding out a longer outage makes takeover after a genuinely dead pod
	// slower by the same amount. The validator also forces leaseDuration > renewDeadline > retryPeriod x
	// 1.2, so the two cannot be moved independently.
	//
	// EVERY PROCESS COMPETING FOR ONE LEASE MUST GET THE SAME VALUES, or a successor and a holder disagree
	// about how long to wait. These are therefore passed to every generated controller from one place.
	leaseDuration := flag.Duration("lease-duration",
		env.Duration("REST_CONTROLLER_LEASE_DURATION", 0),
		"How long the ownership Lease is held before a successor may take it. Zero keeps the runtime's default (15s). Must be greater than -lease-renew-deadline.")
	leaseRenewDeadline := flag.Duration("lease-renew-deadline",
		env.Duration("REST_CONTROLLER_LEASE_RENEW_DEADLINE", 0),
		"How long this controller keeps trying to renew the ownership Lease before giving up and stopping. Zero keeps the runtime's default (10s). Raise it to ride out a rolling API server replacement.")
	leaseRetryPeriod := flag.Duration("lease-retry-period",
		env.Duration("REST_CONTROLLER_LEASE_RETRY_PERIOD", 0),
		"How often the ownership Lease is renewed while held. Zero keeps the runtime's default (2s).")
	namespace := flag.String("namespace",
		env.String("REST_CONTROLLER_NAMESPACE", ""),
		"namespace to watch, empty for all namespaces")
	maxErrorRetryInterval := flag.Duration("max-error-retry-interval",
		env.Duration("REST_CONTROLLER_MAX_ERROR_RETRY_INTERVAL", 90*time.Second),
		"The maximum interval between retries when an error occurs. This should be less than the half of the resync interval.")
	minErrorRetryInterval := flag.Duration("min-error-retry-interval",
		env.Duration("REST_CONTROLLER_MIN_ERROR_RETRY_INTERVAL", 1*time.Second),
		"The minimum interval between retries when an error occurs. This should be less than max-error-retry-interval.")
	maxErrorRetry := flag.Int("max-error-retries",
		env.Int("REST_CONTROLLER_MAX_ERROR_RETRIES", 5),
		"How many times to retry the processing of a resource when an error occurs before giving up and dropping the resource.")
	createRefusalReportAfter := flag.Duration("create-refusal-report-after",
		env.Duration("REST_CONTROLLER_CREATE_REFUSAL_REPORT_AFTER", restResources.DefaultCreateRefusalReportAfter),
		"How long a refused create may go on before the controller sets a condition saying so. This "+
			"REPORTS ONLY: the retry budget is bounded by max-error-retries and is unaffected. Zero disables "+
			"the report.")
	metricsServerPort := flag.Int("metrics-server-port",
		env.Int("REST_CONTROLLER_METRICS_SERVER_PORT", 0),
		"The address to bind the metrics server to. If empty, metrics server is disabled.")
	healthProbePort := flag.Int("health-probe-port",
		env.Int("REST_CONTROLLER_HEALTH_PROBE_PORT", 0),
		"Port for the readiness endpoint at /readyz. 0 disables it. The check fails while the first "+
			"list has not succeeded, and while the ownership lease cannot be READ OR WRITTEN -- which is "+
			"the controller that reported Running and reconciled nothing (#815). A replica merely WAITING "+
			"for a peer's lease is READY: waiting is healthy and exactly one replica holds the lease. "+
			"READINESS ONLY, so wiring a LIVENESS probe here would restart a waiting replica in a loop.")
	otelEnabled := flag.Bool("otel-enabled",
		env.Bool("OTEL_ENABLED", false),
		"Enable OTLP metrics export for provider-runtime reconcile telemetry.")
	otelTracingEnabled := flag.Bool("otel-tracing-enabled",
		env.Bool("OTEL_TRACING_ENABLED", false),
		"Enable OTLP trace export (distributed reconcile traces).")
	otelServiceName := flag.String("otel-service-name",
		env.String("OTEL_SERVICE_NAME", serviceName),
		"The service name attached to exported OTLP metrics/traces.")
	otelExportInterval := flag.Duration("otel-export-interval",
		env.Duration("OTEL_EXPORT_INTERVAL", defaultOtelExportInterval),
		"The interval used to export OTLP metrics.")
	// Separate from -otel-tracing-enabled on purpose. Audit events are a COMPLIANCE signal, not
	// diagnostics: an operator may want them exported continuously while traces stay off, and may
	// equally want traces while debugging without shipping audit records. Tying them to one flag would
	// force a choice between the two that nothing about the implementation requires.
	otelLogsEnabled := flag.Bool("otel-logs-enabled",
		env.Bool("OTEL_LOGS_ENABLED", false),
		"Enable OTLP log export, which carries the Krateo AuditEvent for each external write (C8).")
	deploymentName := flag.String("deployment-name",
		env.String("DEPLOYMENT_NAME", ""),
		"The deployment name for stable resource identification in metrics.")
	// SERVICE_VERSION wins if the deployment sets it; otherwise fall back to the stamp compiled in at
	// build time (main.Build, set from the Dockerfile's BUILD_VERSION ARG). Build was already compiled
	// in and only logged at startup, so the value existed but never reached telemetry -- service.version
	// stayed empty and the collector filled it from the chart label, which cannot distinguish two images
	// built from different commits at the same release (#127).
	serviceVersion := env.String("SERVICE_VERSION", "") // image version, stamped as service.version on metrics/traces
	if serviceVersion == "" {
		serviceVersion = Build
	}

	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Flags:")
		flag.PrintDefaults()
	}

	flag.Parse()

	// Set BEFORE any UnstructuredClient exists, and never again. See restclient.DefaultRequestTimeout for
	// why this is a package var rather than a field threaded through NewHandler.
	if *requestTimeout > 0 {
		restclient.DefaultRequestTimeout = *requestTimeout
	}

	// THE STARTUP HARD-FAIL ON THIS CONTROLLER'S OWN ServiceAccount IDENTITY IS GONE (#540).
	//
	// It existed because RDC self-provisioned secretRef RBAC bound to that identity (#31) and could not
	// discover it alone, so a version-skew deployment had to fail loud rather than run with secretRef
	// silently broken. oasgen-provider provisions the grant now (#510), RDC binds nothing, and the
	// identity is no longer read anywhere -- so the check was about to become a crash-loop over a value
	// nothing used. REST_CONTROLLER_SERVICEACCOUNT_NAME/_NAMESPACE are now ignored if set; they are
	// environment keys rather than args, so an older chart passing them cannot fail startup.
	//
	// The provider still needs its OWN copy of this identity, for the auth-secret Role's RoleBinding
	// subject. That is rendered provider-side and is unaffected.

	logLevel := slog.LevelInfo
	if *debug {
		logLevel = slog.LevelDebug
	}

	// JSON logs on stderr in the OTel log model (RFC3339Nano "timestamp", SeverityText +
	// SeverityNumber, trace_id/span_id when a reconcile span is in context), compatible with
	// logs-ingester. The shared handler lives in unstructured-runtime (pkg/logging) so every dynamic
	// controller is consistent; "service" is kept alongside the OTel "service.name".
	slogHandler := logging.NewOTelJSONHandler(logLevel, os.Stderr,
		slog.String("service.name", serviceName),
		slog.String("service", serviceName),
	)

	log := logging.NewLogrLogger(logr.FromSlogHandler(slog.New(slogHandler).Handler()))

	// Kubernetes configuration
	var cfg *rest.Config
	var err error
	if len(*kubeconfig) > 0 {
		cfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	} else {
		cfg, err = builder.GetConfig()
	}
	if err != nil {
		log.Error(err, "Building kubeconfig.")
		os.Exit(1)
	}

	var handler controller.ExternalClient

	pluralizer := pluralizer.New()
	var swg getter.Getter
	swg, err = getter.Dynamic(cfg, pluralizer)
	if err != nil {
		log.Error(err, "Creating definition getter.")
		os.Exit(1)
	}

	log.WithValues("build", Build).
		WithValues("debug", *debug).
		WithValues("prettyJSONDebug", *prettyJSONDebug).
		WithValues("resyncInterval", *resyncInterval).
		WithValues("createOutcomeUnresolvedAfter", *createOutcomeUnresolvedAfter).
		WithValues("group", *resourceGroup).
		WithValues("version", *resourceVersion).
		WithValues("resource", *resourceName).
		WithValues("namespace", *namespace).
		WithValues("maxErrorRetryInterval", *maxErrorRetryInterval).
		WithValues("minErrorRetryInterval", *minErrorRetryInterval).
		WithValues("maxErrorRetry", *maxErrorRetry).
		WithValues("workers", *workers).
		WithValues("otelEnabled", *otelEnabled).
		WithValues("otelTracingEnabled", *otelTracingEnabled).
		WithValues("otelServiceName", *otelServiceName).
		WithValues("otelExportInterval", *otelExportInterval).
		WithValues("otelLogsEnabled", *otelLogsEnabled).
		WithValues("deploymentName", *deploymentName).
		WithValues("otelExporterEndpoint", otelEndpointForLog()).
		Info("Starting.", "serviceName", serviceName)

	// THE ENDPOINT IS NOT THE SWITCH, AND THE "Starting." LINE ABOVE COULD NOT SAY SO (issue 729).
	//
	// All three channel switches were already on that line. What was missing is the ENDPOINT, and the
	// relationship between them: OTEL_EXPORTER_OTLP_ENDPOINT says WHERE and says nothing about WHETHER.
	// 34 generated controllers on a live cluster had the endpoint set, every channel defaulting false, and
	// exported nothing -- while "Metrics server disabled" (a different thing: the Prometheus scrape
	// listener) read to an operator as the OTLP export being off for a reason they understood.
	//
	// WHY A SEPARATE LINE RATHER THAN MORE FIELDS. The "Starting." line carries ~18 values. A reader
	// cannot see a RELATIONSHIP between five of them, which is the whole defect: each field was already
	// correct and the conclusion took reading all five and knowing that the endpoint is not a switch.
	// These lines state the conclusion.
	//
	// BOTH DIRECTIONS ARE REAL AND THEY FAIL DIFFERENTLY:
	//
	//	endpoint set, every channel off   -> a cluster that looks instrumented and exports nothing.
	//	                                     Silent. This is what 057 was doing.
	//	a channel on, no endpoint         -> rows are GENERATED and go nowhere. Worse, because the
	//	                                     consumer cannot distinguish "export broken" from
	//	                                     "nothing happened" -- an audit trail that stops arriving
	//	                                     reads as an absence of activity.
	//
	// Warn, not Info: each is a configuration that does not do what its author intended.
	hasEndpoint := env.String("OTEL_EXPORTER_OTLP_ENDPOINT", "") != ""
	switch otelExportState(hasEndpoint, *otelEnabled, *otelTracingEnabled, *otelLogsEnabled) {
	case otelEndpointWithoutChannel:
		log.Warn("OTEL_EXPORTER_OTLP_ENDPOINT is set but every export channel is off, so nothing is "+
			"exported. The endpoint says WHERE, not WHETHER: set OTEL_ENABLED (metrics), "+
			"OTEL_TRACING_ENABLED (traces) or OTEL_LOGS_ENABLED (the audit trail) to export anything",
			"endpoint", otelEndpointForLog())
	case otelChannelWithoutEndpoint:
		log.Warn("An export channel is enabled but OTEL_EXPORTER_OTLP_ENDPOINT is unset, so telemetry "+
			"is produced and discarded. A consumer sees no rows, which is indistinguishable from no "+
			"activity rather than from a misconfiguration",
			"metrics", *otelEnabled, "traces", *otelTracingEnabled, "logs", *otelLogsEnabled)
	default:
		log.Debug("OTLP export configuration is self-consistent",
			"endpoint", otelEndpointForLog(), "metrics", *otelEnabled,
			"traces", *otelTracingEnabled, "logs", *otelLogsEnabled)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), []os.Signal{
		os.Interrupt,
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGKILL,
		syscall.SIGHUP,
		syscall.SIGQUIT,
	}...)
	defer cancel()

	// OpenTelemetry: everything is gated OFF by default and is a no-op when the
	// OTEL_* env/flags are unset — no exporter, no provider swap, byte-identical
	// behavior. Tag this controller's telemetry resource with the GVR it manages so
	// metrics/traces are attributable to a specific dynamic CR type.
	gvrAttr := fmt.Sprintf("krateo.io/rest-gvr=%s/%s/%s", *resourceGroup, *resourceVersion, *resourceName)
	if existing := os.Getenv("OTEL_RESOURCE_ATTRIBUTES"); existing != "" {
		gvrAttr = existing + "," + gvrAttr
	}
	os.Setenv("OTEL_RESOURCE_ATTRIBUTES", gvrAttr)

	telemetryConfig := telemetry.Config{
		Enabled:        *otelEnabled,
		TracingEnabled: *otelTracingEnabled,
		ServiceName:    *otelServiceName,
		ExportInterval: *otelExportInterval,
		DeploymentName: *deploymentName,
		Version:        serviceVersion,
	}

	// OTLP reconcile-throughput metrics (provider_runtime.reconcile.* /
	// controller_reconcile_*). Disabled config returns a no-op recorder + shutdown.
	telemetryMetrics, telemetryShutdown, err := telemetry.Setup(context.Background(), log, telemetryConfig)
	if err != nil {
		log.Error(err, "Cannot initialize OpenTelemetry metrics")
		os.Exit(1)
	}
	// Bounded and once-only for the same reason as the audit flush below: the deferred call covers an
	// ordinary return, and the exit paths call it explicitly because os.Exit runs no deferred functions.
	//
	// REGISTERED BEFORE flushAudit, AND THAT ORDER IS LOAD-BEARING. Deferred calls run last-registered
	// first, so flushAudit runs before this one and the audit queue's not-sent counter is recorded while
	// the meter provider is still up. Swap these two registrations and the count is lost on every path,
	// silently and with every test still green.
	flushMetrics := boundedAuditFlush(metricsFlushLimit, telemetryShutdown, func(err error) {
		log.Error(err, "Shutting the metrics provider down before exit.", "limit", metricsFlushLimit.String())
	})
	defer flushMetrics()

	// OTLP logs, which is the transport the audit emitter writes through. The Logger is returned as a
	// HANDLE rather than taken from the global provider, because this transport is audit's alone: see
	// setupAuditLogs for why the audit trail gets its own provider rather than sharing one with
	// ordinary log lines, and what audit library 0.36.0's queue gives it that a batch processor does not.
	//
	// Built AFTER telemetry.Setup above, and that order is load-bearing: the queue's not-sent counter
	// attaches to otel.GetMeterProvider() at construction, which telemetry.Setup has just installed.
	//
	// Hard-fails on error rather than continuing, matching the metrics setup above. An audit trail that
	// silently is not being written is worse than a pod that will not start: the whole point of C8 is
	// that an external write leaves a record, and "no records" and "no writes" are indistinguishable
	// after the fact.
	auditLogger, auditShutdown, err := setupAuditLogs(context.Background(), *otelLogsEnabled, *otelServiceName, serviceVersion, slog.New(slogHandler))
	if err != nil {
		log.Error(err, "Cannot initialize OpenTelemetry logs")
		os.Exit(1)
	}
	// BOTH CALL SITES ARE NEEDED AND THEY ARE NOT REDUNDANT. The defer covers an ordinary return; the
	// explicit calls on the exit paths below cover os.Exit, which runs no deferred functions at all.
	// flushAudit is once-only, so whichever arrives first wins and the other is a no-op.
	flushAudit := boundedAuditFlush(auditFlushLimit, auditShutdown, func(err error) {
		log.Error(err, "Flushing the audit queue before exit.", "limit", auditFlushLimit.String())
	})
	defer flushAudit()

	// Distributed reconcile traces (gated OTEL_TRACING_ENABLED). Installs the W3C
	// propagator even when disabled so an inbound traceparent is honored; returns a
	// no-op shutdown otherwise.
	tracingShutdown, err := telemetry.SetupTracing(context.Background(), log, telemetryConfig)
	if err != nil {
		log.Error(err, "Cannot initialize OpenTelemetry tracing")
		os.Exit(1)
	}
	defer tracingShutdown(context.Background())

	// Kubernetes Event recorder for the reconciled dynamic CR (success/error
	// transitions on Create/Update/Delete).
	rec, err := eventrecorder.Create(ctx, cfg, serviceName, nil)
	if err != nil {
		log.Error(err, "Creating event recorder.")
		os.Exit(1)
	}
	apiRecorder := event.NewAPIRecorder(rec)

	hostPolicyCfg := hostpolicy.Config{
		Allowlist:    splitAllowlist(*endpointAllowlist),
		AllowAnyHost: *allowAnyHost,
	}
	if *allowAnyHost {
		// Loud, once, at startup. An operator who sets this has disabled host matching for every
		// credentialed request, and the only place that is visible otherwise is a values diff nobody
		// re-reads.
		log.Info("endpoint host matching is DISABLED (-allow-any-host): a credentialed request may be " +
			"sent to any host except loopback, link-local, multicast and unspecified")
	}

	handler = restResources.NewHandler(cfg, log, swg, *pluralizer, *prettyJSONDebug, hostPolicyCfg, *resourceName)
	if handler == nil {
		log.Error(fmt.Errorf("handler is nil"), "Creating handler for controller.")
		os.Exit(1)
	}
	if h, ok := handler.(interface {
		SetEventRecorder(event.Recorder)
	}); ok {
		h.SetEventRecorder(apiRecorder)
	}

	// THE SETTER CALL IS THE FEATURE. Without it the handler keeps NewHandler's default and the flag
	// above is dead -- which no build, no unit test and no live check would report, because a defaulted
	// field and a configured one are indistinguishable from everything except the flag's effect.
	if h, ok := handler.(interface {
		SetCreateRefusalReportAfter(time.Duration)
	}); ok {
		h.SetCreateRefusalReportAfter(*createRefusalReportAfter)
	} else {
		log.Debug("The handler does not accept a create-refusal report deadline; the flag has no effect")
	}

	// THE SETTER CALL IS THE FEATURE, as above. POD_NAMESPACE is read here rather than reused from the
	// ownership block below, which scopes its own copy: the digest key lives in the controller's OWN
	// namespace, and the -namespace flag is the WATCHED one, empty for a cluster-wide watch.
	if h, ok := handler.(interface {
		SetResolverDigestKeySource(string, string, string)
	}); ok {
		h.SetResolverDigestKeySource(env.String("POD_NAMESPACE", ""), *digestKeySecret, "")
	} else {
		log.Debug("The handler does not accept a resolver digest key source; the flag has no effect")
	}

	// THE SETTER CALL IS THE FEATURE, for the third time in this function. Without it the grace is the
	// zero value, which reports on the FIRST failed read -- the false alarm on every fresh install that
	// this flag exists to avoid. A defaulted field and a configured one are indistinguishable from
	// everything except the flag's effect, so the call site is what a test must assert.
	if h, ok := handler.(interface {
		SetResolverDigestKeyGrace(time.Duration)
	}); ok {
		h.SetResolverDigestKeyGrace(*digestKeyGrace)
	} else {
		log.Debug("The handler does not accept a resolver digest key grace; the flag has no effect")
	}

	// The C8 audit emitter (#253). Built from the Logger setupAuditLogs returned -- audit's OWN
	// provider, not the global one, so that a burst of ordinary logging can never evict an audit record
	// from its queue. With -otel-logs-enabled off that Logger is a no-op and audit.Emitter is nil-safe
	// regardless, so this block is wired unconditionally.
	//
	// THE SCOPE IS STILL auditScopeName; it is applied where the Logger is taken, in setupAuditLogs.
	if h, ok := handler.(interface {
		SetAuditEmitter(*audit.Emitter)
	}); ok {
		// THE SCOPE IS THE MODULE PATH, not the bare service name (issue 744).
		//
		// Every other writer in the platform -- core-provider, the cdc, authn, the gateway projection --
		// passes `github.com/krateo-platformops/<component>/audit`, and this passed
		// `rest-dynamic-controller/audit`. The observability session put it plainly: "a writer's scope is
		// how a reader tells writers apart", and a scope that does not match the convention makes this
		// controller's rows look like they came from somewhere else.
		//
		// Routing does NOT depend on it -- that keys on event.name=audit, which is why the rows arrived
		// correctly and the mismatch went unnoticed for several releases. So this is legibility for a
		// consumer rather than a correctness fix, and it is exactly the half of 744 that survived: the
		// schema_version half turned out not to be a defect at all (the stamp predates our pin, pinned in
		// CI by TestEmitAuditCarriesTheSchemaVersion).
		//
		// "THE ROWS ARRIVED CORRECTLY" IS NOW A MEASUREMENT RATHER THAN THIS COMMENT'S ASSERTION.
		// Measured end to end by acmp on the demo cluster, 2026-12-02 08:06-08:08Z, rdc 0.90.0 on
		// github-provider-kog-label-controller: one rest.write record for the create (POST, 201) and one
		// for the delete (DELETE, 204), both in krateo_audit with event.name=audit, server.address
		// host-only, joined to snowplow's records on (uid, generation) -- create gen 1, delete gen 2, the
		// controller's write after snowplow's each time.
		//
		// WHY THIS NOTE EXISTS AT ALL. The clause above asserted a verification nobody had run, in a
		// comment, which reads as verified to every later reader. When observability reported ZERO
		// krateo_audit rows from any rdc, I had nothing to weigh it against and offered to delete the
		// clause. The zero turned out to be correct AND compatible with the clause: demo's rdc fleet had
		// only just gained OTEL_LOGS_ENABLED, and emitAudit fires only on an external write, so no write
		// had happened yet. An absence with a legitimate cause, not a contradiction.
		//
		// So the lesson is not that the clause was wrong. It is that an unattributed, undated claim in a
		// comment cannot be defended or refuted when something disagrees with it -- and the fix is a run
		// anyone can re-check, not stronger wording.
		// DECLARE THE WRITER. Without it e.writer is the zero Writer (""), which matches no case in the
		// schema: ErrorTypesFor returns nil for any writer it does not know, so Emit DELETES error.type
		// from every record -- silently, with no error and no marker. observability's v0.28.0 class
		// instruction cannot land at all until this is set, and the symptom would have been a dashboard
		// with no data three weeks later rather than a failure here.
		//
		// It also makes the schema's Check meaningful for this process: with a writer declared, Check
		// knows which keys a controller MUST write, which is what audit_conformance_test.go asserts.
		h.SetAuditEmitter(audit.New(auditLogger, restResources.AuditEmitterOptions()...))
	}

	// Wire the snowplow client used to resolve observeApiRef RESTActions under the controller's own authn
	// identity (mirrors composition-dynamic-controller). Enabled only when a snowplow URL is configured; the
	// authn client provides the Bearer JWT when an authn URL is set.
	if *snowplowURL != "" {
		var tokenFunc snowplow.TokenFunc
		// invalidateToken drops the authn client's cached JWT. Captured here because the snowplow client
		// is the only thing that sees a 401, and the authn client is the only thing that can act on it --
		// without this wiring an authn signing-key rotation leaves the controller presenting a dead token
		// until refreshSkew (#369). nil when no authn URL is set, in which case there is no cache to drop.
		var invalidateToken func()
		if *authnURL != "" {
			authnClient := authn.New(*authnURL, *saTokenPath)
			tokenFunc = authnClient.Token
			invalidateToken = authnClient.Invalidate
		}
		if h, ok := handler.(interface{ SetSnowplowClient(*snowplow.Client) }); ok {
			h.SetSnowplowClient(snowplow.New(*snowplowURL, tokenFunc).WithTokenInvalidator(invalidateToken))
			log.Info("observeApiRef resolution enabled", "snowplow", *snowplowURL, "authn", *authnURL)
		}
	}

	opts := []builder.FuncOption{
		builder.WithLogger(log),
		builder.WithNamespace(*namespace),
		builder.WithResyncInterval(*resyncInterval),
		builder.WithGlobalRateLimiter(workqueue.NewExponentialTimedFailureRateLimiter[any](*minErrorRetryInterval, *maxErrorRetryInterval)),
		builder.WithMaxRetries(*maxErrorRetry),
		builder.WithTelemetryMetrics(telemetryMetrics),
		// Always passed, so the call site does not depend on the data: zero reaches Build as the runtime's default.
		builder.WithCreateOutcomeUnresolvedAfter(*createOutcomeUnresolvedAfter),
	}

	// OWNERSHIP: hold a Lease while reconciling, so one Kind x version has one writer (issue 771).
	//
	// THE LEASE NAME IS GIVEN, NOT DERIVED HERE. It arrives as -lease-name from the provider, which has
	// the only derivation (deploy.generatedRBACName) and renders the Role's name from the same call.
	//
	// IT USED TO BE DERIVED HERE AND THAT SHIPPED A CRASH LOOP. This file computed the name from the
	// OBSERVED CRD version while the Role is named with a FIXED rbacVersion, so every Kind not at
	// v1alpha1 computed a name its Role does not grant, could not acquire, and EXITED -- N generated
	// controllers down rather than one provider. The check that was supposed to catch it compared this
	// file's format string against the template's TEXT: both read `<resource>-<apiGroup>-<apiVersion>`,
	// the same words bound to different values, so it agreed. #806 deleted the derivation and the check.
	//
	// SO THERE IS NOTHING TO AGREE WITH ANY MORE, which is the point: one derivation cannot disagree
	// with itself. If -lease-name is empty while ownership is on, this binary refuses to start rather
	// than inventing a name.
	//
	// THE NAMESPACE IS THE POD'S OWN, from the downward API, and NOT the -namespace flag: that one is the
	// WATCHED namespace and is empty for a cluster-wide watch, which would put the Lease in the empty
	// namespace. The pod's actual namespace cannot drift from where the pod runs; a templated guess can.
	//
	// THE IDENTITY IS THE POD NAME, which is what controller-runtime's own leader election uses and what
	// makes a holder readable in `kubectl get lease`.
	if *ownership {
		podName := env.String("POD_NAME", "")
		podNamespace := env.String("POD_NAMESPACE", "")
		if podName == "" || podNamespace == "" {
			// NOT a warn-and-continue. Ownership is a correctness setting: carrying on without the Lease
			// is exactly the concurrent-writer state it exists to prevent, and it would be invisible --
			// the controller would work, and two of them would work twice. A half-populated downward API
			// is a deployment defect, so it fails loudly here instead.
			log.Error(fmt.Errorf("POD_NAME=%q POD_NAMESPACE=%q", podName, podNamespace),
				"Ownership is enabled but the pod's own identity is not in the environment. The generated "+
					"Deployment supplies both through the downward API (fieldRef metadata.name and "+
					"metadata.namespace). Set them, or disable ownership with "+
					"REST_CONTROLLER_OWNERSHIP=false, which permits concurrent writers.")
			os.Exit(1)
		}
		if *leaseName == "" {
			// NOT a fallback to a derived name. A derivation here is exactly the bug this replaced: it
			// would compute a plausible string that the Role does not grant, and the controller would
			// exit with an RBAC error rather than with this one.
			log.Error(fmt.Errorf("-lease-name is empty"),
				"Ownership is enabled but no Lease name was supplied. oasgen-provider passes it (it is the "+
					"generated Role's own name, built from the fixed rbacVersion); a controller that "+
					"derived its own would compute a name its Role does not grant. Set -lease-name or "+
					"REST_CONTROLLER_LEASE_NAME, or disable ownership with REST_CONTROLLER_OWNERSHIP=false, "+
					"which permits concurrent writers.")
			os.Exit(1)
		}
		// VALIDATED HERE AS WELL AS IN Build. Build already refuses a set ValidateOwnershipTimings rejects,
		// but that error arrives per generated controller at container start. Failing here, with the three
		// values named, tells an operator which one is wrong on the first pod rather than the fiftieth.
		if err := controller.ValidateOwnershipTimings(*leaseDuration, *leaseRenewDeadline, *leaseRetryPeriod); err != nil {
			log.Error(err, "The ownership Lease timings are not a set client-go accepts. Required: "+
				"lease-duration > lease-renew-deadline > lease-retry-period x 1.2. Leave all three unset "+
				"(or zero) to keep the defaults of 15s/10s/2s.",
				"leaseDuration", *leaseDuration, "renewDeadline", *leaseRenewDeadline, "retryPeriod", *leaseRetryPeriod)
			os.Exit(1)
		}
		log.Info("Ownership enabled", "lease", podNamespace+"/"+*leaseName, "identity", podName,
			"leaseDuration", *leaseDuration, "renewDeadline", *leaseRenewDeadline, "retryPeriod", *leaseRetryPeriod,
			"zeroMeansRuntimeDefault", true)
		opts = append(opts, builder.WithOwnership(podNamespace, *leaseName, podName))
		// ALWAYS PASSED, so the call site does not depend on the data: all-zero is exactly "keep the
		// runtime's defaults", which is what every deployment gets until an operator sets one.
		opts = append(opts, builder.WithOwnershipTimings(*leaseDuration, *leaseRenewDeadline, *leaseRetryPeriod))
	} else {
		log.Info("Ownership disabled: this controller does not hold a Lease, so concurrent writers are possible")
	}

	metricsServerBindAddress := ""
	if ptr.Deref(metricsServerPort, 0) != 0 {
		log.Info("Metrics server enabled", "bindAddress", fmt.Sprintf(":%d", *metricsServerPort))
		metricsServerBindAddress = fmt.Sprintf(":%d", *metricsServerPort)
		opts = append(opts, builder.WithMetrics(server.Options{
			BindAddress: metricsServerBindAddress,
		}))
	} else {
		log.Info("Metrics server disabled")
	}

	if *labelSelector != "" {
		if _, perr := labels.Parse(*labelSelector); perr != nil {
			log.Error(perr, "Parsing label selector.", "selector", *labelSelector)
			os.Exit(1)
		}
		opts = append(opts, builder.WithListWatcher(controller.ListWatcherConfiguration{
			LabelSelector: labelSelector,
		}))
		log.Info("Watching only the instances this version owns", "labelSelector", *labelSelector)
	}

	// THE CONFIRM-THE-NEGATIVE WINDOW (issue 987). It is a construction-time option, but its source --
	// the kind's absenceIsAuthoritative.after -- lives in the RestDefinition, which is otherwise read at
	// reconcile time. This process serves exactly ONE kind, so the definition is read ONCE here, for that
	// GroupVersionResource, and the value handed to Build.
	//
	// ZERO IS PASSED WHEN THERE IS NO BLOCK OR NO `after`, never a guessed number: the runtime reads zero
	// as its own 2m default and FAILS Build on a negative value or one above 24h. A failure to read the
	// definitions exits rather than falling back to zero, because zero would silently apply 2m to a kind
	// that may have declared longer, and too short is the dangerous direction. The option is always
	// passed, so the call site does not depend on the data.
	//
	// LIMIT: the window is fixed for the life of the process. Editing `after` is not seen until the
	// controller restarts, while the handler reads the block itself on every reconcile.
	gvr := schema.GroupVersionResource{
		Group:    *resourceGroup,
		Version:  *resourceVersion,
		Resource: *resourceName,
	}
	createRecoveryGrace, err := getter.RecoveryGracePeriod(ctx, swg, gvr)
	if err != nil {
		log.Error(err, "Reading the create-recovery grace period from the RestDefinition.")
		os.Exit(1)
	}
	opts = append(opts, builder.WithExternalCreateRecoveryGracePeriod(createRecoveryGrace))

	// THE DECLARED VERBS (#1012), read the same way and for the same reason: once, at startup, for the one
	// kind this process serves. The runtime asks the handler on EVERY pass, before its rate-limit gate, so
	// the answer must be held, not fetched. Without this call the handler declares nothing, the runtime
	// assumes every verb, and a kind with no update verb gets Update called (a nil return the runtime
	// reads as success) and a kind with no create verb fails in the client build. Nothing fails, which is
	// why TestMainHandsTheDeclaredVerbsToTheHandler asserts the call site.
	//
	// A definition that cannot be read exits rather than falling back to nil: nil lets the policy alone
	// authorise a verb the API may not declare. LIMIT: fixed for the life of the process, like the window.
	declaredVerbs, err := getter.DeclaredVerbs(ctx, swg, gvr)
	if err != nil {
		log.Error(err, "Reading the declared verbs from the RestDefinition.")
		os.Exit(1)
	}
	if h, ok := handler.(interface {
		SetDeclaredVerbs([]managementpolicy.Verb)
	}); ok {
		h.SetDeclaredVerbs(declaredVerbs)
	} else {
		log.Debug("The handler does not accept declared verbs; the runtime assumes every verb")
	}
	log.Info("Declared verbs", "verbs", declaredVerbs, "nilMeansNoVerbInformation", true)
	log.Info("Create-recovery grace period", "window", createRecoveryGrace, "zeroMeansRuntimeDefault", true)

	controller, err := builder.Build(ctx, builder.Configuration{
		Config:       cfg,
		GVR:          gvr,
		ProviderName: serviceName,
	}, opts...)
	if err != nil {
		log.Error(err, "Building controller.")
		os.Exit(1)
	}
	controller.SetExternalClient(handler)

	// THE READINESS ENDPOINT, started here because this is the first point where the controller's own
	// ReadyzCheck exists to serve. It runs in a goroutine because Run blocks, and a bind failure is
	// FATAL rather than logged: a readiness endpoint that silently failed to bind leaves the pod
	// reporting Ready on the very shape this exists to expose, which is worse than not having one.
	if *healthProbePort > 0 {
		addr := fmt.Sprintf(":%d", *healthProbePort)
		ln, lerr := health.Listen(addr)
		if lerr != nil {
			log.Error(lerr, "Binding the readiness endpoint.", "address", addr)
			os.Exit(1)
		}
		go func() {
			if herr := health.Serve(ctx, log, ln, controller.ReadyzCheck); herr != nil {
				log.Error(herr, "Readiness endpoint stopped.")
			}
		}()
	} else {
		log.Info("Readiness endpoint disabled", "flag", "health-probe-port")
	}

	err = controller.Run(ctx, *workers)
	if err != nil {
		log.Error(err, "Running controller.")
		// SEND WHAT IS QUEUED BEFORE EXITING, because os.Exit runs no deferred functions, so the deferred
		// flush above cannot cover this path. After the workers have started, the only error Run can
		// report is a lost ownership lease, which is an everyday event rather than a fault: the records
		// waiting here are already written and describe completed external writes, so they belong in the
		// trail whatever made the process stop.
		//
		// THIS DOES NOT EXTEND THE TIME THIS PROCESS MAY CHANGE ANYTHING. Run has already closed the
		// worker loop, shut the queue and cancelled the reconcile context before returning
		// ErrOwnershipLost, so no write can be in flight here; only sending continues, and only for
		// auditFlushLimit. That distinction is the whole reason this is safe to do while a successor may
		// already hold the lease.
		flushAudit()
		// AND THEN THE COUNTER ITSELF. flushAudit makes the audit queue write krateo.audit.queue.not_sent
		// for whatever it still could not send; that counter lives in the metrics provider, whose shutdown
		// is deferred and therefore never runs here. Without this call the queue reports the loss to a
		// provider that is then abandoned, so the one number that says HOW MANY records were lost does not
		// leave the process on the one path where records are most likely to be lost. The log line carried
		// the count already; this makes the metric agree with it.
		//
		// Strictly after flushAudit, never before: the count does not exist until the queue has given up.
		flushMetrics()
		os.Exit(1)
	}
}

// splitAllowlist turns the comma-separated flag into entries, dropping empties and trimming space.
//
// A comma is a safe separator here and that is a property of the values rather than a convention: an
// allowlist entry is host[:port] with an optional scheme prefix and an optional leading "*." label, and
// none of those can contain a comma. So there is no value a user could legitimately write that this
// splitting would corrupt -- which is the question to ask of any delimiter.
//
// An empty or whitespace-only flag yields nil rather than []string{""}, because a single empty entry
// would be rejected by hostpolicy.Parse and turn the DEFAULT configuration into a startup failure.
func splitAllowlist(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
