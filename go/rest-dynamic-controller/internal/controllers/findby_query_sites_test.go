//go:build unit || integration

package restResources

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"

	stringset "github.com/krateo-platformops/rest-dynamic-controller/internal/text"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// Issue 1090, the dispatch correlation-observe site.
//
// The correlation observe builds its own CallInfo with `Action: apiaction.FindBy` (dispatch.go) because the
// collection read is a read and must not auto-fill the dispatch's own POST parameters. That Action is what
// makes the findby-query withhold reach it. If a refactor stops setting it, the auto-fill silently returns
// on this path and nothing else fails, so this arm pins the OBSERVABLE: a query parameter that shares a name
// with a spec field is absent from the request the correlation observe sends, and the withhold is announced.

// capturingClient records the configuration of the call it receives and declares one query parameter.
type capturingClient struct {
	*recordingClient
	query     []string
	lastQuery map[string]string
}

func (c *capturingClient) RequestedParams(httpMethod, path string) (stringset.StringSet, stringset.StringSet, stringset.StringSet, stringset.StringSet, error) {
	return stringset.NewStringSet(), stringset.NewStringSet(c.query...), nil, nil, nil
}

func (c *capturingClient) Call(ctx context.Context, cli *http.Client, path string, conf *restclient.RequestConfiguration) (restclient.Response, error) {
	c.lastQuery = conf.Query
	return restclient.Response{ResponseBody: []interface{}{}}, nil
}

type fbPluralizer struct{}

func (fbPluralizer) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: strings.ToLower(gvk.Kind) + "s"}, nil
}

func TestDispatchCorrelationObserveDoesNotAutoFillItsQuery(t *testing.T) {
	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "test.example.org/v1",
		"kind":       "Widget",
		"metadata":   map[string]interface{}{"name": "w1", "namespace": "ns"},
		"spec":       map[string]interface{}{"token": "tok-1", "qvzmode": "mode-1"},
	}}
	info := &getter.Info{Resource: getter.Resource{VerbsDescription: []getter.VerbsDescription{{
		Action: "dispatch", Method: "POST", Path: "/run",
		Correlation: &getter.Correlation{
			FromSpec: "token", EchoedAt: "echo",
			Observe: getter.CorrelationObserve{Method: "GET", Path: "/runs"},
		},
	}}}}
	cli := &capturingClient{recordingClient: newRecordingClient(), query: []string{"qvzmode"}}
	evs := &recordingEvents{}
	h := &handler{
		logger:        logging.NewNopLogger(),
		eventRecorder: evs,
		pluralizer:    fbPluralizer{},
		dynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), cr.DeepCopy()),
	}

	_, handled, err := h.observeDispatch(context.Background(), cr, cli, &http.Client{}, info, logging.NewNopLogger())

	require.NoError(t, err)
	require.True(t, handled, "FIXTURE: the dispatch observe must have run, or this arm asserts nothing")
	require.NotNil(t, cli.lastQuery, "FIXTURE: the collection read must have been made")
	_, sent := cli.lastQuery["qvzmode"]
	assert.False(t, sent, "the correlation observe must not auto-fill a query parameter from a field of the same name")

	got := evs.all()
	require.Len(t, got, 1, "the withhold must be announced on this path")
	assert.Contains(t, got[0].Message, "qvzmode")
}

// The event-only announcer is used where the object must not be written (existence check, delete recovery).
// A handler with NO dynamic client or pluralizer would panic if it ever patched annotations, so reaching the
// assertions is itself the proof that it did not.
func TestEventOnlyAnnouncerWritesNothingToTheObject(t *testing.T) {
	evs := &recordingEvents{}
	h := &handler{logger: logging.NewNopLogger(), eventRecorder: evs}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "Widget", "metadata": map[string]interface{}{"name": "w1"}}}

	h.announceFindByQueryEventOnly(obj, &restclient.RequestConfiguration{}, logging.NewNopLogger())
	assert.Empty(t, evs.all(), "nothing withheld, nothing said")

	h.announceFindByQueryEventOnly(obj, &restclient.RequestConfiguration{FindByQueryNotFilled: []string{"qvzmode"}}, logging.NewNopLogger())
	require.Len(t, evs.all(), 1)
	assert.Contains(t, evs.all()[0].Message, "qvzmode")
	assert.Empty(t, obj.GetAnnotations(), "the object must be untouched")
}
