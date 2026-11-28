//go:build unit

package deploy

import (
	"context"
	"testing"

	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Issue 951: SyncAuthSecretRBAC logged nothing, so a consumer could not tell whether a generated kind had
// been granted its credential access without correlating server-side creationTimestamps.
//
// Two properties, and they are kept apart on purpose:
//
//   - the line DISTINGUISHES "wrote something" from "found it all in place" -- a line that cannot is the same
//     defect one level up;
//   - the logging changed NOTHING about what the sync writes. That test compares the objects, never the text,
//     so rewording a message cannot break it.

type logEntry struct {
	level string
	msg   string
	kv    map[string]any
}

type levelLogger struct{ entries *[]logEntry }

func (l levelLogger) add(level, msg string, kv []any) {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			m[k] = kv[i+1]
		}
	}
	*l.entries = append(*l.entries, logEntry{level: level, msg: msg, kv: m})
}
func (l levelLogger) Info(msg string, kv ...any)           { l.add("info", msg, kv) }
func (l levelLogger) Debug(msg string, kv ...any)          { l.add("debug", msg, kv) }
func (l levelLogger) Warn(msg string, kv ...any)           { l.add("warn", msg, kv) }
func (l levelLogger) Error(_ error, msg string, kv ...any) { l.add("error", msg, kv) }
func (l levelLogger) WithValues(_ ...any) logging.Logger   { return l }
func (l levelLogger) WithName(_ string) logging.Logger     { return l }

// noopUpdateClient models an apiserver that persists nothing for a byte-identical write: Update returns
// success and leaves the resourceVersion as sent, which is how kubecli.Apply reads ApplyUnchanged. The fake
// client bumps the resourceVersion on a no-op Update, so without this the "already present" outcome is
// unreachable under it (see the ApplyUnchanged comment in the kube package).
func noopUpdateClient(t *testing.T) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(rbacScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.UpdateOption) error {
				return nil
			},
		}).Build()
}

// Each assertion was seen to fail on its own: making the already-present branch log at Info trips the level
// check, and giving it the created branch's text while leaving it at Debug trips the NotEqual on the messages.
func TestSyncAuthSecretRBAC_LogDistinguishesCreatedFromAlreadyPresent(t *testing.T) {
	kube := noopUpdateClient(t)
	sa := types.NamespacedName{Namespace: "rdc-system", Name: "rdc"}
	roleName := "widgets-example.io-v1alpha1-authsecrets"
	refs := map[string][]string{"tenant-a": {"creds"}}
	ctx := context.Background()

	var first, second []logEntry
	_, err := SyncAuthSecretRBAC(ctx, kube, roleName, refs, nil, sa, levelLogger{&first},
		"kind", "Widget", "paths", AuthSecretRefPathStrings())
	require.NoError(t, err)
	_, err = SyncAuthSecretRBAC(ctx, kube, roleName, refs, []string{"tenant-a"}, sa, levelLogger{&second},
		"kind", "Widget", "paths", AuthSecretRefPathStrings())
	require.NoError(t, err)

	require.Len(t, first, 1, "one line per namespace on the creating pass")
	require.Len(t, second, 1, "one line per namespace on the already-present pass")

	created, present := first[0], second[0]
	require.Equal(t, "info", created.level, "a pass that wrote a Role must be visible on a default install")
	require.Equal(t, "debug", present.level, "a pass that wrote nothing recurs every reconcile and must not log at Info")
	require.NotEqual(t, created.msg, present.msg,
		"the created and already-present lines must differ in text, or a consumer cannot tell them apart")
	require.Equal(t, "created", created.kv["roleOp"])
	require.Equal(t, "created", created.kv["roleBindingOp"])
	require.Equal(t, "unchanged", present.kv["roleOp"])
	require.Equal(t, "unchanged", present.kv["roleBindingOp"])

	// What a consumer needs on EITHER line: which kind, which namespace, which role, which paths.
	for _, e := range []logEntry{created, present} {
		require.Equal(t, "Widget", e.kv["kind"])
		require.Equal(t, "tenant-a", e.kv["namespace"])
		require.Equal(t, roleName, e.kv["role"])
		require.Equal(t, 1, e.kv["secrets"])
		require.NotEmpty(t, e.kv["paths"])
	}
}

// A Role whose CONTENT changed is a write, so it must log like a creation, not like a no-op.
func TestSyncAuthSecretRBAC_LogTreatsAContentChangeAsAWrite(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(rbacScheme(t)).Build()
	sa := types.NamespacedName{Namespace: "rdc-system", Name: "rdc"}
	ctx := context.Background()
	var entries []logEntry
	l := levelLogger{&entries}

	_, err := SyncAuthSecretRBAC(ctx, kube, "r-authsecrets", map[string][]string{"ns": {"a"}}, nil, sa, l)
	require.NoError(t, err)
	_, err = SyncAuthSecretRBAC(ctx, kube, "r-authsecrets", map[string][]string{"ns": {"a", "b"}}, []string{"ns"}, sa, l)
	require.NoError(t, err)

	require.Len(t, entries, 2)
	require.Equal(t, "info", entries[1].level)
	require.Equal(t, "updated", entries[1].kv["roleOp"])
}

func TestSyncAuthSecretRBAC_LogsAPrunedNamespaceAtInfo(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(rbacScheme(t)).Build()
	sa := types.NamespacedName{Namespace: "rdc-system", Name: "rdc"}
	ctx := context.Background()
	var entries []logEntry
	l := levelLogger{&entries}

	prov, err := SyncAuthSecretRBAC(ctx, kube, "r-authsecrets", map[string][]string{"ns1": {"a"}, "ns2": {"b"}}, nil, sa, l)
	require.NoError(t, err)
	entries = nil
	_, err = SyncAuthSecretRBAC(ctx, kube, "r-authsecrets", map[string][]string{"ns1": {"a"}}, prov, sa, l)
	require.NoError(t, err)

	var removed []logEntry
	for _, e := range entries {
		if e.kv["namespace"] == "ns2" {
			removed = append(removed, e)
		}
	}
	require.Len(t, removed, 1, "the pruned namespace must be named exactly once")
	require.Equal(t, "info", removed[0].level)
}

// snapshot is every Role and RoleBinding the sync left behind, reduced to what it wrote.
type rbacSnapshot struct {
	Roles    map[string][]rbacv1.PolicyRule
	Bindings map[string][]rbacv1.Subject
}

func snapshotRBAC(t *testing.T, kube client.Client) rbacSnapshot {
	t.Helper()
	var roles rbacv1.RoleList
	require.NoError(t, kube.List(context.Background(), &roles))
	var bindings rbacv1.RoleBindingList
	require.NoError(t, kube.List(context.Background(), &bindings))
	s := rbacSnapshot{Roles: map[string][]rbacv1.PolicyRule{}, Bindings: map[string][]rbacv1.Subject{}}
	for _, r := range roles.Items {
		s.Roles[r.Namespace+"/"+r.Name] = r.Rules
	}
	for _, b := range bindings.Items {
		s.Bindings[b.Namespace+"/"+b.Name] = b.Subjects
	}
	return s
}

// The logging must not move what the sync does. This compares OBJECTS between a silent run and a recorded
// one, and never reads a message, so rewording a log line cannot break it.
func TestSyncAuthSecretRBAC_LoggingDoesNotChangeWhatIsWritten(t *testing.T) {
	sa := types.NamespacedName{Namespace: "rdc-system", Name: "rdc"}
	roleName := "widgets-example.io-v1alpha1-authsecrets"
	refs := map[string][]string{"ns1": {"a", "b"}, "ns2": {"c"}}
	ctx := context.Background()

	silent := fake.NewClientBuilder().WithScheme(rbacScheme(t)).Build()
	silentProv, err := SyncAuthSecretRBAC(ctx, silent, roleName, refs, nil, sa, logging.NewNopLogger())
	require.NoError(t, err)

	var entries []logEntry
	loud := fake.NewClientBuilder().WithScheme(rbacScheme(t)).Build()
	loudProv, err := SyncAuthSecretRBAC(ctx, loud, roleName, refs, nil, sa, levelLogger{&entries},
		"kind", "Widget", "paths", AuthSecretRefPathStrings())
	require.NoError(t, err)

	require.NotEmpty(t, entries, "the recorded run must have logged, or this compares two silent runs")
	require.Equal(t, silentProv, loudProv)
	got, want := snapshotRBAC(t, loud), snapshotRBAC(t, silent)
	require.Len(t, want.Roles, 2, "the silent run must have written both Roles")
	require.Equal(t, want, got)
}
