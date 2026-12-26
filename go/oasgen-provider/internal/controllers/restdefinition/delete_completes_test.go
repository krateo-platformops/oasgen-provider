//go:build unit || integration

package restdefinition

import (
	"context"
	"testing"

	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
)

// ISSUE 1383, THE HALF THAT 1.23.0 DID NOT FIX. The counting half -- a non-owner no longer counts the
// owner's instances -- shipped in 1.23.0 and was announced as the repair. It was not: Delete carried a
// SECOND reason to fail on the same path, `skipDeploy || opts.SkipCRD`, and SkipCRD is set for every
// non-owner and for deletion-policy: orphan. Observe ends with `return ..., e.Delete(ctx, cr)`, so that
// error was Observe's error, the runtime requeued, and managedresource.krateo.io/finalizer was never
// released. The object stayed in Deleting exactly as before.
//
// WHY THE FIRST ATTEMPT'S TESTS DID NOT CATCH IT, because that is the lesson and not the bug: they
// exercised manageFinalizers, the function that was changed, and asserted the finalizer state it
// produces. They passed against code whose end-to-end behaviour was unchanged, because the second
// failure lived in a different function. A test that stops at the edit cannot see a defect one call
// further on.
//
// SO THIS FILE DOES TWO THINGS DELIBERATELY:
//  1. the matrix below drives e.Delete, where the decision is made;
//  2. TestObserveReportsWhatDeleteReturned drives Observe, to pin the LINK -- that Observe propagates
//     Delete's result rather than swallowing it. The link is what made the first fix hollow, so it gets
//     an assertion of its own rather than being taken as read.
//
// skipDeploy IS the instances-still-exist signal: `skipDeploy := meta.FinalizerExists(cr,
// restresourcesStillExistFinalizer)`, and manageFinalizers puts that finalizer there precisely when it
// counts live instances. Setting it directly tests the gate; the counting that leads to it is covered by
// finalizer_ownership_test.go. Stated so nobody reads these as testing the count.

// dcCRDOwnedBy returns the generated CRD, owned by `owner` ("" for no annotation at all).
func dcCRDOwnedBy(owner string) *apiextensionsv1.CustomResourceDefinition {
	c := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "pets.petstore.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "petstore.krateo.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: "pets", Singular: "pet", Kind: "Pet",
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1alpha1", Served: true, Storage: true},
			},
		},
	}
	if owner != "" {
		c.SetAnnotations(map[string]string{"krateo.io/owned-by-restdefinition": owner})
	}
	return c
}

// dcDeleting builds a RestDefinition that is being deleted, and the external to run it through.
//
// orphan adds krateo.io/deletion-policy: orphan, which makes meta.ShouldDelete false and so sets SkipCRD
// for the OWNER -- the second way into the branch this fix changes, and the one no consumer reported.
func dcDeleting(t *testing.T, crdOwner string, instancesLive, orphan bool) (*external, *definitionv1alpha1.RestDefinition) {
	t.Helper()

	cr := fzDefinition(instancesLive)
	now := metav1.Now()
	cr.SetDeletionTimestamp(&now)
	// The reconciler's own finalizer is what keeps a deleting object addressable; without one the fake
	// client drops the object on the first write and the assertions would read a vanished resource.
	meta.AddFinalizer(cr, "managedresource.krateo.io/finalizer")
	if orphan {
		cr.SetAnnotations(map[string]string{"krateo.io/deletion-policy": "orphan"})
	}

	// Undeploy READS THE RBAC TEMPLATES FROM DISK, and the package default points at a temp path that only
	// a running provider populates (`path.Join(os.TempDir(), "assets/rdc-rbac/")`). Without this override
	// Delete fails with "failed to read object template file: .../serviceaccount.yaml" BEFORE reaching the
	// branch these tests are about -- which is exactly how the first run of this file failed, and it would
	// have read as the fix not working. Same override as twocaller_rbac_test.go and the secretRef loop.
	// BOTH overrides are needed, not just the RBAC one. Undeploy reads the configmap template as well, and
	// taking only half of this pair is how the second run failed: the three tests whose instances do NOT
	// live got "failed to read object template file: .../configmap.yaml" and never reached the branch under
	// test, while the two with live instances passed -- because skipDeploy makes Undeploy skip the template
	// reads entirely. Two of five passing for a reason unrelated to the subject is the shape to watch for.
	prevRBAC, prevCM := RDCrbacConfigFolder, RDCtemplateConfigmapPath
	RDCrbacConfigFolder = "testdata/setup/rdc/rbac/"
	RDCtemplateConfigmapPath = "testdata/setup/rdc/configmap.yaml"
	t.Cleanup(func() { RDCrbacConfigFolder, RDCtemplateConfigmapPath = prevRBAC, prevCM })

	var msgs, lines []string
	e := externalForHashTest(t, cr, &msgs, &lines, dcCRDOwnedBy(crdOwner))
	return e, cr
}

// TestANonOwnerFinishesDeleting is THE SUBJECT. Pre-fix this returns "restResources still exist".
func TestANonOwnerFinishesDeleting(t *testing.T) {
	e, cr := dcDeleting(t, "alpha-second/petstore", false, false)

	err := e.Delete(context.Background(), cr)

	require.NoError(t, err,
		"a RestDefinition that does not own the generated CRD, and whose own instances do not exist, must "+
			"finish deleting. While Delete returns an error here, Observe returns it too, the runtime "+
			"requeues, and managedresource.krateo.io/finalizer is never released -- the object stays in "+
			"Deleting for ever, which is issue 1383.")
}

// TestAnOwnerWithLiveInstancesStillWaits is THE CONTROL. It must FAIL if the fix is written as
// "never error here", which is the obvious wrong way to make the subject pass.
func TestAnOwnerWithLiveInstancesStillWaits(t *testing.T) {
	e, cr := dcDeleting(t, "krateo-system/petstore", true, false)

	err := e.Delete(context.Background(), cr)

	require.Error(t, err,
		"an owner whose generated resources still exist must NOT finish deleting: dropping the CRD now "+
			"would take live objects with it. If this passes while the subject also passes, the fix has "+
			"removed the guard instead of narrowing it.")
	assert.Contains(t, err.Error(), "restResources still exist")
}

// TestAnOrphanedOwnerWithoutInstancesFinishesDeleting covers the second route into the branch, which no
// consumer reported and which the orphan support itself introduced: krateo.io/deletion-policy: orphan
// was added to stop the annotation being accepted-and-inert, and it set the same flag that errors here,
// exchanging a silent no-op for a permanent hang.
func TestAnOrphanedOwnerWithoutInstancesFinishesDeleting(t *testing.T) {
	e, cr := dcDeleting(t, "krateo-system/petstore", false, true)

	err := e.Delete(context.Background(), cr)

	require.NoError(t, err,
		"deletion-policy: orphan asks for the generated CRD to SURVIVE, not for the RestDefinition to "+
			"hang. Anyone setting orphan before renaming a CRD-owning release meets this.")
}

// TestAnOrphanedOwnerWithLiveInstancesStillWaits is the pair of the above, contributed as a case by the
// consumer session that found the defect: orphan must not become a way to skip the instance guard.
func TestAnOrphanedOwnerWithLiveInstancesStillWaits(t *testing.T) {
	e, cr := dcDeleting(t, "krateo-system/petstore", true, true)

	err := e.Delete(context.Background(), cr)

	require.Error(t, err, "orphan concerns the CRD's survival, not whether live instances are waited for")
}

// TestObserveReportsWhatDeleteReturned PINS THE LINK. Observe's deletion path ends with
// `return ..., e.Delete(ctx, cr)`; if that ever becomes a swallowed error or a bare nil, every assertion
// above keeps passing while the object hangs again. This is the assertion the first fix lacked.
func TestObserveReportsWhatDeleteReturned(t *testing.T) {
	e, cr := dcDeleting(t, "alpha-second/petstore", false, false)

	obs, err := e.Observe(context.Background(), cr)

	require.NoError(t, err,
		"Observe must not fail for a non-owner being deleted: its error is what stops the runtime "+
			"releasing its finalizer.")
	assert.False(t, obs.ResourceExists,
		"the deletion path reports the resource as gone, which is what lets the runtime finish")
}
