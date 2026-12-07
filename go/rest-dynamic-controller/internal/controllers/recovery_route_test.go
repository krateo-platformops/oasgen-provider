//go:build unit || integration

package restResources

import (
	"errors"
	"strings"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Issue 1203, part 2: the message a failed status write produces must not promise a repopulation the kind
// cannot perform. Arms 1 and 2 are a TWIN on purpose: they share the get and its status addressing and
// differ ONLY in the findby, so a pass in arm 2 can only mean the predicate reads the findby.

const (
	repopulatedClaim = "status will be repopulated on the next reconcile"
	orphanedClaim    = "ORPHANED"
)

func thingMG(spec map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "example.krateo.io/v1alpha1",
		"kind":       "Thing",
		"metadata":   map[string]interface{}{"name": "t", "namespace": "n"},
		"spec":       spec,
	}}
}

// captureLogger records Error messages; everything else is the nop logger's.
type captureLogger struct {
	logging.Logger
	errs *[]string
}

func (c captureLogger) Error(_ error, msg string, _ ...any) { *c.errs = append(*c.errs, msg) }

// eventFor returns the Event message, and asserts the LOG says the same thing on the same axis: both
// channels carry the claim, so a test reading one could not catch the other drifting.
func eventFor(t *testing.T, res getter.Resource, mg *unstructured.Unstructured) string {
	t.Helper()
	h, evs := handlerForCreateGuard()
	var logs []string
	r, err := h.createReachedTheVendor(mg, res, errors.New("boom"), captureLogger{logging.NewNopLogger(), &logs})
	require.NoError(t, err)
	require.True(t, r.Requested, "the create must still be reported as requested: no re-create")
	all := evs.all()
	require.Len(t, all, 1)
	require.Len(t, logs, 1)
	orphanedEvent := strings.Contains(all[0].Message, orphanedClaim)
	assert.Equal(t, orphanedEvent, strings.Contains(logs[0], orphanedClaim), "log and Event must agree")
	assert.Equal(t, !orphanedEvent, strings.Contains(logs[0], "Status will be repopulated"),
		"the log must carry the repopulation claim exactly when the Event does")
	return all[0].Message
}

// ARM 1: no route.
func TestOrphanMessage_NoRoute(t *testing.T) {
	res := getter.Resource{
		AdditionalStatusFields: []string{"id"},
		VerbsDescription: []getter.VerbsDescription{
			{Action: "create", Method: "POST", Path: "/things/configurations"},
			{Action: "get", Method: "GET", Path: "/things/configurations/{id}"},
		},
	}
	msg := eventFor(t, res, thingMG(map[string]interface{}{"name": "x"}))
	assert.Contains(t, msg, orphanedClaim)
	assert.NotContains(t, msg, repopulatedClaim)
	assert.Contains(t, msg, "will not be retried")
}

// ARM 2: twin control. Same get, same status addressing; the only difference from arm 1 is the findby.
func TestOrphanMessage_RouteExistsWhenAFindbyIsDeclared(t *testing.T) {
	res := getter.Resource{
		AdditionalStatusFields: []string{"id"},
		VerbsDescription: []getter.VerbsDescription{
			{Action: "create", Method: "POST", Path: "/things/configurations"},
			{Action: "get", Method: "GET", Path: "/things/configurations/{id}"},
			{Action: "findby", Method: "GET", Path: "/things/configurations"},
		},
	}
	msg := eventFor(t, res, thingMG(map[string]interface{}{"name": "x"}))
	assert.Contains(t, msg, repopulatedClaim, "a declared findby is the recovery route; text unchanged")
	assert.NotContains(t, msg, orphanedClaim)
}

// ARM 3: a scope parameter from spec is NOT a route when the identifying segment comes from status, here
// bound through explicit mappings.
func TestOrphanMessage_ScopeParameterIsNotARoute(t *testing.T) {
	res := getter.Resource{
		AdditionalStatusFields: []string{"pushId"},
		VerbsDescription: []getter.VerbsDescription{
			{Action: "create", Method: "POST", Path: "/{scopeId}/pushes"},
			{
				Action: "get", Method: "GET", Path: "/{scopeId}/pushes/{pushId}",
				FieldMapping: []getter.FieldMappingItem{
					{InPath: "scopeId", InCustomResource: "spec.scopeId"},
					{InPath: "pushId", InCustomResource: "status.pushId"},
				},
			},
		},
	}
	msg := eventFor(t, res, thingMG(map[string]interface{}{"scopeId": "s1"}))
	assert.Contains(t, msg, orphanedClaim, "the spec-sourced scope must not clear the status-sourced identifier")
	assert.NotContains(t, msg, repopulatedClaim)
}

// A get addressed ENTIRELY from spec is a route (control for arm 3: the scope fixture differs from this one
// only in that pushId comes from status).
func TestOrphanMessage_SpecAddressedGetIsARoute(t *testing.T) {
	res := getter.Resource{
		AdditionalStatusFields: []string{"pushId"},
		VerbsDescription: []getter.VerbsDescription{
			{Action: "create", Method: "POST", Path: "/{scopeId}/pushes"},
			{
				Action: "get", Method: "GET", Path: "/{scopeId}/pushes/{pushId}",
				FieldMapping: []getter.FieldMappingItem{
					{InPath: "scopeId", InCustomResource: "spec.scopeId"},
					{InPath: "pushId", InCustomResource: "spec.pushId"},
				},
			},
		},
	}
	msg := eventFor(t, res, thingMG(map[string]interface{}{"scopeId": "s1", "pushId": "p1"}))
	assert.Contains(t, msg, repopulatedClaim)
}
