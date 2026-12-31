//go:build integration
// +build integration

package restResources

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/testutil/clusterguard"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"k8s.io/client-go/dynamic"

	"github.com/gobuffalo/flect"
	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"

	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/pluralizer"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"

	"github.com/krateo-platformops/plumbing/e2e"
	xenv "github.com/krateo-platformops/plumbing/env"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/kindnode"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/e2e-framework/klient/decoder"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/envfuncs"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/support/kind"
)

type FakePluralizer struct {
}

var _ pluralizer.PluralizerInterface = &FakePluralizer{}

func (p FakePluralizer) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{
		Group:    gvk.Group,
		Version:  gvk.Version,
		Resource: flect.Pluralize(strings.ToLower(gvk.Kind)),
	}, nil
}

var (
	testenv       env.Environment
	clusterName   string
	mockServerCmd *exec.Cmd
)

const (
	testdataPath  = "../../testdata"
	manifestsPath = "../../manifests"
	namespace     = "default"
	altNamespace  = "demo-system"
	wsUrl         = "http://localhost:30007"
)

// psField reads one ps field for a pid ("command=" or "ppid=").
func psField(pid, field string) string {
	out, err := exec.Command("ps", "-p", pid, "-o", field).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// portHolders returns the PIDs listening on port together with their command lines.
func portHolders(port int) map[string]string {
	out := map[string]string{}
	output, err := exec.Command("lsof", "-ti", fmt.Sprintf(":%d", port)).Output()
	if err != nil {
		return out // lsof exits non-zero when nothing holds the port
	}
	for _, pid := range strings.Fields(strings.TrimSpace(string(output))) {
		if c := psField(pid, "command="); c != "" {
			out[pid] = c
		}
	}
	return out
}

// isOurMockServer reports whether the process holding the port is a mock server this suite started.
//
// The old predicate was strings.Contains(cmdLine, "main"): too broad (any command line containing
// that substring was a kill candidate) and, as it turns out, too narrow for the process that actually
// matters. `go run internal/controllers/mockserver/main.go` compiles to the go-build cache and execs
// the result as a CHILD, and it is the child that binds the port. Its command line carries no hint of
// its origin -- it looks like:
//
//	/Users/<me>/Library/Caches/go-build/f7/f7968fa0…-d/main
//
// so the only reliable signals are the go-build cache path itself, or the PARENT's command line,
// which is still the readable `go run …/mockserver/main.go`. Checking both is what makes an orphan
// from an interrupted run recognisable; matching on neither is why the port was never reclaimed.
func isOurMockServer(pid, cmdLine string) bool {
	if strings.Contains(cmdLine, "mockserver") {
		return true
	}
	if strings.Contains(cmdLine, "/go-build/") && strings.HasSuffix(cmdLine, "/main") {
		return true
	}
	if ppid := psField(pid, "ppid="); ppid != "" && ppid != "1" {
		if strings.Contains(psField(ppid, "command="), "mockserver") {
			return true
		}
	}
	return false
}

// reclaimPort kills mock servers left behind by an interrupted run and reports whether the port ended
// up free. It deliberately refuses to kill anything it cannot identify as ours -- Docker, a database,
// a colleague's server -- and says so, rather than guessing.
func reclaimPort(port int) error {
	for pid, cmdLine := range portHolders(port) {
		if !isOurMockServer(pid, cmdLine) {
			return fmt.Errorf("port %d is held by PID %s which is NOT a mock server from this suite (%s); "+
				"refusing to kill it -- free the port or stop that process", port, pid, cmdLine)
		}
		// Kill the whole process group: `go run` leaves the compiled child behind otherwise.
		if p, err := strconv.Atoi(pid); err == nil {
			if pgid, gerr := syscall.Getpgid(p); gerr == nil {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	}

	// Killing is asynchronous; wait briefly for the socket to be released.
	for i := 0; i < 20; i++ {
		if len(portHolders(port)) == 0 {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	if h := portHolders(port); len(h) > 0 {
		return fmt.Errorf("port %d still held after kill: %v", port, h)
	}
	return nil
}

func startMockServer() error {
	// Reclaim the port from a mock server left behind by an interrupted run. Failing here is
	// deliberate: continuing into the health-check loop below produces a 30-second wait followed by a
	// cascade of "connection refused" assertion failures that name neither the port nor the cause.
	if err := reclaimPort(30007); err != nil {
		return fmt.Errorf("cannot start mock server: %w", err)
	}

	// Avvia il mock server come processo separato
	mockServerCmd = exec.Command("go", "run", "internal/controllers/mockserver/main.go")
	// Own process group, so stopMockServer can kill `go run` AND the compiled child it execs.
	// Without this the child outlives the suite and holds :30007 against the next run.
	mockServerCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Redirect output per debug in un file di log
	logFile, err := os.Create("mockserver.log")
	if err != nil {
		return fmt.Errorf("failed to create log file: %w", err)
	}
	mockServerCmd.Stdout = logFile
	mockServerCmd.Stderr = logFile
	mockServerCmd.Dir = "../.." // Vai alla root del progetto

	if err := mockServerCmd.Start(); err != nil {
		return fmt.Errorf("failed to start mock server: %w", err)
	}

	// Aspetta che il server sia pronto
	for i := 0; i < 30; i++ {
		resp, err := http.Get("http://localhost:30007/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(time.Second)
	}

	// Surface WHY it did not come up. The reason is in mockserver.log -- typically
	// "listen tcp :30007: bind: address already in use" -- and without it the failure presents as
	// unrelated connection errors in whichever test runs first.
	tail := ""
	if b, rerr := os.ReadFile("mockserver.log"); rerr == nil {
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) > 6 {
			lines = lines[len(lines)-6:]
		}
		tail = "\n  mockserver.log:\n    " + strings.Join(lines, "\n    ")
	}
	stopMockServer()
	return fmt.Errorf("mock server did not become healthy on :30007 within 30s%s", tail)
}

func stopMockServer() {
	if mockServerCmd != nil && mockServerCmd.Process != nil {
		// Signal the process GROUP: `go run` forwards nothing to the child it execs, so signalling
		// only the parent leaves the actual listener alive holding :30007.
		if pgid, err := syscall.Getpgid(mockServerCmd.Process.Pid); err == nil {
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
		} else {
			mockServerCmd.Process.Signal(syscall.SIGTERM)
		}

		// Aspetta un po'
		done := make(chan error, 1)
		go func() {
			done <- mockServerCmd.Wait()
		}()

		select {
		case <-done:
			// Processo terminato correttamente
		case <-time.After(2 * time.Second):
			// Timeout, forza il kill -- again on the whole group.
			if pgid, err := syscall.Getpgid(mockServerCmd.Process.Pid); err == nil {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
			mockServerCmd.Process.Kill()
			mockServerCmd.Wait()
		}

		mockServerCmd = nil
	}

	// Cleanup finale per essere sicuri
	if err := reclaimPort(30007); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
}

// recordedLogs captures every message the handler emits, so a test can assert WHICH branch decided an
// outcome rather than only what the outcome was. Several delete branches reach the same release/hold
// decision for different reasons -- that is exactly how #218 stayed green for ten releases, with the
// predicate dead and the fallback quietly producing the right answer.
var recordedLogs []string

// teeLogger forwards to the real logger and records the message. WithValues/WithName must keep teeing,
// or everything logged after the handler decorates its logger disappears from the record.
type teeLogger struct{ inner logging.Logger }

func (l teeLogger) Info(msg string, kv ...any) {
	recordedLogs = append(recordedLogs, msg)
	l.inner.Info(msg, kv...)
}
func (l teeLogger) Debug(msg string, kv ...any) {
	recordedLogs = append(recordedLogs, msg)
	l.inner.Debug(msg, kv...)
}
func (l teeLogger) Warn(msg string, kv ...any) {
	recordedLogs = append(recordedLogs, msg)
	l.inner.Warn(msg, kv...)
}
func (l teeLogger) Error(err error, msg string, kv ...any) {
	recordedLogs = append(recordedLogs, msg)
	l.inner.Error(err, msg, kv...)
}
func (l teeLogger) WithValues(kv ...any) logging.Logger {
	return teeLogger{inner: l.inner.WithValues(kv...)}
}
func (l teeLogger) WithName(n string) logging.Logger { return teeLogger{inner: l.inner.WithName(n)} }

// loggedAny reports whether any recorded message contains one of these fragments.
func loggedAny(fragments ...string) bool {
	for _, m := range recordedLogs {
		for _, f := range fragments {
			if strings.Contains(m, f) {
				return true
			}
		}
	}
	return false
}

// dispatchGVR is the generated group/version/resource for the dispatch sample. v1-0 rather than
// v1alpha1 because a resource CRD's version is derived from the OAS document's info.version
// ("1.0" -> "v1-0"); only the Configuration CRD is always v1alpha1.
var dispatchGVR = schema.GroupVersionResource{
	Group:    "sample.krateo.io",
	Version:  "v1-0",
	Resource: "dispatchsamples",
}

// resetDispatchMock configures the mock vendor and clears any runs from a previous case.
func resetDispatchMock(t *testing.T, payload string) {
	t.Helper()
	resp, err := http.Post("http://localhost:30007/admin/config", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("configuring the dispatch mock: %v", err)
	}
	defer resp.Body.Close()
}

// configureMock posts a behaviour payload to the mock vendor. Package-level because more than one Assess
// needs it; DeleteRuleMatrix has its own closure from before this existed.
func configureMock(t *testing.T, payload string) {
	t.Helper()
	resp, err := http.Post("http://localhost:30007/admin/config", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("configuring the mock: %v", err)
	}
	defer resp.Body.Close()
}

// vendorOperationPolls asks the VENDOR how many times it was polled for an operation. The CR cannot
// answer this: it shows the outcome, not whether the controller actually polled to reach it. A test that
// only checked the outcome would pass against a controller that reported success on the first look.
func vendorOperationPolls(t *testing.T, opID string) int {
	t.Helper()
	resp, err := http.Get("http://localhost:30007/admin/operation-polls/" + opID)
	if err != nil {
		t.Fatalf("reading the operation poll count: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Polls int `json:"polls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding the operation poll count: %v", err)
	}
	return out.Polls
}

// vendorHas asks the VENDOR whether a resource exists, rather than asking the controller whether it
// thinks it created one. Those are different questions and only the first is ground truth.
func vendorHas(t *testing.T, id string) bool {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://localhost:30007/resource/"+id, nil)
	req.Header.Set("Authorization", "Bearer test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// readyCondition returns the Ready condition's reason and message, or empty strings when absent.
func readyCondition(t *testing.T, u *unstructured.Unstructured) (string, string) {
	t.Helper()
	conds, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil || !found {
		return "", ""
	}
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if m["type"] == "Ready" {
			reason, _ := m["reason"].(string)
			msg, _ := m["message"].(string)
			return reason, msg
		}
	}
	return "", ""
}

// mustGet re-reads the CR. Every handler call is given a FRESH object because the handlers patch
// annotations and write status, so a stale copy means a 409 -- the same reason handleObserve and
// handleUpdate each fetch their own copy in the runtime rather than passing one along.
func mustGet(ctx context.Context, t *testing.T, k dynamic.ResourceInterface, name string) *unstructured.Unstructured {
	t.Helper()
	u, err := k.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting %s: %v", name, err)
	}
	return u
}

// dispatchCount asks the VENDOR how many triggers it received. Asserting on the CR's annotations
// alone cannot distinguish "fired once" from "fired twice and recorded once", which is the failure
// that actually matters: the trigger is not idempotent on the vendor side.
func dispatchCount(t *testing.T) int {
	t.Helper()
	resp, err := http.Get("http://localhost:30007/admin/dispatch-count")
	if err != nil {
		t.Fatalf("reading the dispatch count: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		DispatchCount int `json:"dispatchCount"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding the dispatch count: %v", err)
	}
	return out.DispatchCount
}

var lookupGVR = schema.GroupVersionResource{
	Group:    "sample.krateo.io",
	Version:  "v1-0",
	Resource: "lookupsamples",
}

// lookupState asks the VENDOR what it saw: how many times each lookup endpoint was hit, and the raw body
// the create received.
//
// Both halves matter and neither can be got from the CR. The call counts are the only way to prove a
// guarded-off lookup did NOT run -- a CR reaching Ready says nothing either way -- and the raw body is the
// only way to prove the RESOLVED value actually reached the API rather than being recorded in status and
// dropped on the way out.
func lookupState(t *testing.T) (map[string]int, map[string]interface{}) {
	t.Helper()
	resp, err := http.Get("http://localhost:30007/admin/lookup-calls")
	if err != nil {
		t.Fatalf("reading the lookup call counts: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Calls       map[string]int         `json:"calls"`
		LastRefBody map[string]interface{} `json:"lastRefBody"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding the lookup call counts: %v", err)
	}
	return out.Calls, out.LastRefBody
}

func TestMain(m *testing.M) {
	// Only CI provisions kind. See internal/testutil/clusterguard.
	clusterguard.RequireProvisioningAllowed("internal/controllers")

	xenv.SetTestMode(true)

	clusterName = "krateo-rest-resources-test"
	testenv = env.New()

	testenv.Setup(
		// Remove a cluster left behind by an interrupted run before creating ours. Finish() -- which
		// stops the mock server and destroys the cluster -- does not execute when the process is
		// killed, so both leak, and the next run inherits them. The name is specific to this suite,
		// so deleting it cannot disturb a cluster anyone is using for something else.
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			out, err := exec.Command("kind", "get", "clusters").Output()
			if err != nil {
				return ctx, nil // kind not on PATH is the provider's problem to report, not ours
			}
			for _, c := range strings.Fields(string(out)) {
				if c == clusterName {
					fmt.Fprintf(os.Stderr, "removing leftover kind cluster %q from a previous run\n", clusterName)
					_ = exec.Command("kind", "delete", "cluster", "--name", clusterName).Run()
				}
			}
			return ctx, nil
		},
		envfuncs.CreateClusterWithOpts(kind.NewProvider(), clusterName, kind.WithImage(kindnode.Image())),
		e2e.CreateNamespace(namespace),
		e2e.CreateNamespace(altNamespace),

		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			if err := startMockServer(); err != nil {
				return ctx, err
			}

			time.Sleep(2 * time.Second)

			return ctx, nil
		},
	).Finish(
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			stopMockServer()
			return ctx, nil
		},
		envfuncs.DestroyCluster(clusterName),
	)

	os.Exit(testenv.Run(m))
}

func TestController(t *testing.T) {
	t.Attr("okf-feature", "resource-lifecycle")
	var handler controller.ExternalClient
	var cli dynamic.Interface
	f := features.New("Setup").
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			r, err := resources.New(cfg.Client().RESTConfig())
			if err != nil {
				t.Error("Creating resource client.", "error", err)
				return ctx
			}

			cli = dynamic.NewForConfigOrDie(cfg.Client().RESTConfig())

			err = decoder.ApplyWithManifestDir(ctx, r, filepath.Join(testdataPath, "crds"), "*.yaml", nil)
			if err != nil {
				t.Error("Applying crds manifests.", "error", err)
				return ctx
			}

			time.Sleep(2 * time.Second)

			err = decoder.ApplyWithManifestDir(ctx, r, filepath.Join(testdataPath, "rest"), "*.yaml", nil)
			if err != nil {
				t.Error("Applying rest manifests.", "error", err)
				return ctx
			}

			// Read OAS from the cm folder and put in a ConfigMap
			b, err := os.ReadFile(filepath.Join(testdataPath, "restdefinitions", "cm", "oas.yaml"))
			if err != nil {
				t.Error("Reading OAS file.", "error", err)
				return ctx
			}

			cm := corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sample",
					Namespace: altNamespace,
				},
				Data: map[string]string{
					"openapi.yaml": string(b),
				},
			}
			err = r.Create(ctx, &cm)
			if err != nil {
				t.Error("Creating ConfigMap with OAS.", "error", err)
				return ctx
			}

			// The SECOND document, for the per-verb oasPath case (#220). It declares POST /v2/resource and
			// nothing else, so a resource whose create verb points here can only be created if that verb is
			// executed against the document it declares.
			b2, err := os.ReadFile(filepath.Join(testdataPath, "restdefinitions", "cm", "oas2.yaml"))
			if err != nil {
				t.Error("Reading the second OAS file.", "error", err)
				return ctx
			}
			cm2 := corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "sample-v2", Namespace: altNamespace},
				Data:       map[string]string{"openapi.yaml": string(b2)},
			}
			if err := r.Create(ctx, &cm2); err != nil {
				t.Error("Creating the second ConfigMap with OAS.", "error", err)
				return ctx
			}

			err = decoder.ApplyWithManifestDir(ctx, r, filepath.Join(testdataPath, "restdefinitions"), "*.yaml", nil)
			if err != nil {
				t.Error("Applying restdefinition manifests.", "error", err)
				return ctx
			}

			zl := zap.New(zap.UseDevMode(true))
			log := logging.NewLogrLogger(zl.WithName("rest-controller-test"))

			pluralizer := &FakePluralizer{}

			var swg getter.Getter
			swg, err = getter.Dynamic(cfg.Client().RESTConfig(), pluralizer)
			if err != nil {
				log.Debug("Creating chart url info getter.", "error", err)
			}

			// resourcePlural "" ON PURPOSE. A real process serves ONE kind, named by its -resource flag;
			// this harness drives samples, dispatchsamples and lookupsamples through a SINGLE handler, so
			// no one plural is true for every record it emits. Empty makes Emit omit the key and mark the
			// record, which is accurate here; naming "samples" would mislabel every dispatch record.
			// Conformance of the key itself is asserted in audit_conformance_test.go, which builds a
			// handler per shape.
			handler = NewHandler(cfg.Client().RESTConfig(), teeLogger{inner: log}, swg, pluralizer, true, hostpolicy.Config{}, "")

			return ctx
		}).
		// Test operazione Create
		Assess("Create", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			configPayload := `{"authFailures": false}`
			_, err := http.Post("http://localhost:30007/admin/config", "application/json",
				strings.NewReader(configPayload))
			if err != nil {
				t.Error("Resetting auth config", "error", err)
				return ctx
			}
			resourceName := "sample-1"
			k := cli.Resource(schema.GroupVersionResource{
				Group:    "sample.krateo.io",
				Version:  "v1alpha1",
				Resource: "samples",
			}).Namespace(namespace)

			u, err := k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Getting Rest Resource.", "error", err)
				return ctx
			}

			obs, err := handler.Observe(ctx, u)
			if err != nil {
				t.Error("Error during initial observe", "error", err)
				return ctx
			}

			if obs.ResourceExists {
				t.Error("Resource should not exist initially")
				return ctx
			}

			u, err = k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Error getting resource for create test", "error", err)
				return ctx
			}
			// Crea la risorsa
			err = handler.Create(ctx, u)
			if err != nil {
				t.Error("Error creating resource", "error", err)
				return ctx
			}

			u, err = k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Error getting resource after create", "error", err)
				return ctx
			}

			// Verifica che la risorsa sia stata creata
			time.Sleep(1 * time.Second) // Piccola pausa per la propagazione
			obs, err = handler.Observe(ctx, u)
			if err != nil {
				t.Error("Error observing after create", "error", err)
				return ctx
			}

			if !obs.ResourceExists {
				t.Error("Resource should exist after creation")
				return ctx
			}

			if obs.ResourceUpToDate {
				t.Log("Resource is up to date after creation")
			}

			return ctx
		}).
		Assess("AsyncCreate", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			var resourceNames []string
			resourceNames = append(resourceNames, "sample-async-1", "sample-async-get")

			// Configure the mock server to simulate async creation
			configPayload := `{"asyncOperations": true}`
			_, err := http.Post("http://localhost:30007/admin/config", "application/json",
				strings.NewReader(configPayload))
			if err != nil {
				t.Error("Configuring mock server for async create", "error", err)
				return ctx
			}

			for _, resourceName := range resourceNames {
				k := cli.Resource(schema.GroupVersionResource{
					Group:    "sample.krateo.io",
					Version:  "v1alpha1",
					Resource: "samples",
				}).Namespace(namespace)

				u, err := k.Get(ctx, resourceName, metav1.GetOptions{})
				if err != nil {
					t.Error("Getting Rest Resource.", "error", err)
					return ctx
				}

				obs, err := handler.Observe(ctx, u)
				if err != nil {
					t.Error("Error during initial observe", "error", err)
					return ctx
				}

				if obs.ResourceExists {
					t.Error("Resource should not exist initially")
					return ctx
				}

				// Trigger async create
				err = handler.Create(ctx, u)
				if err != nil {
					t.Error("Error creating resource", "error", err)
					return ctx
				}

				// Poll for resource existence (simulate async propagation)
				var found bool
				for i := 0; i < 10; i++ {
					if i == 5 {
						configPayload := `{"completePendingAsync": true}`
						_, err := http.Post("http://localhost:30007/admin/config", "application/json",
							strings.NewReader(configPayload))
						if err != nil {
							t.Error("Configuring mock server for async create", "error", err)
							return ctx
						}
					}

					time.Sleep(1 * time.Second)
					u, err = k.Get(ctx, resourceName, metav1.GetOptions{})
					if err != nil {
						t.Error("Error getting resource after async create", "error", err)
						return ctx
					}
					obs, err = handler.Observe(ctx, u)

					u, err = k.Get(ctx, resourceName, metav1.GetOptions{})
					if err != nil {
						t.Error("Error getting resource after async create", "error", err)
						return ctx
					}
					if unstructuredtools.IsConditionSet(u, customcondition.Pending()) {
						t.Log("Resource is still pending, waiting for async creation to complete")
						continue
					} else if unstructuredtools.IsConditionSet(u, condition.Available()) {
						found = true
						t.Log("Resource is now available after async creation")
						break
					}

				}
				if !found {
					t.Error("Resource was not created asynchronously within timeout")
					return ctx
				}

				if !obs.ResourceUpToDate {
					t.Error("Resource should be up to date after async creation")
				}
			}

			// Reset mock server config if needed
			configPayload = `{"asyncOperations": false}`
			http.Post("http://localhost:30007/admin/config", "application/json", strings.NewReader(configPayload))

			return ctx
		}).
		Assess("AlreadyExists", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			resourceName := "sample-1-already-exists"
			k := cli.Resource(schema.GroupVersionResource{
				Group:    "sample.krateo.io",
				Version:  "v1alpha1",
				Resource: "samples",
			}).Namespace(namespace)

			u, err := k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Error getting resource for already exists test", "error", err)
				return ctx
			}

			obs, err := handler.Observe(ctx, u)
			if err != nil {
				t.Error("Error during initial observe", "error", err)
				return ctx
			}

			if !obs.ResourceExists {
				t.Error("Resource should exist initially")
				return ctx
			}

			if !obs.ResourceUpToDate {
				t.Error("Resource should be up to date initially")
				return ctx
			}
			ok, err := unstructuredtools.IsAvailable(u)
			if err != nil {
				t.Error("Error checking if resource is available", "error", err)
			}
			if !ok {
				t.Error("Resource should be available initially")
			}

			// Issue 466: the up-to-date pass must have stamped status.observedGeneration with the
			// generation, read back from the apiserver (Observe's own copy is not `u`).
			stamped, err := k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Error re-reading resource for the observedGeneration check", "error", err)
				return ctx
			}
			gotOG, foundOG, _ := unstructured.NestedInt64(stamped.Object, "status", "observedGeneration")
			if !foundOG || gotOG != stamped.GetGeneration() {
				t.Errorf("status.observedGeneration = %d (found=%v), want metadata.generation %d",
					gotOG, foundOG, stamped.GetGeneration())
			}

			return ctx
		}).
		Assess("Update", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			resourceName := "sample-1"
			k := cli.Resource(schema.GroupVersionResource{
				Group:    "sample.krateo.io",
				Version:  "v1alpha1",
				Resource: "samples",
			}).Namespace(namespace)
			u, err := k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Error getting resource for update test", "error", err)
				return ctx
			}

			// Edit the resource
			u.Object["spec"].(map[string]interface{})["description"] = "Updated description"
			// Apply the update on the cluster
			u, err = k.Update(ctx, u, metav1.UpdateOptions{})
			if err != nil {
				t.Error("Error applying update to resource", "error", err)
				return ctx
			}

			// Observe the resource. We expect it to exist but not be up to date
			obs, err := handler.Observe(ctx, u)
			if err != nil {
				t.Error("Error observing resource after update", "error", err)
				return ctx
			}
			if !obs.ResourceExists {
				t.Error("Resource should exist after update")
				return ctx
			}
			if obs.ResourceUpToDate {
				t.Error("Resource should not be up to date after edit")
				return ctx
			}

			// Re-read before updating, which is what the controller does: the runtime fetches the
			// object again in handleUpdate rather than passing on the one Observe was given. It matters
			// now that Observe PERSISTS its drift finding (#213) -- the annotation and condition it
			// writes bump resourceVersion, so reusing the pre-Observe object here fails with a conflict
			// against a controller that is behaving correctly.
			u, err = k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Error getting resource before update", "error", err)
				return ctx
			}

			err = handler.Update(ctx, u)
			if err != nil {
				t.Error("Error updating resource", "error", err)
				return ctx
			}

			u, err = k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Error getting resource after update", "error", err)
				return ctx
			}

			time.Sleep(1 * time.Second)
			obs, err = handler.Observe(ctx, u)
			if err != nil {
				t.Error("Error observing after update", "error", err)
				return ctx
			}

			if !obs.ResourceExists {
				t.Error("Resource should exist after update")
				return ctx
			}
			if !obs.ResourceUpToDate {
				t.Error("Resource should be up to date after update")
			}
			t.Log("Resource is up to date after update")

			return ctx
		}).
		// Test operazione Delete
		Assess("Delete", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			resourceName := "sample-1"
			k := cli.Resource(schema.GroupVersionResource{
				Group:    "sample.krateo.io",
				Version:  "v1alpha1",
				Resource: "samples",
			}).Namespace(namespace)

			u, err := k.Get(ctx, resourceName, metav1.GetOptions{})
			if err != nil {
				t.Error("Error getting resource for delete test", "error", err)
				return ctx
			}

			// Delete the resource
			err = handler.Delete(ctx, u)
			if err != nil {
				t.Error("Error deleting resource", "error", err)
			}

			// curl to check if the resource is deleted
			req, err := http.NewRequest("GET", "http://localhost:30007/resource/sample-1", nil)
			if err != nil {
				t.Error("Error creating HTTP request for resource deletion check", "error", err)
			} else {
				req.Header.Set("Authorization", "Bearer test")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error("Error checking resource deletion via HTTP", "error", err)
				}

				if resp.StatusCode != http.StatusNotFound {
					t.Error("Resource should be deleted, expected 404 but got", resp.StatusCode)
				}
				if resp.StatusCode != http.StatusNotFound {
					t.Error("Resource should be deleted, expected 404 but got", resp.StatusCode)
				}
			}

			return ctx
		}).
		// A native DELETE that returns 2xx means the deletion was REQUESTED, not that it completed. An API
		// deleting asynchronously with no pollable operation in its OAS answers 204 immediately and keeps
		// the resource around. Releasing the finalizer on that response makes the CR vanish while the
		// resource still exists, and if the deletion then fails there is nothing left to retry -- the
		// resource is orphaned silently, and for billable kinds indefinitely (#77).
		//
		// Delete must therefore hold the finalizer (return an error) while the resource is still
		// observable, exactly as the RESTAction delete branch already does.
		Assess("DeleteHoldsFinalizerWhileResourceLingers", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			// Recreate the resource directly on the API, then make DELETE report success without
			// actually removing it.
			body := `{"name":"linger-1","id":"linger-1","description":"still deleting"}`
			creq, _ := http.NewRequest("POST", "http://localhost:30007/resource", strings.NewReader(body))
			creq.Header.Set("Authorization", "Bearer test")
			creq.Header.Set("Content-Type", "application/json")
			cresp, cerr := http.DefaultClient.Do(creq)
			if cerr != nil {
				t.Error("Error seeding lingering resource", "error", cerr)
				return ctx
			}
			cresp.Body.Close()

			if _, err := http.Post("http://localhost:30007/admin/config", "application/json",
				strings.NewReader(`{"lingerOnDelete": true}`)); err != nil {
				t.Error("Error configuring mock server for lingering delete", "error", err)
				return ctx
			}
			defer func() {
				http.Post("http://localhost:30007/admin/config", "application/json",
					strings.NewReader(`{"lingerOnDelete": false}`))
			}()

			u := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "sample.krateo.io/v1alpha1",
				"kind":       "Sample",
				"metadata": map[string]interface{}{
					"name":      "linger-1",
					"namespace": namespace,
				},
				"spec": map[string]interface{}{
					"name": "linger-1",
					"configurationRef": map[string]interface{}{
						"name":      "my-sample-config",
						"namespace": namespace,
					},
				},
				"status": map[string]interface{}{
					"id": "linger-1",
				},
			}}

			err := handler.Delete(ctx, u)
			if err == nil {
				t.Error("Delete must NOT report success while the external resource is still present: " +
					"releasing the finalizer here orphans the resource with nothing left to retry (#77)")
			} else if !strings.Contains(err.Error(), "still present") {
				// Assert the SPECIFIC failure. A bare err != nil is satisfied by any unrelated error
				// (a missing configurationRef, say), which would make this test pass while never
				// reaching the delete path at all.
				t.Errorf("Delete failed for the wrong reason, so this test did not exercise #77: %v", err)
			} else {
				t.Log("Delete correctly held the finalizer while the resource lingered:", err)
			}

			return ctx
		}).
		// A second Delete must also succeed. On an API that deletes asynchronously the finalizer is held
		// until the resource is verified gone (#77), so Delete is retried -- and every retry after the
		// first DELETE took effect gets a 404, because the resource is already gone. Returning that as an
		// error means the finalizer never releases and the CR hangs in Deleting forever, which made
		// resources undeletable through Kubernetes on 0.22.1 (#98). 404 is the success condition here.
		Assess("DeleteIsIdempotentWhenAlreadyGone", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			body := `{"name":"gone-1","id":"gone-1","description":"to be deleted twice"}`
			creq, _ := http.NewRequest("POST", "http://localhost:30007/resource", strings.NewReader(body))
			creq.Header.Set("Authorization", "Bearer test")
			creq.Header.Set("Content-Type", "application/json")
			if cresp, cerr := http.DefaultClient.Do(creq); cerr != nil {
				t.Error("Error seeding resource", "error", cerr)
				return ctx
			} else {
				cresp.Body.Close()
			}

			u := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "sample.krateo.io/v1alpha1",
				"kind":       "Sample",
				"metadata": map[string]interface{}{
					"name":      "gone-1",
					"namespace": namespace,
				},
				"spec": map[string]interface{}{
					"name": "gone-1",
					"configurationRef": map[string]interface{}{
						"name":      "my-sample-config",
						"namespace": namespace,
					},
				},
				"status": map[string]interface{}{
					"id": "gone-1",
				},
			}}

			if err := handler.Delete(ctx, u); err != nil {
				t.Errorf("first Delete should succeed: %v", err)
				return ctx
			}

			// The retry. Before the fix this returned "unexpected status: 404" forever.
			if err := handler.Delete(ctx, u); err != nil {
				t.Errorf("second Delete on an already-absent resource must succeed -- a 404 here is the "+
					"resource being gone, and returning it as an error strands the finalizer (#98): %v", err)
			} else {
				t.Log("Delete is idempotent: a 404 on an already-deleted resource released the finalizer")
			}

			return ctx
		}).
		// An API may answer a DELETE with an error for a resource it has ALREADY removed. Aruba
		// security/Kms returns 400 "Some kms keys are not deleted" while a direct GET returns 404.
		// The delete status code is a proxy; the observe verb is the ground truth, and returning the
		// error without consulting it left the CR in Deleting forever (#101).
		//
		// Only an affirmative, VERIFIED absence releases: where there is no get verb to ask, the
		// original delete error stands, because "could not check" must not become "assume gone". That
		// branch is not covered here -- it needs a RestDefinition fixture with no get verb -- so it
		// rests on code inspection rather than on this test.
		Assess("DeleteReleasesWhenErrorButResourceVerifiablyGone", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			body := `{"name":"kms-1","id":"kms-1","description":"delete errors but removes"}`
			creq, _ := http.NewRequest("POST", "http://localhost:30007/resource", strings.NewReader(body))
			creq.Header.Set("Authorization", "Bearer test")
			creq.Header.Set("Content-Type", "application/json")
			if cresp, cerr := http.DefaultClient.Do(creq); cerr != nil {
				t.Error("Error seeding resource", "error", cerr)
				return ctx
			} else {
				cresp.Body.Close()
			}

			if _, err := http.Post("http://localhost:30007/admin/config", "application/json",
				strings.NewReader(`{"deleteErrorsButRemoves": true}`)); err != nil {
				t.Error("Error configuring mock server", "error", err)
				return ctx
			}
			defer func() {
				http.Post("http://localhost:30007/admin/config", "application/json",
					strings.NewReader(`{"deleteErrorsButRemoves": false}`))
			}()

			u := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "sample.krateo.io/v1alpha1",
				"kind":       "Sample",
				"metadata":   map[string]interface{}{"name": "kms-1", "namespace": namespace},
				"spec": map[string]interface{}{
					"name": "kms-1",
					"configurationRef": map[string]interface{}{
						"name":      "my-sample-config",
						"namespace": namespace,
					},
				},
				"status": map[string]interface{}{"id": "kms-1"},
			}}

			if err := handler.Delete(ctx, u); err != nil {
				t.Errorf("Delete must release the finalizer when the DELETE errored but the resource is "+
					"verifiably absent -- holding it strands the CR in Deleting forever (#101): %v", err)
			} else {
				t.Log("Delete released the finalizer despite the delete error, because the resource is verifiably gone")
			}

			// Confirm the resource really was removed, so this tests the intended path and not a
			// vacuous success against a resource that never existed.
			req, _ := http.NewRequest("GET", "http://localhost:30007/resource/kms-1", nil)
			req.Header.Set("Authorization", "Bearer test")
			if resp, rerr := http.DefaultClient.Do(req); rerr == nil {
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusNotFound {
					t.Errorf("precondition: resource should be gone, got %d", resp.StatusCode)
				}
			}

			return ctx
		}).
		// THE DELETE RULE, as a matrix rather than one case per past incident.
		//
		// Three bugs on this path (#77, #98, #101) were the same defect: a branch that decided the
		// finalizer's fate before consulting whether the resource was actually gone. Each fix moved that
		// check one branch earlier, and each was written with a test for its own symptom. Tested per
		// symptom, the next uncovered branch is invisible -- which is why there was a third.
		//
		// The rule that holds is: the finalizer releases when the resource is OBSERVABLY GONE, whatever
		// the delete call said -- with one inversion, that where absence cannot be established the delete
		// result governs and an error means retry, never "assume gone" (#77's orphan).
		//
		// So the axes are {delete outcome} x {resource actually present} x {verifiable}, and this table
		// is the contract. A new delete behaviour should add a row here, not a bespoke Assess block.
		Assess("DeleteRuleMatrix", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			seed := func(id string) {
				body := fmt.Sprintf(`{"name":%q,"id":%q,"description":"matrix"}`, id, id)
				req, _ := http.NewRequest("POST", "http://localhost:30007/resource", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer test")
				req.Header.Set("Content-Type", "application/json")
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}
			configure := func(payload string) {
				http.Post("http://localhost:30007/admin/config", "application/json", strings.NewReader(payload))
			}
			present := func(id string) bool {
				req, _ := http.NewRequest("GET", "http://localhost:30007/resource/"+id, nil)
				req.Header.Set("Authorization", "Bearer test")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				return resp.StatusCode == http.StatusOK
			}
			cr := func(kind, id string) *unstructured.Unstructured {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "sample.krateo.io/v1alpha1",
					"kind":       kind,
					"metadata":   map[string]interface{}{"name": id, "namespace": namespace},
					"spec": map[string]interface{}{
						"name": id,
						"configurationRef": map[string]interface{}{
							// Each kind resolves its own <Kind>Configuration, so the no-get fixture
							// needs its own instance -- pointing at my-sample-config would fail at
							// client-info resolution and hold the finalizer for the wrong reason.
							"name": map[string]string{
								"Sample":          "my-sample-config",
								"Nogetsample":     "my-noget-config",
								"Tombstonesample": "my-tombstone-config",
							}[kind],
							"namespace": namespace,
						},
					},
					"status": map[string]interface{}{"id": id},
				}}
			}

			cases := []struct {
				name        string
				kind        string // Sample = verifiable (has get); Nogetsample = unverifiable
				id          string
				seedFirst   bool
				serverCfg   string
				wantRelease bool // true => Delete returns nil and the finalizer is released
				// wantFetchable asks the VENDOR, not the controller: does a plain authenticated GET still
				// answer 200 for this id after the delete? This is the only column that can catch a release
				// that orphaned a live resource (#77), because `released` is the controller's own report and
				// a wrong controller reports it confidently. Note the tombstone row: a tombstone API answers
				// 200 for a deleted record, so raw fetchability is deliberately NOT a synonym for presence
				// there -- which is the whole reason notFoundBody exists.
				wantFetchable bool
				// wantVerified asks HOW the decision was reached: true when the observe verb established the
				// answer, false when it fell through to "the delete result is the only signal there is".
				// Without this a dead predicate reaching the right outcome by fallback is invisible, which is
				// precisely what happened for ten releases (#218).
				wantVerified bool
				why          string
			}{
				{
					name: "success/gone/verifiable", kind: "Sample", id: "mx-a", seedFirst: true,
					serverCfg:   `{"lingerOnDelete": false, "deleteErrorsButRemoves": false}`,
					wantRelease: true, wantFetchable: false, wantVerified: true,
					why: "the ordinary case",
				},
				{
					name: "success/still-present/verifiable", kind: "Sample", id: "mx-b", seedFirst: true,
					serverCfg:   `{"lingerOnDelete": true}`,
					wantRelease: false, wantFetchable: true, wantVerified: true,
					why: "#77: a 2xx means requested, not completed -- releasing here orphans it",
				},
				{
					name: "404/gone/verifiable", kind: "Sample", id: "mx-c", seedFirst: false,
					serverCfg:   `{"lingerOnDelete": false, "deleteErrorsButRemoves": false}`,
					wantRelease: true, wantFetchable: false, wantVerified: true,
					why: "#98: 404 IS the success condition; every retry after a real delete hits this",
				},
				{
					name: "error/gone/verifiable", kind: "Sample", id: "mx-d", seedFirst: true,
					serverCfg:   `{"deleteErrorsButRemoves": true}`,
					wantRelease: true, wantFetchable: false, wantVerified: true,
					why: "#101: the observe verb outranks the delete status code",
				},
				{
					// #111: the get answers 200 with a tombstone. The status code says present, notFoundBody
					// says absent, and notFoundBody wins -- otherwise a soft-deleting API wedges its CR in
					// Deleting forever. Observe already resolved absence this way; the delete probe did not.
					name: "success/200-tombstone/verifiable", kind: "Tombstonesample", id: "mx-f", seedFirst: true,
					serverCfg:   `{"tombstoneOnDelete": true}`,
					wantRelease: true, wantFetchable: true, wantVerified: true,
					why: "#111: a 200 tombstone is absence, not presence",
				},
				{
					name: "error/still-present/unverifiable", kind: "Nogetsample", id: "mx-e", seedFirst: true,
					serverCfg:   `{"lingerOnDelete": false, "deleteErrorsButRemoves": false, "simulateErrors": true}`,
					wantRelease: false, wantFetchable: true, wantVerified: false,
					why: "no get verb: absence cannot be established, so the delete error governs -- retry, never assume gone",
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					configure(`{"lingerOnDelete": false, "deleteErrorsButRemoves": false, "simulateErrors": false, "tombstoneOnDelete": false}`)
					if tc.seedFirst {
						seed(tc.id)
					}
					configure(tc.serverCfg)
					defer configure(`{"lingerOnDelete": false, "deleteErrorsButRemoves": false, "simulateErrors": false, "tombstoneOnDelete": false}`)

					recordedLogs = nil
					err := handler.Delete(ctx, cr(tc.kind, tc.id))
					released := err == nil

					if released != tc.wantRelease {
						t.Errorf("release=%v want=%v (%s)\n  delete error: %v\n  resource still fetchable upstream: %v",
							released, tc.wantRelease, tc.why, err, present(tc.id))
					}

					// How the decision was reached, from the handler's own branch messages. Asserted
					// separately from the outcome because the two can disagree: the outcome was right for
					// the tombstone case throughout #218 while the mechanism was dead code.
					verified := !loggedAny(
						"No get verb to verify deletion", // no observe verb at all
						"cannot be verified",             // probe failed, delete result governs
						"treating as unverifiable",       // predicate errored
					)
					if verified != tc.wantVerified {
						t.Errorf("verified=%v want=%v (%s)\n  branch messages: %v",
							verified, tc.wantVerified, tc.why, recordedLogs)
					}

					// Ground truth, asked of the vendor rather than the controller. The mock is returned to a
					// truthful state first: a case running with simulateErrors would make every probe answer
					// non-200 and this assertion would read presence as absence.
					configure(`{"simulateErrors": false, "authFailures": false}`)
					if got := present(tc.id); got != tc.wantFetchable {
						t.Errorf("vendor still answers 200 for %s: %v, want %v (%s)\n  the controller reported release=%v",
							tc.id, got, tc.wantFetchable, tc.why, released)
					}
				})
			}

			return ctx
		}).
		// A CR whose create never succeeded has no identifier in status, so the delete path /resource/{id}
		// cannot be built at all. Delete must still release the finalizer: returning the "missing path
		// parameter" error instead strands the CR in Deleting forever, and its namespace with it.
		Assess("DeleteNeverCreated", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			u := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "sample.krateo.io/v1alpha1",
				"kind":       "Sample",
				"metadata": map[string]interface{}{
					"name":      "sample-never-created",
					"namespace": namespace,
				},
				"spec": map[string]interface{}{
					"name":        "sample-never-created",
					"description": "create never succeeded, so status.id was never written",
					"configurationRef": map[string]interface{}{
						"name":      "my-sample-config",
						"namespace": namespace,
					},
				},
				// Deliberately no "status": this is the post-failed-create shape.
			}}

			if err := handler.Delete(ctx, u); err != nil {
				t.Error("Delete of a never-created resource must release the finalizer, got error", "error", err)
			}
			return ctx
		}).
		// The dispatch verb shipped in 0.32.0 with 14 unit tests over its helpers and NOTHING driving the
		// wiring -- the same gap that let #218 and #220 ship. These cases drive the real handler against a
		// mock vendor replicating GitHub Actions workflow_dispatch: a bodiless 204 trigger, and runs that
		// do NOT echo the dispatch inputs, so the token comes back only in display_title.
		//
		// What they must NOT assert on is ResourceExists. Both observe outcomes -- "correlated" and
		// "dispatched but not yet visible" -- deliberately return {exists: true, upToDate: true}, the first
		// because the run was found and the second so Create is not re-issued. ResourceExists therefore
		// carries no information about whether correlation succeeded. The signals that do are the status
		// projection, the observe-miss annotation, and the condition.
		Assess("DispatchFiresOnceAndCorrelates", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			// simulateErrors and authFailures are cleared explicitly: the DeleteRuleMatrix cases above leave
			// simulateErrors ON, and a mock still in that state fails every dispatch with a 500 that has
			// nothing to do with dispatch. Server state does not reset between Assess blocks.
			resetDispatchMock(t, `{"resetDispatch": true, "swallowDispatch": false, "echoTokenInOutputs": false, "simulateErrors": false, "authFailures": false}`)

			k := cli.Resource(dispatchGVR).Namespace(namespace)
			u, err := k.Get(ctx, "dispatch-1", metav1.GetOptions{})
			if err != nil {
				t.Error("Getting DispatchSample.", "error", err)
				return ctx
			}

			// Nothing dispatched yet, so the invocation cannot exist and Create must be invited.
			obs, err := handler.Observe(ctx, u)
			if err != nil {
				t.Error("Error during initial observe", "error", err)
				return ctx
			}
			if obs.ResourceExists {
				t.Error("before any dispatch, observe must report not-exists so the runtime calls Create")
				return ctx
			}
			if n := dispatchCount(t); n != 0 {
				t.Errorf("observe must never trigger the dispatch; vendor saw %d", n)
			}

			u = mustGet(ctx, t, k, "dispatch-1")
			if err := handler.Create(ctx, u); err != nil {
				t.Error("Error during dispatch create", "error", err)
				return ctx
			}
			if n := dispatchCount(t); n != 1 {
				t.Errorf("create must trigger exactly one dispatch, vendor saw %d", n)
				return ctx
			}
			u = mustGet(ctx, t, k, "dispatch-1")
			if got := u.GetAnnotations()["krateo.io/dispatched-token"]; got != "tok-dispatch-1" {
				t.Errorf("create must record the token it fired for, got %q", got)
				return ctx
			}

			// The run is now visible, and must be found by the token -- which reached it ONLY through
			// display_title, because this API does not echo the inputs.
			if _, err := handler.Observe(ctx, mustGet(ctx, t, k, "dispatch-1")); err != nil {
				t.Error("Error observing after dispatch", "error", err)
				return ctx
			}
			u = mustGet(ctx, t, k, "dispatch-1")
			// Correlated: status is projected FROM THE MATCHED ITEM, and the miss counter is cleared.
			if got, _, _ := unstructured.NestedString(u.Object, "status", "status"); got != "completed" {
				t.Errorf("a correlated run must project its fields into status; status.status = %q", got)
			}
			if got, _, _ := unstructured.NestedString(u.Object, "status", "conclusion"); got != "success" {
				t.Errorf("status.conclusion = %q, want \"success\" from the correlated item", got)
			}
			if got, found := u.GetAnnotations()["krateo.io/dispatch-observe-misses"]; found {
				t.Errorf("correlation succeeded, so the miss counter must be cleared, got %q", got)
			}

			// Fire-once: the guard is in OBSERVE, not in Create. Once the token is recorded, observe never
			// reports not-exists again, so the runtime never issues a second Create and the non-idempotent
			// vendor trigger is never re-POSTed. Driving Create directly would bypass the guard, which is
			// why this asserts through observe.
			for i := 0; i < 3; i++ {
				obs, err = handler.Observe(ctx, mustGet(ctx, t, k, "dispatch-1"))
				if err != nil {
					t.Error("Error on repeat observe", "error", err)
					return ctx
				}
				if !obs.ResourceExists {
					t.Fatalf("observe %d reported not-exists after a successful dispatch, which would re-fire the trigger", i+1)
				}
			}
			if n := dispatchCount(t); n != 1 {
				t.Errorf("repeated observes must not cause another dispatch, vendor saw %d", n)
			}
			return ctx
		}).
		// A token present in the document but NOT at the configured echoedAt path must not match --
		// otherwise correlation degrades into "find my token anywhere" and a CR binds to a run that merely
		// mentions it. Asserted on the miss counter and the absent status projection, because exists=true
		// is returned either way.
		Assess("DispatchCorrelationHonoursEchoedAt", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			resetDispatchMock(t, `{"resetDispatch": true, "swallowDispatch": false, "echoTokenInOutputs": true, "simulateErrors": false, "authFailures": false}`)

			k := cli.Resource(dispatchGVR).Namespace(namespace)
			if err := handler.Create(ctx, mustGet(ctx, t, k, "dispatch-2")); err != nil {
				t.Error("Error during dispatch create", "error", err)
				return ctx
			}
			if n := dispatchCount(t); n != 1 {
				t.Errorf("expected one trigger, vendor saw %d", n)
				return ctx
			}

			if _, err := handler.Observe(ctx, mustGet(ctx, t, k, "dispatch-2")); err != nil {
				t.Error("Error observing", "error", err)
				return ctx
			}
			u := mustGet(ctx, t, k, "dispatch-2")
			if got, found, _ := unstructured.NestedString(u.Object, "status", "status"); found {
				t.Errorf("the token is off the echoedAt path, so nothing should have correlated, yet status was projected (status.status = %q) -- correlation is scanning the document rather than reading the configured path", got)
			}
			if got := u.GetAnnotations()["krateo.io/dispatch-observe-misses"]; got != "1" {
				t.Errorf("a non-matching run must count as an observe MISS, annotation = %q, want \"1\"", got)
			}
			return ctx
		}).
		// The safety property that matters most and had never been executed: an invocation that never
		// becomes observable must NOT be re-dispatched. The budget runs out, the condition says so and
		// names the likely cause, and the vendor still sees exactly one trigger -- because the invocation
		// may well have happened, and re-POSTing a non-idempotent trigger to find out is the one thing
		// this verb must never do.
		Assess("DispatchNeverObservedDoesNotRefire", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			resetDispatchMock(t, `{"resetDispatch": true, "swallowDispatch": true, "echoTokenInOutputs": false, "simulateErrors": false, "authFailures": false}`)

			k := cli.Resource(dispatchGVR).Namespace(namespace)
			if err := handler.Create(ctx, mustGet(ctx, t, k, "dispatch-3")); err != nil {
				t.Error("Error during dispatch create", "error", err)
				return ctx
			}
			if n := dispatchCount(t); n != 1 {
				t.Errorf("expected one trigger, vendor saw %d", n)
				return ctx
			}

			// maxDispatchObserveMisses observes, none of which can ever find the invocation.
			for i := 0; i < maxDispatchObserveMisses; i++ {
				obs, err := handler.Observe(ctx, mustGet(ctx, t, k, "dispatch-3"))
				if err != nil {
					t.Error("Error observing a swallowed dispatch", "error", err)
					return ctx
				}
				if !obs.ResourceExists {
					t.Fatalf("observe %d reported not-exists, which would RE-FIRE a dispatch that may already have happened", i+1)
				}
			}

			u := mustGet(ctx, t, k, "dispatch-3")
			if got := u.GetAnnotations()["krateo.io/dispatch-observe-misses"]; got != strconv.Itoa(maxDispatchObserveMisses) {
				t.Errorf("miss counter = %q, want %q", got, strconv.Itoa(maxDispatchObserveMisses))
			}
			reason, msg := readyCondition(t, u)
			if reason != "DispatchedButNotObserved" {
				t.Errorf("after %d fruitless checks the Ready reason must be DispatchedButNotObserved, got %q (message %q)", maxDispatchObserveMisses, reason, msg)
			}
			// The message has to name the likely cause, because the operator cannot see the vendor's
			// collection and "not observed" alone gives them nothing to act on.
			if !strings.Contains(msg, "echoedAt") {
				t.Errorf("the condition must point at correlation.echoedAt as the likely cause, got %q", msg)
			}
			if n := dispatchCount(t); n != 1 {
				t.Errorf("a dispatch that was never observed must NOT be re-fired; vendor saw %d triggers", n)
			}
			return ctx
		}).
		// #220: per-verb oasPath, driven as a CALL. The generator has resolved oasPath per verb since
		// 0.25.0 and the RDC never read the field at all, so the CRD was correct and the verb that needed
		// the second document could not be executed -- the feature worked at no released version.
		//
		// A test that renders proves nothing here: rendering is the half that already worked. This one
		// creates the resource, which is only possible if the create verb reaches its own document.
		Assess("PerVerbOASPathExecutesAgainstItsOwnDocument", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			configureMock(t, `{"simulateErrors": false, "authFailures": false, "lingerOnDelete": false, "deleteErrorsButRemoves": false, "tombstoneOnDelete": false}`)

			k := cli.Resource(schema.GroupVersionResource{
				Group: "sample.krateo.io", Version: "v1-0", Resource: "twodocsamples",
			}).Namespace(namespace)

			u, err := k.Get(ctx, "twodoc-1", metav1.GetOptions{})
			if err != nil {
				t.Error("Getting Twodocsample.", "error", err)
				return ctx
			}

			// POST /v2/resource is declared ONLY in oas2. Before the fix this failed with
			// "retrieving requested params: operation not found: POST" -- the create resolved against the
			// primary document, where the path does not exist.
			if err := handler.Create(ctx, u); err != nil {
				t.Errorf("create must execute against the create verb's own document: %v", err)
				return ctx
			}

			// Ground truth from the vendor: the resource exists upstream. Asking the controller whether it
			// is satisfied would not distinguish "created" from "reported success".
			u = mustGet(ctx, t, k, "twodoc-1")
			id, found, _ := unstructured.NestedString(u.Object, "status", "id")
			if !found || id == "" {
				t.Error("create must project the new resource's id into status")
				return ctx
			}
			if !vendorHas(t, id) {
				t.Errorf("the vendor does not have %s: the create reported success without creating anything", id)
			}

			// And the OTHER verbs still resolve to the primary document: a get against oas2 would fail,
			// since oas2 declares no GET at all.
			obs, err := handler.Observe(ctx, mustGet(ctx, t, k, "twodoc-1"))
			if err != nil {
				t.Errorf("observe must execute against the get verb's document, not the create verb's: %v", err)
				return ctx
			}
			if !obs.ResourceExists {
				t.Error("the resource was just created and the vendor has it, so observe must find it")
			}
			return ctx
		}).
		// The async engine had NO integration coverage: no testdata declared `async:`, so driveAsync, the
		// operationRef extraction and the poll loop were exercised only by unit tests over their helpers --
		// the configuration that concealed the whole dispatch verb being undriven (#221).
		//
		// Model A: the controller polls the operation INLINE inside Create and does not return until it
		// terminates. The create answers 202 with a handle and NO resource body, so postGet must re-read
		// the resource afterwards or there is nothing to put in status.
		Assess("AsyncInlinePollsToCompletion", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			configureMock(t, `{"simulateErrors": false, "authFailures": false, "asyncOperations": false, "resetAsyncOperations": true, "asyncPollsBeforeSuccess": 2}`)

			k := cli.Resource(schema.GroupVersionResource{
				Group: "sample.krateo.io", Version: "v1-0", Resource: "asyncsamples",
			}).Namespace(namespace)

			obs, err := handler.Observe(ctx, mustGet(ctx, t, k, "async-1"))
			if err != nil {
				t.Error("Error during initial observe", "error", err)
				return ctx
			}
			if obs.ResourceExists {
				t.Error("nothing has been created yet, so observe must report not-exists")
				return ctx
			}

			if err := handler.Create(ctx, mustGet(ctx, t, k, "async-1")); err != nil {
				t.Errorf("an inline async create must poll to completion and succeed: %v", err)
				return ctx
			}

			// The operation reports "running" twice before "succeeded", so a controller that accepted the
			// first answer would have polled once. Asked of the VENDOR, because the CR shows only the
			// outcome.
			if polls := vendorOperationPolls(t, "op-1"); polls < 3 {
				t.Errorf("the controller must poll until the operation terminates; vendor saw %d polls, want at least 3", polls)
			}

			// postGet: the 202 carried no resource body, so status is populated only by the re-read.
			u := mustGet(ctx, t, k, "async-1")
			id, found, _ := unstructured.NestedString(u.Object, "status", "id")
			if !found || id == "" {
				t.Error("postGet must re-read the resource after the operation succeeds and project its id into status")
				return ctx
			}
			if !vendorHas(t, id) {
				t.Errorf("the vendor does not have %s", id)
			}
			return ctx
		}).
		// Model B (mode: requeue): the handle is recorded on the CR and polled across reconciles rather
		// than inside Create. Zero coverage before this -- driveAsyncRequeue, asyncOperationInFlight and
		// reReadStatusOnAsyncSuccess appeared nowhere in the suite, and the last of those runs a GET from a
		// create path, one of the five cross-verb reads #220 changed.
		Assess("AsyncRequeuePollsAcrossReconciles", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			configureMock(t, `{"simulateErrors": false, "authFailures": false, "asyncOperations": false, "resetAsyncOperations": true, "asyncPollsBeforeSuccess": 2}`)

			k := cli.Resource(schema.GroupVersionResource{
				Group: "sample.krateo.io", Version: "v1-0", Resource: "asyncrqsamples",
			}).Namespace(namespace)

			if err := handler.Create(ctx, mustGet(ctx, t, k, "asyncrq-1")); err != nil {
				t.Errorf("a requeue-mode create must record the handle and return: %v", err)
				return ctx
			}

			// The handle must be ON THE CR, or nothing later can resume the operation -- and the create
			// must NOT have polled to completion, which is the whole difference from Model A.
			u := mustGet(ctx, t, k, "asyncrq-1")
			opID := u.GetAnnotations()[annotationAsyncOperationID]
			if opID == "" {
				t.Error("create must record krateo.io/async-operation-id so a later reconcile can resume the poll")
				return ctx
			}
			if polls := vendorOperationPolls(t, opID); polls > 1 {
				t.Errorf("a requeue-mode create must not poll to completion inline; vendor saw %d polls", polls)
			}

			// Each observe polls once. The completion signal is the HANDLE BEING CLEARED, which is the
			// controller's own terminal condition -- not the presence of status.id, which is populated from
			// the trigger response at record time (#229) and so is already there before the first poll.
			// Bounded, so a controller that never advances fails with diagnostics rather than hanging.
			completed := false
			for i := 0; i < 8; i++ {
				if _, err := handler.Observe(ctx, mustGet(ctx, t, k, "asyncrq-1")); err != nil {
					t.Errorf("observe %d while the operation was in flight: %v", i+1, err)
					return ctx
				}
				if mustGet(ctx, t, k, "asyncrq-1").GetAnnotations()[annotationAsyncOperationID] == "" {
					completed = true
					break
				}
			}
			if !completed {
				t.Errorf("the operation never terminated across 8 observes; handle=%q vendor polls=%d",
					mustGet(ctx, t, k, "asyncrq-1").GetAnnotations()[annotationAsyncOperationID],
					vendorOperationPolls(t, opID))
				return ctx
			}

			u = mustGet(ctx, t, k, "asyncrq-1")
			id, found, _ := unstructured.NestedString(u.Object, "status", "id")
			if !found || id == "" {
				t.Error("status.id must be populated once the operation has terminated")
				return ctx
			}
			if polls := vendorOperationPolls(t, opID); polls < 3 {
				t.Errorf("the operation reports running twice before succeeding, so it must have been polled at least 3 times; vendor saw %d", polls)
			}
			if !vendorHas(t, id) {
				t.Errorf("the vendor does not have %s", id)
			}
			// Belt and braces: the handle stays cleared. The loop above exits ON that condition, so this
			// guards a later write putting it back -- which would re-poll a finished operation forever.
			if left := mustGet(ctx, t, k, "asyncrq-1").GetAnnotations()[annotationAsyncOperationID]; left != "" {
				t.Errorf("the operation handle must stay cleared once it terminates, got %q", left)
			}
			return ctx
		}).
		// Dependent lookups (#120, rest-dynamic-controller#30) end to end.
		//
		// Both consumer shapes in one block: a CHAIN whose second read's path parameter is the first
		// read's result, and a MATCH over a list. Every assertion that matters is made against the mock
		// vendor rather than the CR, because the two things that can go wrong here are invisible from the
		// CR: a lookup that ran when the guard said it should not, and a resolved value that reached
		// status but not the outgoing request.
		Assess("DependentLookupsChainAndMatch", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			// Mock state persists between Assess blocks, and the delete matrix above leaves simulateErrors
			// ON -- which would fail every lookup with a 500 that has nothing to do with lookups.
			resetDispatchMock(t, `{"simulateErrors": false, "authFailures": false}`)

			k := cli.Resource(lookupGVR).Namespace(namespace)

			// --- guard OPEN: no spec.sha, so the chain must run and resolve it ---
			u := mustGet(ctx, t, k, "lookup-1")
			obs, err := handler.Observe(ctx, u)
			if err != nil {
				t.Error("Error during initial observe", "error", err)
				return ctx
			}
			if obs.ResourceExists {
				t.Error("the ref cannot exist before it is created")
				return ctx
			}

			before, _ := lookupState(t)

			u = mustGet(ctx, t, k, "lookup-1")
			if err := handler.Create(ctx, u); err != nil {
				t.Error("Error creating through dependent lookups", "error", err)
				return ctx
			}

			calls, body := lookupState(t)
			if got := calls["/lookup/projects"] - before["/lookup/projects"]; got != 1 {
				t.Errorf("chain link 1 must run exactly once, vendor saw %d", got)
			}
			if got := calls["/lookup/profiles"] - before["/lookup/profiles"]; got != 1 {
				t.Errorf("chain link 2 must run exactly once, vendor saw %d", got)
			}
			if got := calls["/lookup/flows"] - before["/lookup/flows"]; got != 1 {
				t.Errorf("the match lookup must run exactly once, vendor saw %d", got)
			}
			// The whole point: the value the chain resolved has to be in the body the API received. The
			// prefix proves the chained valueMapping ran too -- without it link 2 is addressed as "main"
			// and 404s.
			if got, _ := body["sha"].(string); got != "tok-abc123" {
				t.Errorf("the API must receive the chain-resolved sha, got %q", got)
			}
			// browser-mfa, NOT browser: the flows list carries a near-miss alias so a prefix comparison or
			// an items[0] shortcut binds the wrong id and lands here.
			if got, _ := body["flow"].(string); got != "flow-browser-mfa" {
				t.Errorf("the match must bind the id of the EXACT alias, got %q", got)
			}

			if obs, err = handler.Observe(ctx, mustGet(ctx, t, k, "lookup-1")); err != nil {
				t.Error("Error observing after create", "error", err)
			} else if !obs.ResourceExists {
				t.Error("the ref must exist after create")
			}

			// --- guard CLOSED: spec.sha is supplied, so the chain must NOT run ---
			before, _ = lookupState(t)

			ue := mustGet(ctx, t, k, "lookup-explicit")
			if _, err := handler.Observe(ctx, ue); err != nil {
				t.Error("Error observing the explicit-sha resource", "error", err)
				return ctx
			}
			ue = mustGet(ctx, t, k, "lookup-explicit")
			if err := handler.Create(ctx, ue); err != nil {
				t.Error("Error creating with an explicitly supplied sha", "error", err)
				return ctx
			}

			calls, body = lookupState(t)
			if got := calls["/lookup/projects"] - before["/lookup/projects"]; got != 0 {
				t.Errorf("the guard must stop the chain entirely; vendor saw %d calls to link 1", got)
			}
			if got := calls["/lookup/profiles"] - before["/lookup/profiles"]; got != 0 {
				t.Errorf("the guard must stop the chain entirely; vendor saw %d calls to link 2", got)
			}
			// The guard is per RESOLVER, not per resource: the unguarded match still has to run.
			if got := calls["/lookup/flows"] - before["/lookup/flows"]; got != 1 {
				t.Errorf("the unguarded match must still run, vendor saw %d", got)
			}
			if got, _ := body["sha"].(string); got != "supplied-by-the-cr" {
				t.Errorf("an explicitly supplied sha must win, got %q", got)
			}
			if got, _ := body["flow"].(string); got != "flow-direct-grant" {
				t.Errorf("the match must bind direct-grant's id, got %q", got)
			}

			return ctx
		}).
		// #233: the Observed condition must actually REACH the CR, alongside Ready rather than replacing
		// it. The constructor unit tests cover the shape; they cannot catch the condition being set on an
		// in-memory object and dropped, which is how the drift reason was lost in #213, nor an Upsert that
		// overwrote Ready instead of coexisting with it.
		Assess("ObserveRecordsThatItObtainedABody", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			resetDispatchMock(t, `{"simulateErrors": false, "authFailures": false}`)

			k := cli.Resource(lookupGVR).Namespace(namespace)
			u := mustGet(ctx, t, k, "lookup-1")
			if _, err := handler.Observe(ctx, u); err != nil {
				t.Error("Error observing", "error", err)
				return ctx
			}

			u = mustGet(ctx, t, k, "lookup-1")
			conds, _, cerr := unstructured.NestedSlice(u.Object, "status", "conditions")
			if cerr != nil {
				t.Fatalf("reading status.conditions: %v", cerr)
			}

			var observedStatus, observedReason string
			sawReady := false
			for _, c := range conds {
				m, ok := c.(map[string]interface{})
				if !ok {
					continue
				}
				switch m["type"] {
				case customcondition.TypeObserved:
					observedStatus, _ = m["status"].(string)
					observedReason, _ = m["reason"].(string)
				case "Ready":
					sawReady = true
				}
			}

			if observedStatus != "True" {
				t.Errorf("after an observe that obtained a body, %s must be True, got %q", customcondition.TypeObserved, observedStatus)
			}
			if observedReason != customcondition.ReasonResponseObtained {
				t.Errorf("expected reason %q, got %q", customcondition.ReasonResponseObtained, observedReason)
			}
			// Conditions are upserted BY TYPE, so a new type has to coexist with Ready rather than
			// displace it. If this fails, every resource lost its readiness report to gain this one.
			if !sawReady {
				t.Error("the Ready condition must survive alongside Observed")
			}

			return ctx
		}).Feature()

	testenv.Test(t, f)
}

// Test per la configurazione del mock server
func TestMockServerConfiguration(t *testing.T) {
	// Verifica che il mock server risponda correttamente
	resp, err := http.Get("http://localhost:30007/health")
	if err != nil {
		t.Skip("Mock server not available, skipping configuration test")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Error("Mock server health check failed", "status", resp.StatusCode)
	}

	// Test configurazione errori
	configPayload := `{"simulateErrors": true}`
	resp, err = http.Post("http://localhost:30007/admin/config", "application/json",
		strings.NewReader(configPayload))
	if err != nil {
		t.Error("Failed to configure mock server", "error", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Error("Mock server configuration failed", "status", resp.StatusCode)
	}

	// Ripristina configurazione normale
	configPayload = `{"simulateErrors": false}`
	resp, err = http.Post("http://localhost:30007/admin/config", "application/json",
		strings.NewReader(configPayload))
	if err != nil {
		t.Error("Failed to reset mock server config", "error", err)
		return
	}
	defer resp.Body.Close()
}
