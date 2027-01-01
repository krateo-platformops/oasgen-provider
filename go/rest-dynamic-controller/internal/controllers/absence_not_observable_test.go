package restResources

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	stringset "github.com/krateo-platformops/rest-dynamic-controller/internal/text"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Issue 1370: a vendor object that is SET and RESET, never created or destroyed, could never finish deleting.
// The measured case is Nova's quota set: DELETE /os-quota-sets/{tenant_id} reverts the project to the
// defaults, and GET answers 200 for every existing project with the effective quotas, so the deletion check
// read "still present" for ever. These arms drive the real deletion check (resolveDeleteOutcome ->
// externalResourceStillExists -> builder.APICallBuilder) with a get that answers 200 as Nova does.

// quotaInfo is the Nova quota shape: a get it needs for drift and update, an update, and a delete. No absence
// signal of any kind. absenceNotObservable is set on the delete verb when declared is true.
func quotaInfo(declared bool) *getter.Info {
	return &getter.Info{
		URL: "configmap://krateo-system/nova-quota/compute.json",
		Resource: getter.Resource{
			Kind:        "ComputeQuota",
			Identifiers: []string{"tenant_id"},
			VerbsDescription: []getter.VerbsDescription{
				{Action: "get", Method: "GET", Path: "/os-quota-sets/{tenant_id}"},
				{Action: "update", Method: "PUT", Path: "/os-quota-sets/{tenant_id}"},
				{Action: "delete", Method: "DELETE", Path: "/os-quota-sets/{tenant_id}", AbsenceNotObservable: declared},
			},
		},
	}
}

func quotaCR() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"spec":   map[string]interface{}{"tenant_id": "6f70656e737461636b20726f636b73"},
		"status": map[string]interface{}{},
	}}
}

// quotaGetClient is mockGetClient for the quota path, and it exists because of a trap worth knowing before
// touching any fixture here. The shared mock's RequestedParams declares only the Kmip fixture's placeholders
// (id, kmipId). With it, {tenant_id} stays unresolved, the resource reads as NOT ADDRESSABLE, and the deletion
// check releases through the #261 branch instead of the one under test. Arm 1 would then pass without the
// fix, and the control (arm 3) would release too: setup and subject would fail identically, so the result
// could not be read at all. Arm 3 asserts that the get IS dialled (calls == 1), which is what proves this
// mock addresses the object. Any new path in a fixture needs its placeholders declared the same way.
type quotaGetClient struct{ *mockGetClient }

func (q quotaGetClient) RequestedParams(httpMethod, path string) (stringset.StringSet, stringset.StringSet, stringset.StringSet, stringset.StringSet, error) {
	return stringset.NewStringSet("tenant_id"), nil, nil, nil, nil
}

// novaAfterReset answers the get as Nova does after the quota was reset: 200, with the effective quotas.
func novaAfterReset() quotaGetClient {
	return quotaGetClient{&mockGetClient{body: map[string]interface{}{"quota_set": map[string]interface{}{"id": "6f70656e737461636b20726f636b73", "cores": 20}}}}
}

// Arm 1 (the fix): the field is set, the delete answered 2xx, and no absence signal is declared, so the
// finalizer is released. calls == 0 is the discriminating half: the get is not consulted at all, so a 200
// that can only ever mean "present" cannot hold the finalizer.
func TestAbsenceNotObservableReleasesOnASuccessfulDelete(t *testing.T) {
	t.Attr("okf-feature", "absence-declarations")
	h := &handler{}
	cli := novaAfterReset()
	info := quotaInfo(true)

	err := h.resolveDeleteOutcome(context.Background(), setFor(info, cli), info, quotaCR(), nil, logging.NewNopLogger())

	assert.NoError(t, err, "the delete succeeded and the vendor cannot show absence: release the finalizer")
	assert.Zero(t, cli.calls, "the get must not be called when the vendor declares absence unobservable")
}

// Arm 3 (THE CONTROL): the same vendor without the field still hangs. Without this arm, arm 1 could pass
// because of something else this change touched, rather than because of the field.
func TestWithoutAbsenceNotObservableTheSameVendorStillHangs(t *testing.T) {
	h := &handler{}
	cli := novaAfterReset()
	info := quotaInfo(false)

	err := h.resolveDeleteOutcome(context.Background(), setFor(info, cli), info, quotaCR(), nil, logging.NewNopLogger())

	require.Error(t, err, "without the field a 200 after the delete is verifiable presence, as before")
	assert.Contains(t, err.Error(), "still present")
	assert.Equal(t, 1, cli.calls, "and the get WAS consulted, which is what makes this the control for arm 1")
}

// Arm 4: the field set and the delete FAILED. The finalizer is held and the vendor's error surfaces. The
// failure mode of this feature would be swallowing a real delete failure, so it is pinned for a 500 and for a
// refusal alike.
func TestAbsenceNotObservableNeverHidesAFailedDelete(t *testing.T) {
	t.Attr("okf-feature", "absence-declarations")
	for _, deleteErr := range []error{
		&restclient.StatusError{StatusCode: http.StatusInternalServerError},
		&restclient.StatusError{StatusCode: http.StatusForbidden},
		fmt.Errorf("connection refused"),
	} {
		t.Run(deleteErr.Error(), func(t *testing.T) {
			h := &handler{}
			cli := novaAfterReset()
			info := quotaInfo(true)

			err := h.resolveDeleteOutcome(context.Background(), setFor(info, cli), info, quotaCR(), deleteErr, logging.NewNopLogger())

			require.Error(t, err, "a failed delete must hold the finalizer, field or not")
			assert.ErrorIs(t, err, deleteErr, "and the vendor's own error is what surfaces")
		})
	}
}

// Only the DELETE verb's declaration counts. The CRD refuses the field elsewhere; this pins that the reader
// does not honour it from another verb either, so a hand-built definition cannot reach the release path.
func TestAbsenceNotObservableOnAnotherVerbIsNotHonoured(t *testing.T) {
	h := &handler{}
	cli := novaAfterReset()
	info := quotaInfo(false)
	info.Resource.VerbsDescription[0].AbsenceNotObservable = true // on the get, where the CRD refuses it

	err := h.resolveDeleteOutcome(context.Background(), setFor(info, cli), info, quotaCR(), nil, logging.NewNopLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "still present")
}
