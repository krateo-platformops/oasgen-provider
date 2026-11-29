package getter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
)

type fixedPluralizer struct{}

func (fixedPluralizer) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: strings.ToLower(gvk.Kind) + "s"}, nil
}

func restDef(kind string, block map[string]interface{}) *unstructured.Unstructured {
	res := map[string]interface{}{"kind": kind}
	if block != nil {
		res["absenceIsAuthoritative"] = block
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "ogen.krateo.io/v1alpha1",
		"kind":       "RestDefinition",
		"metadata":   map[string]interface{}{"name": "def-" + kind},
		"spec":       map[string]interface{}{"resourceGroup": "test.io", "oasPath": "/x", "resource": res},
	}}
}

func graceFor(t *testing.T, objs ...runtime.Object) (time.Duration, error) {
	t.Helper()
	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme, map[schema.GroupVersionResource]string{
		{Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions"}: "RestDefinitionList",
	}, objs...)
	g := &dynamicGetter{dynamicClient: client, pluralizer: fixedPluralizer{}}
	return RecoveryGracePeriod(context.Background(), g,
		schema.GroupVersionResource{Group: "test.io", Version: "v1", Resource: "testresources"})
}

func TestRecoveryGracePeriod(t *testing.T) {
	t.Run("declared after is passed through", func(t *testing.T) {
		d, err := graceFor(t, restDef("TestResource", map[string]interface{}{"after": "30m", "matchFieldsAreImmutable": true}))
		require.NoError(t, err)
		assert.Equal(t, 30*time.Minute, d)
	})
	t.Run("block without after is ZERO, not a guessed number", func(t *testing.T) {
		d, err := graceFor(t, restDef("TestResource", map[string]interface{}{"matchFieldsAreImmutable": true}))
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), d)
	})
	t.Run("no block is zero", func(t *testing.T) {
		d, err := graceFor(t, restDef("TestResource", nil))
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), d)
	})
	t.Run("no definition for the kind is zero", func(t *testing.T) {
		d, err := graceFor(t)
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), d)
	})
	t.Run("another kind's block is not this kind's", func(t *testing.T) {
		d, err := graceFor(t,
			restDef("Other", map[string]interface{}{"after": "5m"}),
			restDef("TestResource", map[string]interface{}{"after": "30m"}))
		require.NoError(t, err)
		assert.Equal(t, 30*time.Minute, d)
		d, err = graceFor(t, restDef("Other", map[string]interface{}{"after": "5m"}))
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), d)
	})
	t.Run("a malformed after is an error, not a silent zero", func(t *testing.T) {
		_, err := graceFor(t, restDef("TestResource", map[string]interface{}{"after": "soon"}))
		require.Error(t, err)
	})
}

func TestGracePeriodOfNilAndUnsetIsZero(t *testing.T) {
	var nilBlock *AbsenceIsAuthoritative
	assert.Equal(t, time.Duration(0), nilBlock.GracePeriod())
	assert.Equal(t, time.Duration(0), (&AbsenceIsAuthoritative{}).GracePeriod())
	assert.Equal(t, 90*time.Second, (&AbsenceIsAuthoritative{After: &metav1.Duration{Duration: 90 * time.Second}}).GracePeriod())
}

// A Getter that cannot declare a window yields zero: every existing fake keeps working.
type plainGetter struct{}

func (plainGetter) Get(*unstructured.Unstructured) (*Info, error) { return nil, errors.New("unused") }

func TestRecoveryGracePeriodOfAGetterWithoutTheCapabilityIsZero(t *testing.T) {
	d, err := RecoveryGracePeriod(context.Background(), plainGetter{}, schema.GroupVersionResource{})
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), d)
}

// A failure to LIST definitions must reach the caller: swallowing it as zero would apply the runtime's 2m
// default to a kind that may have declared a longer window.
func TestRecoveryGracePeriodSurfacesAListFailure(t *testing.T) {
	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme, map[schema.GroupVersionResource]string{
		{Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions"}: "RestDefinitionList",
	})
	client.PrependReactor("list", "restdefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	g := &dynamicGetter{dynamicClient: client, pluralizer: fixedPluralizer{}}
	_, err := RecoveryGracePeriod(context.Background(), g,
		schema.GroupVersionResource{Group: "test.io", Version: "v1", Resource: "testresources"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "apiserver unavailable")
}
