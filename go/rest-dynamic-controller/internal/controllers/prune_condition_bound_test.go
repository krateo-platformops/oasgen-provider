//go:build unit

package restResources

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
)

// conditionMessageMaxLength reads the bound from the declaration in the apimachinery this module compiles
// against (`go list -m` resolves the version go.mod selects), not from a literal: if apimachinery moves the
// bound, this follows. The marker sits on the line before `Message string` inside metav1.Condition.
func conditionMessageMaxLength(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "k8s.io/apimachinery").Output()
	require.NoError(t, err, "go list -m k8s.io/apimachinery")
	src, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(out)), "pkg/apis/meta/v1/types.go"))
	require.NoError(t, err)
	re := regexp.MustCompile(`(?m)^\s*// \+kubebuilder:validation:MaxLength=(\d+)\n\s*Message string`)
	m := re.FindSubmatch(src)
	require.NotNil(t, m, "could not find the MaxLength marker above Condition.Message")
	n, err := strconv.Atoi(string(m[1]))
	require.NoError(t, err)
	return n
}

// Issue 1160, bound regression: a deliberately large array with long field names, through the REAL walk and
// reconcile, must yield a condition message under the apiserver's bound. The lists are per element, so
// without the cap this is thousands of paths and well over the bound.
func TestPrunedConditionMessageStaysUnderTheApiserverBoundOnALargeArray(t *testing.T) {
	bound := conditionMessageMaxLength(t)
	require.Greater(t, bound, 0)

	obj := &restclient.BodyShape{Properties: map[string]*restclient.BodyShape{"id": {Open: true}}, Required: map[string]struct{}{}}
	shape := &restclient.BodyShape{
		Properties: map[string]*restclient.BodyShape{"items": {Items: obj}},
		Required:   map[string]struct{}{},
	}
	longName := strings.Repeat("x", 80)
	var els []interface{}
	for i := 0; i < 500; i++ {
		el := map[string]interface{}{"id": i}
		for k := 0; k < 5; k++ {
			el[longName+strconv.Itoa(k)] = "v"
		}
		els = append(els, el)
	}
	body := map[string]interface{}{"items": els}

	pruned, rep := shape.PruneWithReport(body)
	rep = rep.ReconcileWith(pruned)
	require.Len(t, rep.RemovedAt, 2500, "SETUP: 500 elements x 5 keys pruned")

	// the uncapped list WOULD exceed the bound, so the assertion below is not vacuous
	require.Greater(t, len(strings.Join(rep.RemovedAt, ", ")), bound, "SETUP: uncapped, this message overflows")

	cond, ok := pruneConditionFor(rep, restclient.UnsendableReport{})
	require.True(t, ok)
	assert.Less(t, len(cond.Message), bound)
	assert.Contains(t, cond.Message, "2500 of ")
	assert.Contains(t, cond.Message, "+2480 more")
	assert.Equal(t, customcondition.MaxPrunedPathsListed, 20)
}
