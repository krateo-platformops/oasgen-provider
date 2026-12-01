//go:build unit || integration

package restclient

import (
	"context"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/hostpolicy"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// TestBuildClientIsConcurrencySafe is a regression test for a shared-temp-directory race.
//
// BuildClient used a FIXED path, /tmp/rest-dynamic-controller, created per call and removed on return
// with `defer os.RemoveAll(basePath)` — which deletes the whole directory, including the files other
// in-flight calls are still using. BuildClient runs once per reconcile from four sites in
// restResources.go, and the controller runs REST_CONTROLLER_WORKERS (default 5) concurrently, so one
// worker returning deleted another's download mid-flight:
//
//	failed to download file: creating destination file:
//	open /tmp/rest-dynamic-controller/<doc>.yaml: no such file or directory
//
// What made it survive unnoticed is that its rate tracks CONCURRENCY, not correctness. Staggered by the
// 3-minute resync it almost never fired; after a pod restart, when every CR of a kind reconciles at
// once, it fired constantly — 852 times in 61 minutes on a live cluster. It then looked like a
// regression in a release that had not touched this module at all.
//
// This test fails reliably against the old code and passes against the per-call MkdirTemp.
func TestBuildClientIsConcurrencySafe(t *testing.T) {
	oas, err := os.ReadFile("../../../testdata/restdefinitions/cm/oas.yaml")
	if err != nil {
		t.Skipf("sample OAS not available: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(oas)
	}))
	defer srv.Close()

	kube := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())

	const workers, iterations = 16, 10
	var wg sync.WaitGroup
	errs := make(chan error, workers*iterations)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if _, berr := BuildClient(context.Background(), kube, srv.URL+"/oas.yaml", "", hostpolicy.Config{}); berr != nil {
					errs <- berr
				}
			}
		}()
	}
	wg.Wait()
	close(errs)

	var missing, other int
	var sample string
	for e := range errs {
		if strings.Contains(e.Error(), "no such file or directory") {
			missing++
		} else {
			other++
		}
		if sample == "" {
			sample = e.Error()
		}
	}

	assert.Zero(t, missing,
		"%d of %d concurrent BuildClient calls lost their download to another call's cleanup — the "+
			"temp directory is shared again. Sample: %s", missing, workers*iterations, sample)
	require.Zero(t, other, "unexpected non-race failure: %s", sample)
}

// Each call must leave nothing behind: the directory it made is the directory it removes.
func TestBuildClientCleansUpItsOwnDirectory(t *testing.T) {
	oas, err := os.ReadFile("../../../testdata/restdefinitions/cm/oas.yaml")
	if err != nil {
		t.Skipf("sample OAS not available: %v", err)
	}
	// A private TMPDIR makes the reading ours alone, so the absolute count is stable.
	t.Setenv("TMPDIR", t.TempDir())

	// While the download is in flight BuildClient's directory exists: record how many we see. This is
	// the control that the prefix matches what BuildClient ACTUALLY creates, not just what we create.
	var inFlight atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, cerr := countDirsWithPrefix(os.TempDir(), tempDirPrefix); cerr == nil && int64(n) > inFlight.Load() {
			inFlight.Store(int64(n))
		}
		_, _ = w.Write(oas)
	}))
	defer srv.Close()

	start, err := countDirsWithPrefix(os.TempDir(), tempDirPrefix)
	require.NoError(t, err, "cannot read the temp directory: a leak check that cannot look must fail, not pass")

	// Positive control for the matcher: a directory with the expected prefix MUST be counted. Without
	// this, a rename of BuildClient's temp directory leaves both readings at 0 forever.
	probe, err := os.MkdirTemp("", tempDirPrefix)
	require.NoError(t, err)
	withProbe, err := countDirsWithPrefix(os.TempDir(), tempDirPrefix)
	require.NoError(t, os.Remove(probe))
	require.NoError(t, err)
	require.Equal(t, start+1, withProbe,
		"the matcher did not count a directory with prefix %q that we just created", tempDirPrefix)

	for i := 0; i < 5; i++ {
		_, _ = BuildClient(context.Background(), dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), srv.URL+"/oas.yaml", "", hostpolicy.Config{})
	}

	require.NotZero(t, inFlight.Load(),
		"never saw a %q directory while BuildClient was downloading: its temp directory naming changed, "+
			"so this leak check would be counting nothing", tempDirPrefix)

	after, err := countDirsWithPrefix(os.TempDir(), tempDirPrefix)
	require.NoError(t, err, "cannot read the temp directory after the calls")
	assert.Equal(t, start, after,
		"BuildClient leaked temp directories; a per-call directory must be removed by its own call")
}

// countDirsWithPrefix returns how many entries of dir start with prefix, or the error from reading dir.
// Returning the error (rather than counting an empty listing as 0) is what keeps a before/after
// difference from passing when neither reading happened.
func countDirsWithPrefix(dir, prefix string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			n++
		}
	}
	return n, nil
}

// The counter must surface an unreadable directory instead of reporting 0.
func TestCountDirsWithPrefixReportsUnreadableDirectory(t *testing.T) {
	n, err := countDirsWithPrefix(t.TempDir()+"/does-not-exist", tempDirPrefix)
	require.Error(t, err)
	assert.Zero(t, n)
}
