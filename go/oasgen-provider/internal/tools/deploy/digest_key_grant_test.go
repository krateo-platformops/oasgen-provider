//go:build unit

package deploy

import (
	"encoding/json"
	"os"
	"path/filepath"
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
