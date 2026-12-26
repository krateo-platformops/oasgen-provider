//go:build unit

package restdefinition

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/deploy"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/objects"
)

// makeControllerUnready puts the generated controller into the state issue 1394 is about: the Deployment
// EXISTS (so deployOk is true) and no replica passes the readiness probe.
//
// Set explicitly rather than taken from the fake client's defaults, and then asserted, because a fixture
// with 0 DESIRED replicas reads 0 == 0 and passes the readiness gate -- the branch under test would never
// be entered and the test would pass while asserting nothing.
func makeControllerUnready(t *testing.T, l *secretRefLoop) {
	t.Helper()
	dep := &appsv1.Deployment{}
	require.NoError(t, objects.CreateK8sObject(dep, targetGVRForTest(l.cr), types.NamespacedName{
		Namespace: l.cr.Namespace, Name: l.cr.Name + deploy.ControllerResourceSuffix}, RDCtemplateDeploymentPath))
	require.NoError(t, l.e.kube.Get(context.Background(), client.ObjectKeyFromObject(dep), dep),
		"the first reconcile must have deployed the controller")
	dep.Status = appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 0, AvailableReplicas: 0, UpdatedReplicas: 1}
	require.NoError(t, l.e.kube.Status().Update(context.Background(), dep))

	require.NotNil(t, dep.Spec.Replicas, "the fixture has no desired replica count")
	require.Equal(t, int32(1), *dep.Spec.Replicas, "0 desired would pass the readiness gate")
	require.Equal(t, int32(0), dep.Status.ReadyReplicas)
}

// observeDirectly calls Observe without the harness's reconcile(), which asserts that Observe reached the
// end of its drift checks -- it would refuse to let Observe stop at the readiness gate, which is the only
// state these tests are about.
func observeDirectly(t *testing.T, l *secretRefLoop) (bool, error) {
	t.Helper()
	fresh := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, l.e.kube.Get(context.Background(), client.ObjectKeyFromObject(l.cr), fresh))
	l.cr = fresh
	obs, err := l.e.Observe(context.Background(), l.cr)
	return obs.ResourceUpToDate, err
}

// TestAnUnreadyControllerWithItsRightsIntactStillWaits is the NEGATIVE CONTROL for the two tests below.
//
// A controller that is merely starting must keep answering "up to date", so the runtime waits in the
// observe path instead of attempting an Update on a rollout in progress. If the 1394 fix widened to every
// unready controller, this test fails -- which is the whole point of keeping it next to the others.
func TestAnUnreadyControllerWithItsRightsIntactStillWaits(t *testing.T) {
	l := newSecretRefLoop(t)
	_, _ = l.reconcile()
	makeControllerUnready(t, l)

	// The rights are present: nothing was deleted. Asserted rather than assumed, so that a harness that
	// stopped creating them would fail HERE rather than making the next two tests vacuous.
	var crs rbacv1.ClusterRoleList
	require.NoError(t, l.e.kube.List(context.Background(), &crs))
	backfill := deploy.BackfillClusterRoleName(targetGVRForTest(l.cr))
	var generated int
	for _, cr := range crs.Items {
		if cr.Name != backfill {
			generated++
		}
	}
	require.Equal(t, 1, generated, "the harness created no generated ClusterRole, so these tests prove nothing")

	upToDate, err := observeDirectly(t, l)
	require.NoError(t, err)
	require.True(t, upToDate, "a controller that is only starting must not trigger an Update")
}

// TestAnUnreadyControllerWithADeletedRightRequestsWork is issue 1394.
//
// A generated controller whose rights have been deleted can NEVER become ready: the readiness probe fails
// on an unreachable ownership Lease, which the namespaced Role is the only thing that grants. The provider
// answered "up to date" for that state, so no Update ran, so nothing re-rendered the rights -- a kind that
// stays broken for as long as the cluster stands. Measured on real damage: 82 minutes with Ready=True and
// no controller running, and only deleting the Deployment by hand repaired it.
func TestAnUnreadyControllerWithADeletedRightRequestsWork(t *testing.T) {
	l := newSecretRefLoop(t)
	_, _ = l.reconcile()
	makeControllerUnready(t, l)

	// DELETE WHAT THE SYSTEM PRODUCED, not a name rebuilt here. The names live in the YAML assets, and a
	// name retyped in this test could pass while matching nothing -- the test would then delete an object
	// that never existed and assert against a state it never created.
	// The cluster holds MORE than the generated ClusterRole: the backfill one is created too. The first
	// version of this test asserted a count of one and failed HERE, in its own setup, before reaching the
	// subject -- which is what the control was for. Excluded by its exported name helper rather than by a
	// name retyped here, so this cannot drift from what the backfill code actually creates.
	var crs rbacv1.ClusterRoleList
	require.NoError(t, l.e.kube.List(context.Background(), &crs))
	backfill := deploy.BackfillClusterRoleName(targetGVRForTest(l.cr))
	var generated []rbacv1.ClusterRole
	var seen []string
	for _, cr := range crs.Items {
		seen = append(seen, cr.Name)
		if cr.Name != backfill {
			generated = append(generated, cr)
		}
	}
	require.Len(t, generated, 1,
		"expected exactly one generated ClusterRole besides the backfill %q; found %v -- a changed set must fail here rather than let this test delete the wrong object", backfill, seen)
	victim := generated[0].DeepCopy()
	require.NoError(t, l.e.kube.Delete(context.Background(), victim))

	// POSITIVE CONTROL on the setup: it is really gone, so the probe below has something to find.
	err := l.e.kube.Get(context.Background(), client.ObjectKeyFromObject(victim), &rbacv1.ClusterRole{})
	require.True(t, apierrors.IsNotFound(err), "the ClusterRole was not actually deleted: %v", err)

	upToDate, err := observeDirectly(t, l)
	require.NoError(t, err)
	require.False(t, upToDate,
		"a controller that can never become ready because a rendered right is missing must request work, or nothing ever restores it (issue 1394)")
}

// failOnClusterRoleGet makes a plain read fail with something that is NOT a not-found.
type failOnClusterRoleGet struct {
	client.Client
}

func (c failOnClusterRoleGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*rbacv1.ClusterRole); ok {
		return apierrors.NewInternalError(context.DeadlineExceeded)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// TestARightsReadFailureIsNotReportedAsAMissingRight pins the property that the digest-key probe in the
// same package already states in a comment: "a transient read failure must not be reported as absence".
//
// Without it, one API blip on a starting controller redeploys the whole rendered set, and the state that
// looks exactly like the 1394 damage is manufactured by the check meant to detect it.
func TestARightsReadFailureIsNotReportedAsAMissingRight(t *testing.T) {
	l := newSecretRefLoop(t)
	_, _ = l.reconcile()
	makeControllerUnready(t, l)

	l.e.kube = failOnClusterRoleGet{Client: l.e.kube}

	upToDate, err := observeDirectly(t, l)
	require.Error(t, err, "a read failure must surface as an error, never as a missing right")
	require.False(t, upToDate, "an errored observation carries no verdict")
}

// A probe that cannot render the set knows nothing about the cluster, and must leave Observe exactly as it
// found it.
//
// THIS TEST EXISTS BECAUSE ITS ABSENCE COST A CI ROUND. Wiring the probe in with one error path made every
// render failure fail Observe, which broke TestObserveReportsAnUnreadyControllerAsExisting -- an older test
// whose fixture ships no RBAC assets at all. That test still guards the behaviour, but only INCIDENTALLY:
// it would stop covering this the moment someone gave its fixture assets, and nothing would say so. This
// one states the requirement on purpose.
//
// Note the assertion is NOT merely "no error". It is that the verdict is the one the branch gave before
// this probe existed -- still waiting, still up to date. "Did not crash" would also pass if the probe
// started reporting a healthy set as missing whenever the assets were unreadable, which is the opposite
// mistake and the more expensive one.
func TestAnUnrenderableProbeLeavesTheObservationAsItWas(t *testing.T) {
	l := newSecretRefLoop(t)
	_, _ = l.reconcile()
	makeControllerUnready(t, l)

	// PREMISE: with the assets in place this fixture reaches the probe and finds the set complete, so the
	// difference below is caused by the asset path and nothing else.
	upToDateBefore, errBefore := observeDirectly(t, l)
	require.NoError(t, errBefore, "premise: with assets present this fixture must observe cleanly")
	require.True(t, upToDateBefore, "premise: an unready controller with its rights intact waits")

	// Not t.Parallel: this is a package-level var and the tests in this file share the process.
	restore := RDCrbacConfigFolder
	t.Cleanup(func() { RDCrbacConfigFolder = restore })
	RDCrbacConfigFolder = filepath.Join(t.TempDir(), "no-assets-here")

	upToDate, err := observeDirectly(t, l)
	require.NoError(t, err,
		"an unreadable asset path made Observe fail. The probe is a diagnostic: it reports on the wait, it "+
			"must not break it. Route render failures through deploy.ErrRBACUnrenderable and fall through.")
	require.True(t, upToDate,
		"the probe could not render the set, so it learned nothing -- and an unknown must not be reported as "+
			"a missing right. Observe must give the same verdict it gave before the probe existed.")
}
