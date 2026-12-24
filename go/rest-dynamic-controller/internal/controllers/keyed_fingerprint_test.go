//go:build unit || integration

package restResources

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/fieldmapping"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

var testSecretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// keyedSecret builds a Secret with an EXPLICIT resourceVersion, because the test's whole subject is
// whether the resourceVersion reaches the fingerprint. The fake dynamic clients disagree about when
// they bump it -- controller-runtime's bumps on a no-op Update, client-go's keeps it -- so a test that
// let the fake decide would be measuring the fake. Setting it by hand makes the input the test's own.
func keyedSecret(ns, name, rv string, data map[string]string, labels map[string]string) *unstructured.Unstructured {
	enc := map[string]interface{}{}
	for k, v := range data {
		enc[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]interface{}{
			"name":            name,
			"namespace":       ns,
			"resourceVersion": rv,
		},
		"data": enc,
	}}
	if labels != nil {
		l := map[string]interface{}{}
		for k, v := range labels {
			l[k] = v
		}
		require := u.Object["metadata"].(map[string]interface{})
		require["labels"] = l
	}
	return u
}

func keyedHandler(t *testing.T, objs ...runtime.Object) *handler {
	t.Helper()
	scheme := runtime.NewScheme()
	dyn := fake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{testSecretGVR: "SecretList"}, objs...)
	h := &handler{
		logger:        logging.NewNopLogger(),
		dynamicClient: dyn,
	}
	h.SetResolverDigestKeySource("krateo-system", "widgets-rd-controller-digest-key", "")
	return h
}

// keySecret builds the HMAC key Secret the handler reads.
//
// THE KEY IS SPELLED, NOT A HEX BLOB. A 32-character hex literal here was flagged by the repository's
// gitleaks gate as a generic API key -- correctly, in the sense that the gate cannot tell a test
// fixture from the real thing by looking. Allowlisting it was the wrong fix twice over: the gate's own
// message says a value RECURRING IN THE WORKING TREE needs a path or pattern allowlist rather than a
// fingerprint, because the fingerprint moves with the line; and suppressing a credential-shaped string
// is a worse habit than not writing one. The fingerprint does not care what the bytes are.
func keySecret(ns string) *unstructured.Unstructured {
	return keyedSecret(ns, "widgets-rd-controller-digest-key", "1",
		map[string]string{"key": "not-a-credential-just-a-test-hmac-key"}, nil)
}

// THE DEFECT, AS A TEST (issue 1365).
//
// A write to a referenced Secret that does not change the value it holds used to change the digest,
// because the fingerprint was the Secret's resourceVersion and a label moves that. The controller then
// reported drift and issued an update, re-sending a value nobody had changed. For a vendor whose update
// verb carries a credential that is NOT idempotent: a consumer measured it overwriting a password the
// user had since chosen, Ready=True throughout.
//
// The two Secrets below differ in resourceVersion and in labels, and hold the SAME value.
func TestALabelOnlyWriteDoesNotChangeTheFingerprint(t *testing.T) {
	const ns = "team-a"
	src := fieldmapping.SecretRefSource{ResolverKey: "token", Namespace: ns, Name: "cred", Key: "password"}
	val := map[string]string{"password": "hunter2"}

	before := keyedSecret(ns, "cred", "100", val, nil)
	after := keyedSecret(ns, "cred", "999", val, map[string]string{"app.kubernetes.io/part-of": "krateo"})

	// CONTROL: the two really do differ in the field the OLD scheme fingerprinted. Without this the
	// test would pass if both objects happened to carry the same resourceVersion, which is exactly the
	// fake-dependent outcome this file sets resourceVersion by hand to avoid.
	require.NotEqual(t, before.GetResourceVersion(), after.GetResourceVersion(),
		"the two fixtures must differ in resourceVersion, or this test cannot see the defect")

	fpBefore, err := keyedHandler(t, keySecret("krateo-system"), before).fingerprintSource(context.Background(), src)
	require.NoError(t, err)
	fpAfter, err := keyedHandler(t, keySecret("krateo-system"), after).fingerprintSource(context.Background(), src)
	require.NoError(t, err)

	require.Equal(t, fpBefore, fpAfter,
		"a label-only write changed the fingerprint, so an update would be issued re-sending an unchanged value")
}

// THE OTHER HALF, and it is the one a too-eager equality would break. Not sending is only correct when
// nothing changed; a fingerprint that calls everything equal would pass the test above and quietly
// disable rotation -- `applyOn: create` arrived at by accident.
func TestARealValueChangeDoesChangeTheFingerprint(t *testing.T) {
	const ns = "team-a"
	src := fieldmapping.SecretRefSource{ResolverKey: "token", Namespace: ns, Name: "cred", Key: "password"}

	// SAME resourceVersion on purpose: the value is the only difference, so only a value-sensitive
	// fingerprint can tell them apart.
	before := keyedSecret(ns, "cred", "100", map[string]string{"password": "hunter2"}, nil)
	after := keyedSecret(ns, "cred", "100", map[string]string{"password": "hunter3"}, nil)

	fpBefore, err := keyedHandler(t, keySecret("krateo-system"), before).fingerprintSource(context.Background(), src)
	require.NoError(t, err)
	fpAfter, err := keyedHandler(t, keySecret("krateo-system"), after).fingerprintSource(context.Background(), src)
	require.NoError(t, err)

	require.NotEqual(t, fpBefore, fpAfter,
		"a changed value produced the same fingerprint, so a rotation would never be pushed")
}

// A KEY THAT STOPS BEING CARRIED is a change the vendor needs to hear about, and it must not read as an
// empty value -- which is what the presence marker in the fingerprint is for.
func TestARemovedKeyIsNotAnEmptyValue(t *testing.T) {
	const ns = "team-a"
	src := fieldmapping.SecretRefSource{ResolverKey: "token", Namespace: ns, Name: "cred", Key: "password"}

	empty := keyedSecret(ns, "cred", "100", map[string]string{"password": ""}, nil)
	absent := keyedSecret(ns, "cred", "100", map[string]string{"other": "x"}, nil)

	fpEmpty, err := keyedHandler(t, keySecret("krateo-system"), empty).fingerprintSource(context.Background(), src)
	require.NoError(t, err)
	fpAbsent, err := keyedHandler(t, keySecret("krateo-system"), absent).fingerprintSource(context.Background(), src)
	require.NoError(t, err)

	require.NotEqual(t, fpEmpty, fpAbsent, "an absent key and an empty value must not fingerprint alike")
}

// WITHOUT THE KEY THE DETECTOR IS OFF, NOT FALLING BACK. A fallback to the old scheme would reinstate
// the defect on every resource whose key is missing, and would do it invisibly: the digest would still
// be written, still be the right length, and still look like a working detector.
func TestAMissingKeyIsAnErrorAndNotAFallback(t *testing.T) {
	const ns = "team-a"
	src := fieldmapping.SecretRefSource{ResolverKey: "token", Namespace: ns, Name: "cred", Key: "password"}
	secret := keyedSecret(ns, "cred", "100", map[string]string{"password": "hunter2"}, nil)

	// The referenced Secret is present; only the KEY Secret is missing.
	_, err := keyedHandler(t, secret).fingerprintSource(context.Background(), src)
	require.Error(t, err, "a missing key must fail the fingerprint rather than produce one")
	require.Contains(t, err.Error(), "resolver digest key",
		"the error must name the key, or an operator cannot tell this apart from an unreadable secret")
}

// AN UNCONFIGURED KEY SOURCE is the setter-was-never-called case. It must report that, not read a
// Secret named "".
func TestAnUnconfiguredKeySourceReportsItself(t *testing.T) {
	src := fieldmapping.SecretRefSource{ResolverKey: "token", Namespace: "team-a", Name: "cred", Key: "password"}
	// The REFERENCED secret exists, so the only thing missing is the key source. Without it this test
	// would pass on the referenced secret's own not-found error and prove nothing about the key.
	secret := keyedSecret("team-a", "cred", "100", map[string]string{"password": "hunter2"}, nil)
	h := &handler{logger: logging.NewNopLogger(), dynamicClient: fake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(), map[schema.GroupVersionResource]string{testSecretGVR: "SecretList"}, secret)}

	_, err := h.fingerprintSource(context.Background(), src)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no resolver digest key source is configured")
}
