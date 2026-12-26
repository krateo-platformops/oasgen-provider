package deploy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
		// THESE OBJECTS MUST EXIST OR THE TEST PROVES NOTHING. kubecli.Uninstall does a Get first and
		// returns nil on IsNotFound, so against an empty fake client it issues no Delete at all and
		// "nothing was deleted" is trivially true. The first run of this test did exactly that: the
		// subject arm passed while recording zero deletes, and only the owner control caught it.
		sch := newRepoScheme(t)
		if err := corev1.AddToScheme(sch); err != nil {
			t.Fatal(err)
		}
		if err := rbacv1.AddToScheme(sch); err != nil {
			t.Fatal(err)
		}
		if err := appsv1.AddToScheme(sch); err != nil {
			t.Fatal(err)
		}
		shared := func(ns string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: sharedName, Namespace: ns}
		}
		// THESE NAMES COME FROM testdata/, WHICH DOES NOT NAME THESE TWO THE WAY THE SHIPPED TEMPLATES DO.
		// testdata/deploy.yaml renders `{resource}-{apiVersion}-controller` and testdata/cm.yaml renders
		// `{resource}-{apiVersion}-configmap`; the shipped assets/rdc templates render `{{ .name }}` and
		// `{{ .name }}-configmap`, the RestDefinition's own name. A fixture has to match the templates it is
		// GIVEN, and getting this wrong made two runs of this test delete nothing at all: Uninstall does a Get
		// first, so it looked up names no object carried and issued no DELETE. The arm still "passed".
		// TestTheShippedTemplatesStillSplitSharedFromOwnNames below pins the shipped naming itself.
		depMeta := metav1.ObjectMeta{Name: "repositories-v1alpha1-controller", Namespace: "ns-second"}
		cmMeta := metav1.ObjectMeta{Name: "repositories-v1alpha1-configmap", Namespace: "ns-second"}
		kube := fake.NewClientBuilder().WithScheme(sch).
			WithObjects(
				&corev1.ServiceAccount{ObjectMeta: shared("ns-second")},
				&rbacv1.Role{ObjectMeta: shared("ns-second")},
				&rbacv1.RoleBinding{ObjectMeta: shared("ns-second")},
				&rbacv1.ClusterRole{ObjectMeta: shared("")},
				&rbacv1.ClusterRoleBinding{ObjectMeta: shared("")},
				&appsv1.Deployment{ObjectMeta: depMeta},
				&corev1.ConfigMap{ObjectMeta: cmMeta},
			).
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

		// GUARD AGAINST A VACUOUS PASS: if nothing at all was deleted, "no shared name was deleted" is
		// true for the wrong reason and this arm is measuring an inert fixture, not the code.
		if len(deleted) == 0 {
			t.Fatal("no DELETE reached the API server at all, so this arm proves nothing: the fixture is not " +
				"exercising Undeploy's teardown")
		}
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
		if !has(deleted, "repositories-v1alpha1-controller") || !has(deleted, "repositories-v1alpha1-configmap") {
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

// TestTheShippedTemplatesStillSplitSharedFromOwnNames pins the PREMISE the guard rests on.
//
// The guard is only correct because of how the shipped templates name things: the five RBAC objects from
// the GVR, so they are shared with the owner and must not be touched by a copy; the Deployment and
// ConfigMap from the RestDefinition, so they are this copy's own and must still go. If a future change
// renamed the Deployment to a GVR-derived name, the guard would silently start leaving a copy's own
// Deployment behind -- or worse, a copy would start deleting the owner's. Nothing else in the suite would
// notice, because every other test here is given testdata/ templates, which name those two differently
// from the shipped ones. That difference is exactly what made this test's first two runs measure nothing.
func TestTheShippedTemplatesStillSplitSharedFromOwnNames(t *testing.T) {
	const assets = "../../../../../helm/oasgen-provider/assets/rdc"

	firstName := func(t *testing.T, rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(assets, rel))
		if err != nil {
			// A SKIP HERE WOULD BE THE WORST OUTCOME. `go test` always runs with the package directory as
			// the working directory, so this path is deterministic (verified: five levels up reaches
			// helm/, four does not). Skipping on an unreadable template would make the whole test report
			// ok while asserting nothing -- and since the unfiltered package run is not verbose, `ok` is
			// all anyone would ever see. If the chart moves, this must fail loudly and be repointed.
			t.Fatalf("cannot read the shipped template %s: %v -- this test exists to pin chart naming and "+
				"must never pass by not finding it", rel, err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "name:") {
				return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "name:"))
			}
		}
		t.Fatalf("no name: field in %s", rel)
		return ""
	}

	// Shared: every one of these must render from the GVR, which is why a non-owner must leave them.
	for _, f := range []string{"rbac/serviceaccount.yaml", "rbac/clusterrole.yaml", "rbac/clusterrolebinding.yaml",
		"rbac/role.yaml", "rbac/rolebinding.yaml"} {
		got := firstName(t, f)
		if !strings.Contains(got, ".resource") || !strings.Contains(got, ".apiGroup") {
			t.Errorf("%s must still be named from the GVR, or the SkipSharedRBAC guard is guarding the wrong "+
				"objects; got %q", f, got)
		}
		if strings.Contains(got, ".name") {
			t.Errorf("%s now contains the RestDefinition name, which would make it unique per definition and "+
				"the guard unnecessary for it; got %q", f, got)
		}
	}

	// Own: these must render from the RestDefinition, which is why a non-owner must still delete them.
	for _, f := range []string{"deployment.yaml", "configmap.yaml"} {
		got := firstName(t, f)
		if !strings.Contains(got, ".name") {
			t.Errorf("%s must still be named from the RestDefinition; if it became GVR-derived, a refused copy "+
				"would delete the OWNER's, and the guard does not cover it; got %q", f, got)
		}
		if strings.Contains(got, ".apiGroup") {
			t.Errorf("%s is now GVR-derived and is NOT covered by SkipSharedRBAC: a refused copy would remove "+
				"the owner's; got %q", f, got)
		}
	}
}
