//go:build unit

package deploy

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func keyScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(sch))
	return sch
}

func existingKey(ns, rdName string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: DigestKeySecretName(rdName), Namespace: ns,
	}}
}

// PRESENT, ABSENT, AND UNREADABLE -- and the third is the one that matters most, because reporting a
// transient read failure as "missing" would flap every healthy resource of the kind into Creating.
func TestDigestKeySecretMissing(t *testing.T) {
	nn := types.NamespacedName{Namespace: "demo", Name: "member"}

	t.Run("present", func(t *testing.T) {
		kube := fake.NewClientBuilder().WithScheme(keyScheme(t)).
			WithObjects(existingKey("demo", "member")).Build()
		missing, err := DigestKeySecretMissing(context.Background(), kube, nn)
		require.NoError(t, err)
		require.False(t, missing)
	})

	t.Run("absent", func(t *testing.T) {
		// THE STATE FOUND ON A CLUSTER: the Secret deleted by hand, and nothing recreating it.
		kube := fake.NewClientBuilder().WithScheme(keyScheme(t)).Build()
		missing, err := DigestKeySecretMissing(context.Background(), kube, nn)
		require.NoError(t, err)
		require.True(t, missing, "a deleted key Secret must be reported as missing, or Update stays unreachable")
	})

	t.Run("unreadable is NOT missing", func(t *testing.T) {
		boom := errors.New("apiserver unavailable")
		kube := fake.NewClientBuilder().WithScheme(keyScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return boom
				},
			}).Build()
		missing, err := DigestKeySecretMissing(context.Background(), kube, nn)
		require.Error(t, err)
		require.ErrorIs(t, err, boom)
		require.False(t, missing,
			"a read failure reported as absence would recreate the key on every API blip, and a new key "+
				"makes every recorded digest adopt again")
	})

	t.Run("another RestDefinition's key does not count", func(t *testing.T) {
		// Control: the probe must look at THIS kind's Secret, not any Secret in the namespace.
		kube := fake.NewClientBuilder().WithScheme(keyScheme(t)).
			WithObjects(existingKey("demo", "account")).Build()
		missing, err := DigestKeySecretMissing(context.Background(), kube, nn)
		require.NoError(t, err)
		require.True(t, missing, "member's key is missing even though account's is present")
	})
}

// THE CALL SITE, because the defect WAS the absent call and nothing else.
//
// DigestKeySecretMissing can be perfect and change nothing: before this fix the provider already had
// every fact it needed and simply never asked. Observe's dry-run Deploy reports success whether or not
// the Secret exists, so no behavioural test of the existing path can fail. Only "is it consulted" can.
func TestObserveConsultsTheDigestKeySecret(t *testing.T) {
	src, err := os.ReadFile("../../controllers/restdefinition/restdefinition.go")
	require.NoError(t, err)

	require.Regexp(t, regexp.MustCompile(`deploy\.DigestKeySecretMissing\(`), string(src),
		"Observe no longer asks whether the key Secret exists; a deleted key Secret is then never "+
			"recreated, because the dry-run create in Deploy succeeds without creating it (issue 1365)")

	// And it must drive observeDrift rather than only a log line: logging it would leave Update
	// unreachable, which is the whole defect.
	window := regexp.MustCompile(`(?s)deploy\.DigestKeySecretMissing\(.{0,900}?observeDrift\(`)
	require.Regexp(t, window, string(src),
		"the missing key Secret is detected but does not lead to observeDrift, so Update -- the only "+
			"path that really creates it -- is still never reached")

	// NEGATIVE CONTROL: this file must not match a symbol that cannot exist, or the two assertions
	// above would pass against any file at all.
	require.NotRegexp(t, regexp.MustCompile(`deploy\.DigestKeySecretDefinitelyNotAThing\(`), string(src))
}

// A DOC COMMENT SEPARATED FROM ITS FUNCTION BY A BLANK LINE BELONGS TO NOTHING.
//
// Twice in one hour in this file: first a new function was inserted between EnsureDigestKeySecret's
// comment and its body, then the repair removed the function and left the blank line behind. Neither
// gofmt nor go vet nor the compiler says a word, and the file reads correctly to a human -- the comment
// is still directly above the function it describes. Only godoc disagrees, by attaching it to nothing.
//
// It matters here specifically: that comment is the argument for why this Secret is created-if-absent
// and never re-applied. Detached, the one function whose safety depends on being understood has no
// explanation attached to it at all.
//
// The first repair asserted "no other function sits in between", which was the property I had just
// changed and was true while the defect remained. This asserts adjacency, which is the property godoc
// actually uses.
func TestEveryFunctionInThisFileKeepsItsDocComment(t *testing.T) {
	const path = "digestkey.go"
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := strings.Split(string(raw), "\n")

	checked := 0
	for i, l := range lines {
		if !strings.HasPrefix(l, "func ") || i == 0 {
			continue
		}
		checked++
		prev := strings.TrimSpace(lines[i-1])
		require.Truef(t, strings.HasPrefix(prev, "//"),
			"%s is not preceded by a comment line, so its documentation is attached to nothing; "+
				"the line above it is %q", strings.SplitN(l, "(", 2)[0], prev)
	}
	// FLOOR: a read that silently returned nothing, or a file whose functions stopped matching the
	// prefix, would otherwise report every function as correctly documented by finding none.
	require.GreaterOrEqual(t, checked, 2, "only %d functions examined in %s", checked, path)
}
