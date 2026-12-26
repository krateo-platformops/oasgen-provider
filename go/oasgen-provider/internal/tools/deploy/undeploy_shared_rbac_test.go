package deploy

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A RestDefinition that does not own the generated CRD must not delete the RBAC that serves the kind.
//
// All five of those objects -- ServiceAccount, ClusterRole, ClusterRoleBinding, Role, RoleBinding --
// render their name as `{resource}-{apiGroup}-{apiVersion}`, with the RestDefinition's own name nowhere in
// it. So a refused copy and the owner produce BYTE-IDENTICAL names, and the copy's teardown removes the
// WORKING installation's access. Measured on two clusters by a consumer session: 50 of the owner's objects
// gone when the copy was in another namespace, 125 when it shared one, generated controllers dropping from
// 25 of 25 Ready to 0 of 25, CRDs untouched.
//
// THE ASSERTION IS ON WHAT THE API SERVER IS ASKED TO DELETE, not on what some local map records. An
// interceptor is the only channel that carries the distinction: code that "decided not to delete" and code
// that deleted something look identical from the options struct.
//
// WHY THE OWNER ARM IS NOT DECORATION: without it this test passes against an Undeploy that deletes
// nothing at all, which would be a different and equally bad defect. One arm proves the copy spares the
// shared names, the other proves the owner still cleans up.
func TestANonOwnerDoesNotDeleteTheSharedRBAC(t *testing.T) {
	const sharedName = "repositories-github.krateo.io-v1alpha1"

	run := func(t *testing.T, skipShared bool) (deleted []string) {
		t.Helper()
		rec := func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleted = append(deleted, obj.GetName())
			return c.Delete(ctx, obj, opts...)
		}
		kube := fake.NewClientBuilder().WithScheme(newRepoScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{Delete: rec}).Build()

		err := Undeploy(context.Background(), kube, UndeployOptions{
			KubeClient:             kube,
			GVR:                    repoGVR,
			GVK:                    repoGVK,
			NamespacedName:         types.NamespacedName{Namespace: "ns-second", Name: "repo-def"},
			RBACFolderPath:         "testdata",
			DeploymentTemplatePath: "testdata/deploy.yaml",
			ConfigmapTemplatePath:  "testdata/cm.yaml",
			Log:                    func(msg string, kv ...any) {},
			SkipCRD:                true,
			SkipDeploy:             false,
			SkipSharedRBAC:         skipShared,
		})
		if err != nil {
			t.Fatalf("Undeploy must not fail here; the fault under test is what it DELETES, not whether it "+
				"errors: %v", err)
		}
		return deleted
	}

	has := func(names []string, want string) bool {
		for _, n := range names {
			if n == want {
				return true
			}
		}
		return false
	}
	countShared := func(names []string) (n int) {
		for _, name := range names {
			if name == sharedName {
				n++
			}
		}
		return n
	}

	t.Run("a non-owner leaves every shared name alone", func(t *testing.T) {
		deleted := run(t, true)

		if n := countShared(deleted); n != 0 {
			t.Errorf("a refused copy asked the API server to delete %q %d time(s). Those names belong to the "+
				"RestDefinition that OWNS the kind, so this revokes a live installation's access: %v",
				sharedName, n, deleted)
		}
	})

	t.Run("CONTROL -- the owner still deletes them, so the guard is not just 'delete nothing'", func(t *testing.T) {
		deleted := run(t, false)

		if n := countShared(deleted); n == 0 {
			t.Errorf("the OWNER must still clean up its RBAC, otherwise every deleted RestDefinition leaks a "+
				"ClusterRole; deletes seen: %v", deleted)
		}
	})

	t.Run("a non-owner DOES still delete what carries its own name", func(t *testing.T) {
		deleted := run(t, true)

		// `<name>-controller`, unique to this RestDefinition: leaving these behind would be a leak with no
		// upside, and skipping them would make the guard far too broad.
		if !has(deleted, "repo-def"+ControllerResourceSuffix) {
			t.Errorf("the copy's OWN Deployment/ConfigMap are named from the RestDefinition and must still be "+
				"removed; deletes seen: %v", deleted)
		}
		for _, n := range deleted {
			if strings.Contains(n, "github.krateo.io") {
				t.Errorf("no deleted name may contain the API group, which is the marker of a kind-derived "+
					"shared name: %q", n)
			}
		}
	})
}
