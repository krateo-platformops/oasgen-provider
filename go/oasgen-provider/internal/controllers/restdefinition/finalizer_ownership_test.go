//go:build unit || integration

package restdefinition

import (
	"context"
	"errors"
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/crd"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ISSUE 1383: a RestDefinition refused this CRD -- told so by name, for not owning it -- counted the
// OWNER'S instances as its own, held the restresources finalizer for a delete that should be a no-op, and
// could never go away. Measured by a consumer: a refused definition still in deletion 35 minutes later.

// fzCRDOwnedBy is fzCRD with the owner annotation the provider stamps on every generated CRD.
func fzCRDOwnedBy(owner string) *apiextensionsv1.CustomResourceDefinition {
	c := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "pets.petstore.krateo.io"},
	}
	if owner != "" {
		c.Annotations = map[string]string{crd.OwnerAnnotation: owner}
	}
	return c
}

// listMustNotRun fails the test if anything lists the generated Kind. The ASSERTION IS THE ORDERING, which
// is the entire fix: ownership has to be decided BEFORE the count, not corrected after it. A test that only
// checked the finalizer was gone would also pass if the count ran first and was then overridden, and that
// version still errors on the "not yet discoverable" path -- the second face of this bug.
func listMustNotRun(t *testing.T) interceptor.Funcs {
	t.Helper()
	return interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if ul, ok := list.(*unstructured.UnstructuredList); ok && isPetList(ul) {
				t.Errorf("the generated Kind was listed: ownership must be decided before the count")
			}
			return c.List(ctx, list, opts...)
		},
	}
}

func TestANonOwnerDoesNotCountTheOwnersInstances(t *testing.T) {
	cr := fzDefinition(true) // krateo-system/petstore, holding the finalizer it can never shed
	kube, live := fzLive(t, cr, listMustNotRun(t), fzCRDOwnedBy("other-namespace/the-real-owner"))

	require.NoError(t, manageFinalizers(context.Background(), kube, live, func(string, ...any) {}),
		"a refused definition's delete is a no-op and must not error")

	assert.False(t, meta.FinalizerExists(live, restresourcesStillExistFinalizer),
		"the finalizer must be released: these instances belong to other-namespace/the-real-owner")

	// And it must be PERSISTED, not merely dropped from the in-memory copy -- the apiserver is what
	// releases the object.
	stored := fzDefinition(false)
	require.NoError(t, kube.Get(context.Background(), client.ObjectKeyFromObject(cr), stored))
	assert.False(t, meta.FinalizerExists(stored, restresourcesStillExistFinalizer),
		"the removal was not written back")
}

// THE STATE A CONSUMER ACTUALLY MEASURED, which is not the one above.
//
// On the refused, stuck definitions the finalizer present was `managedresource.krateo.io/finalizer` -- the
// reconciler's own -- and NOT the restresources one, which sat on the owner. That matters because it means
// the wedge is not "a finalizer this function can remove". The chain is:
//
//	manageFinalizers errors  ->  OBSERVE fails (restdefinition.go:510-513)  ->  Delete is never called
//	                         ->  the reconciler never releases managedresource.krateo.io/finalizer
//	                         ->  the object stays in Terminating for ever
//
// So the fix works by removing the ERROR that blocks the path that removes that finalizer, not by removing
// the finalizer itself -- which is the reconciler's to release and none of this function's business.
//
// The mutation control is built in: with the ownership gate removed, the list below runs, returns a
// no-match while the CRD exists, and this function returns "not yet discoverable although its CRD exists"
// -- the exact message the consumer read. So NoError here is the whole assertion.
func TestANonOwnerWithOnlyTheReconcilersFinalizerStopsErroring(t *testing.T) {
	cr := fzDefinition(false) // NO restresources finalizer: the measured state
	kube, live := fzLive(t, cr, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if ul, ok := list.(*unstructured.UnstructuredList); ok && isPetList(ul) {
				return noMatchErr()
			}
			return c.List(ctx, list, opts...)
		},
	}, fzCRDOwnedBy("other-namespace/the-real-owner"))

	err := manageFinalizers(context.Background(), kube, live, func(string, ...any) {})

	require.NoError(t, err,
		"a non-owner must not error here: the error is what fails Observe, and a failed Observe means "+
			"Delete is never called, so the reconciler never releases its own finalizer")
	assert.False(t, meta.FinalizerExists(live, restresourcesStillExistFinalizer),
		"nothing should have been added")
}

// THE CONTROL, and the more important of the two: the owner's own finalizer must still be held while its
// instances live. Without this, "release the finalizer when not the owner" could have been implemented as
// "release the finalizer", which deletes a RestDefinition out from under live instances -- a worse bug
// than the one being fixed.
func TestTheOwnersFinalizerIsStillHeldWhileInstancesLive(t *testing.T) {
	cr := fzDefinition(true)
	kube, live := fzLive(t, cr, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if ul, ok := list.(*unstructured.UnstructuredList); ok && isPetList(ul) {
				ul.Items = []unstructured.Unstructured{{Object: map[string]interface{}{
					"apiVersion": "petstore.krateo.io/v1alpha1",
					"kind":       "Pet",
					"metadata":   map[string]interface{}{"name": "fido", "namespace": "krateo-system"},
				}}}
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	}, fzCRDOwnedBy("krateo-system/petstore")) // this definition IS the owner

	require.NoError(t, manageFinalizers(context.Background(), kube, live, func(string, ...any) {}))

	assert.True(t, meta.FinalizerExists(live, restresourcesStillExistFinalizer),
		"the owner has a live instance, so its finalizer must stay")
}

// An unreadable owner must fall through to the count rather than being treated as foreign. The safe
// direction here is the opposite of the usual one: calling an unknown owner "not mine" would remove a
// guard that protects an owner's live instances.
func TestAnUnreadableOwnerFallsThroughToTheCount(t *testing.T) {
	cr := fzDefinition(true)
	listed := false
	kube, live := fzLive(t, cr, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*apiextensionsv1.CustomResourceDefinition); ok {
				return errors.New("forbidden: cannot read customresourcedefinitions")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if ul, ok := list.(*unstructured.UnstructuredList); ok && isPetList(ul) {
				listed = true
				ul.Items = []unstructured.Unstructured{{Object: map[string]interface{}{
					"apiVersion": "petstore.krateo.io/v1alpha1",
					"kind":       "Pet",
					"metadata":   map[string]interface{}{"name": "fido", "namespace": "krateo-system"},
				}}}
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	}, fzCRDOwnedBy("other-namespace/the-real-owner"))

	require.NoError(t, manageFinalizers(context.Background(), kube, live, func(string, ...any) {}))

	assert.True(t, listed, "an unreadable owner must not short-circuit the count")
	assert.True(t, meta.FinalizerExists(live, restresourcesStillExistFinalizer),
		"with the owner unknown and an instance live, the finalizer must be kept")
}

// isPetList matches the list manageFinalizers builds. IT DOES NOT HARDCODE "PetList": the function sets the
// list's GVK from the ITEM kind (`uli.SetGroupVersionKind(gvk)` with Kind "Pet"), so a predicate written
// for the conventional "PetList" matches nothing at all.
//
// That is not a detail -- it was a FALSE PASS. With the predicate wrong, listMustNotRun never fired, so the
// test claiming "ownership is decided before the count" asserted nothing and would have passed on any code.
// The two tests that NEEDED items also got none, counted zero instances, and failed. One mistake, two
// opposite symptoms, and only the failures were visible.
func isPetList(ul *unstructured.UnstructuredList) bool {
	k := ul.GetKind()
	return k == "Pet" || k == "PetList"
}
