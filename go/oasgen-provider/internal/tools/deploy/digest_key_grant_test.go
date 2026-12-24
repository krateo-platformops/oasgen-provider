//go:build unit

package deploy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sigs.k8s.io/yaml"
	"slices"
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/objects"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// THE GRANT MUST NAME THE SECRET THE PROVIDER ACTUALLY CREATES, and that is a claim about a VALUE, which
// no shape test and no parity test can make. Both of those would pass on a Role that pins a name nothing
// ever creates.
//
// This is the defect class the Lease name already cost one release: the provider rendered the Role with a
// FIXED rbacVersion while the Deployment rendered with the OBSERVED version, so a controller deriving its
// own name computed one its Role did not grant, could not acquire, and exited -- on a consumer's cluster,
// with nothing wrong in the manifests to see. The digest key is the same arrangement (one name, two
// renders, two different GVRs), so it gets the test that compares the rendered grant against the one
// function that builds the name.
//
// It renders through objects.CreateK8sObject with the SAME NamespacedName transformation Deploy applies,
// rather than asserting on the template text, because the transformation is where the two could diverge.
func TestTheRenderedRoleGrantsTheDigestKeySecretByItsRealName(t *testing.T) {
	const rdName = "widgets-rd"
	const ns = "krateo-system"

	// Exactly what createRBACResources does: the suffix is applied to the RestDefinition's name, and the
	// RBAC set renders under the FIXED rbacVersion rather than the target CRD version.
	rbacNSName := types.NamespacedName{Namespace: ns, Name: rdName + ControllerResourceSuffix}
	rbacGVR := schema.GroupVersionResource{Group: "widgets.example.com", Version: rbacVersion, Resource: "widgets"}

	role := rbacv1.Role{}
	// The fixture is the post-helm, pre-provider form -- the one the provider reads at runtime. The
	// shipped asset is held to it by TestRBACFixturesMatchTheShippedAssets.
	err := objects.CreateK8sObject(&role, rbacGVR, rbacNSName, filepath.Join("testdata", "role.yaml"))
	require.NoError(t, err)

	var secretRules []rbacv1.PolicyRule
	for _, r := range role.Rules {
		for _, res := range r.Resources {
			if res == "secrets" {
				secretRules = append(secretRules, r)
			}
		}
	}
	// FLOOR ASSERTION. Without it this test reports clean on a Role that grants nothing on secrets at
	// all, which is the exact state it exists to detect.
	require.Len(t, secretRules, 1, "the generated Role must carry exactly one rule for secrets")
	rule := secretRules[0]

	want := DigestKeySecretName(rdName)
	require.Equal(t, []string{want}, rule.ResourceNames,
		"the grant must pin the Secret EnsureDigestKeySecret creates; the controller is handed this name and never derives it")
	require.Equal(t, []string{"get"}, rule.Verbs,
		"get only: the provider creates the key, the controller only reads it")

	// `list` and `watch` cannot be constrained by resourceNames, so either one here would silently widen
	// the grant to every Secret in the namespace -- the blanket grant 0.54.0 removed.
	for _, v := range rule.Verbs {
		require.NotContains(t, []string{"list", "watch", "create", "update", "patch", "delete"}, v,
			"verb %q either widens the grant beyond one named Secret or lets the controller overwrite the key", v)
	}
}

// THE PROVIDER'S HALF OF THE KEYED CROSS-MODULE CONTRACT (issue 1365).
//
// The two modules cannot share a constant, so they share testdata/resolver-digest-contract.json and each
// asserts its own side. See that file's `_keyComment` for what each disagreement costs. The controller's
// half is restResources.TestTheKeyedDigestConstantsMatchTheSharedContract.
func TestTheDigestKeyConstantsMatchTheSharedContract(t *testing.T) {
	// Five levels: deploy -> tools -> internal -> oasgen-provider -> go -> repo root. Same depth as
	// oas2jsonschema's reader of the same file.
	const contract = "../../../../../testdata/resolver-digest-contract.json"
	raw, err := os.ReadFile(contract)
	require.NoError(t, err, "the shared contract must be readable at %s", contract)

	var c struct {
		DigestKeySecretSuffix string `json:"digestKeySecretSuffix"`
		DigestKeySecretEntry  string `json:"digestKeySecretEntry"`
	}
	require.NoError(t, json.Unmarshal(raw, &c))
	// Floor assertions: an absent key unmarshals to "" and would make the comparisons below vacuous.
	require.NotEmpty(t, c.DigestKeySecretSuffix, "the contract declares no digestKeySecretSuffix")
	require.NotEmpty(t, c.DigestKeySecretEntry, "the contract declares no digestKeySecretEntry")

	require.Equal(t, c.DigestKeySecretSuffix, DigestKeySecretSuffix)
	require.Equal(t, c.DigestKeySecretEntry, DigestKeySecretEntry)

	// The suffix goes on the GENERATED CONTROLLER's name, not on the RestDefinition's. Asserted on the
	// composed result, because that is the string the Role grants and the Deployment passes.
	require.Equal(t, "widgets-rd"+ControllerResourceSuffix+c.DigestKeySecretSuffix,
		DigestKeySecretName("widgets-rd"))
}

// THE OTHER HALF OF THE SAME GRANT: who may CREATE the key Secret.
//
// The test above asserts the generated CONTROLLER may read this Secret by name. Nothing asserted that
// the PROVIDER may create it, and it could not -- the provider's ClusterRole had no secrets rule at all,
// only the blanket get/list/watch on every group, so Get succeeded and Create was refused. Observe then
// failed before the Deployment was touched, and on an upgrade EVERY generated controller stayed on its
// old image for every RestDefinition while the provider itself reported healthy.
//
// Found on a cluster by azuredevops-provider-kog (issue 1365), not by anything in this repo. A fake
// client has no RBAC, so no unit test here can refuse a write -- which is exactly why the grant needs
// asserting against the CHART rather than exercised against a client. The read half and the write half
// live in different files, were written an hour apart, and only one of them was ever checked.
func TestTheProviderMayCreateTheDigestKeySecretItRequires(t *testing.T) {
	const chartRole = "../../../../../helm/oasgen-provider/templates/clusterrole.yaml"
	raw, err := os.ReadFile(chartRole)
	if err != nil {
		t.Fatalf("reading the provider's ClusterRole: %v", err)
	}
	// Only metadata carries Helm template expressions; the rules block is plain YAML.
	i := bytes.Index(raw, []byte("\nrules:\n"))
	if i < 0 {
		t.Fatalf("no rules block in %s", chartRole)
	}
	var doc struct {
		Rules []rbacv1.PolicyRule `json:"rules"`
	}
	if err := yaml.Unmarshal(raw[i+1:], &doc); err != nil {
		t.Fatalf("parsing the rules block: %v", err)
	}
	// FLOOR: a parse that silently yields nothing would otherwise report this grant as present-and-correct
	// by finding no counterexample. This number only has to be below the real count, not equal to it.
	if len(doc.Rules) < 8 {
		t.Fatalf("parsed only %d rules, so this test is measuring nothing", len(doc.Rules))
	}

	var verbs []string
	for _, r := range doc.Rules {
		core := slices.Contains(r.APIGroups, "") || slices.Contains(r.APIGroups, "*")
		if core && (slices.Contains(r.Resources, "secrets") || slices.Contains(r.Resources, "*")) {
			verbs = append(verbs, r.Verbs...)
		}
	}
	for _, want := range []string{"get", "create"} {
		if !slices.Contains(verbs, want) && !slices.Contains(verbs, "*") {
			t.Errorf("the provider cannot %s secrets (granted: %v), so EnsureDigestKeySecret cannot "+
				"ensure the key and every generated controller stops being reconciled", want, verbs)
		}
	}
	// The never-rewrite contract, in the role rather than only in the code: a key the provider could
	// overwrite is a key every resource would have to adopt again, pushing one write per resource.
	for _, forbidden := range []string{"update", "patch", "delete"} {
		if slices.Contains(verbs, forbidden) {
			t.Errorf("the provider is granted %q on secrets; EnsureDigestKeySecret creates if absent and "+
				"must never rewrite a key, so this verb does not belong in the role", forbidden)
		}
	}
}
