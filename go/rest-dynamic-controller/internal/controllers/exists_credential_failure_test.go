//go:build unit || integration

package restResources

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	ucontroller "github.com/krateo-platformops/unstructured-runtime/pkg/controller"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// failingGetter returns info AND err, the shape dynamicGetter.Get now has when the RestDefinition was
// decoded and the credential step then failed (issue 1019).
type failingGetter struct {
	info *getter.Info
	err  error
}

func (f failingGetter) Get(_ *unstructured.Unstructured) (*getter.Info, error) { return f.info, f.err }

// neverAnswerable: the get needs a status-sourced id and no findby is declared.
func neverAnswerable() getter.Resource {
	return getter.Resource{
		Kind: "GitPush",
		VerbsDescription: []getter.VerbsDescription{
			{Action: "get", Method: "GET", Path: "/pushes/{pushId}",
				FieldMapping: []getter.FieldMappingItem{{InPath: "pushId", InCustomResource: "status.pushId"}}},
		},
	}
}

// answerableKind: same get, but a findby exists, so nothing is permanent.
func answerableKind() getter.Resource {
	r := neverAnswerable()
	r.VerbsDescription = append(r.VerbsDescription, getter.VerbsDescription{Action: "findby", Method: "GET", Path: "/pushes"})
	return r
}

var errSecret = errors.New(`secrets "gh-token" is forbidden`)

// TestExistsCredentialFailureOnANeverAnswerableKind: the static spec is returned beside the credential
// error, so the kind says "never will" whatever the Secret's state.
func TestExistsCredentialFailureOnANeverAnswerableKind(t *testing.T) {
	// SETUP CONTROL: the predicate calls this shape permanent, and not the answerable one.
	_, _, perm := existenceIsPermanentlyUnanswerable(neverAnswerable(), nil)
	require.True(t, perm, "setup: neverAnswerable must be permanent")
	_, _, perm = existenceIsPermanentlyUnanswerable(answerableKind(), nil)
	require.False(t, perm, "setup: answerableKind must not be permanent")

	t.Run("get info fails (the measured :76 return)", func(t *testing.T) {
		h := existsHandler(failingGetter{info: &getter.Info{Resource: neverAnswerable()}, err: errSecret})
		ok, err := h.Exists(context.Background(), crWithKind("GitPush"))
		require.False(t, ok)
		require.Error(t, err)
		require.True(t, ucontroller.IsExistenceUnanswerable(err), "must be marked unanswerable: %v", err)
		require.ErrorIs(t, err, errSecret, "the credential cause must survive for the operator")
		require.Contains(t, err.Error(), "existence check: getting REST client info")
	})

	t.Run("answerable kind, same failure: stays bare (control)", func(t *testing.T) {
		h := existsHandler(failingGetter{info: &getter.Info{Resource: answerableKind()}, err: errSecret})
		_, err := h.Exists(context.Background(), crWithKind("GitPush"))
		require.Error(t, err)
		require.False(t, ucontroller.IsExistenceUnanswerable(err), "an answerable kind must keep escalating: %v", err)
		require.EqualError(t, err, "existence check: getting REST client info: "+errSecret.Error())
	})

	t.Run("no info returned (definition unreadable): stays bare", func(t *testing.T) {
		h := existsHandler(failingGetter{info: nil, err: errSecret})
		_, err := h.Exists(context.Background(), crWithKind("GitPush"))
		require.Error(t, err)
		require.False(t, ucontroller.IsExistenceUnanswerable(err))
	})

	t.Run("building the REST client for get fails (a later return)", func(t *testing.T) {
		// Info with no OAS document: the client build refuses.
		h := existsHandler(stubGetter{info: &getter.Info{Resource: neverAnswerable()}})
		_, err := h.Exists(context.Background(), crWithKind("GitPush"))
		require.Error(t, err)
		require.True(t, ucontroller.IsExistenceUnanswerable(err), "later returns must be marked too: %v", err)
		require.Contains(t, err.Error(), "existence check:")
	})

	t.Run("same later return, answerable kind: stays bare (control)", func(t *testing.T) {
		h := existsHandler(stubGetter{info: &getter.Info{Resource: answerableKind()}})
		_, err := h.Exists(context.Background(), crWithKind("GitPush"))
		require.Error(t, err)
		require.False(t, ucontroller.IsExistenceUnanswerable(err), "%v", err)
	})

	t.Run("a transient refusal is never double-marked", func(t *testing.T) {
		// A delegated observe on a never-answerable kind: the refusal is ExistenceUndetermined and must
		// not gain the permanent mark (the runtime reads a double mark as transient).
		res := neverAnswerable()
		res.ObserveApiRef = &getter.ApiRef{Name: "r", Namespace: "ns"}
		h := existsHandler(stubGetter{info: &getter.Info{Resource: res}})
		_, err := h.Exists(context.Background(), crWithKind("GitPush"))
		require.Error(t, err)
		require.False(t, ucontroller.IsExistenceUnanswerable(err), "%v", err)
	})
}
