//go:build unit

package restResources

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
)

// ISSUE 1213, THE GATE. UpdateBodyComplete counts the paths of the ASSEMBLED body, so a section the builder
// never assembled counted as zero pruned and the condition read True on a body that was missing it.

// SUBJECT: the update omits `properties`, nothing nested is pruned, and UpdateBodyComplete must not read True.
func TestUpdateBodyCompleteIsNotTrueWhenATopLevelFieldIsUnsendable(t *testing.T) {
	ci := unsendableCallInfo(t, unsendableDocOmitting, nil)
	mg := pruneMG(unsendableSpec())
	h, _ := latchedHandler(t, mg)
	conf := confFor(t, ci, mg)

	// SETUP: the prune alone WOULD have said clean, which is the measured false-clean.
	require.Empty(t, conf.Pruned.Removed, "SETUP: nothing nested is pruned")
	require.NotZero(t, conf.Pruned.Inspected, "SETUP: something was inspected, so this is not the nothing-inspected arm")
	require.Equal(t, []string{"properties"}, conf.Unsendable.Fields, "SETUP: the sendability report found the field")

	announceTo(t, h, mg, conf)
	announceUnsendable(mg, conf, logging.NewNopLogger())
	got := persisted(t, h, mg)

	c, ok := conditionOfType(got, customcondition.TypeUpdateBodyComplete)
	require.True(t, ok)
	assert.NotEqual(t, metav1.ConditionTrue, c.Status, "a body missing a whole section is not complete")
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, customcondition.ReasonUpdateBodyFieldsUnsendable, c.Reason)
	assert.Contains(t, c.Message, `"properties"`)
	assert.NotContains(t, c.Message, "0 of ", "must not claim a clean prune count")

	// CONTROL: suppressing one report did not suppress the other.
	r, ok := conditionOfType(got, customcondition.TypeRequestBodyAddressable)
	require.True(t, ok)
	assert.Equal(t, customcondition.ReasonSpecFieldNotSendable, r.Reason)
	assert.Contains(t, r.Message, `"properties"`)

	// NEVER Ready.
	_, hasReady := conditionOfType(got, "Ready")
	assert.False(t, hasReady)
}

// THE FALSE-NEGATIVE GUARD: a kind with nothing unsendable and nothing pruned STILL READS True. This arm
// fails if the gate is too broad, which would make the condition useless for every healthy kind.
func TestUpdateBodyCompleteStillReadsTrueWhenNothingIsUnsendableAndNothingPruned(t *testing.T) {
	ci := unsendableCallInfo(t, unsendableDocDeclaring, nil)
	spec := unsendableSpec()
	delete(spec, "region")
	delete(spec, "X-Trace")
	spec["properties"] = map[string]interface{}{"keep": "k"}
	mg := pruneMG(spec)
	h, _ := latchedHandler(t, mg)
	conf := confFor(t, ci, mg)

	require.Empty(t, conf.Pruned.Removed, "SETUP: nothing pruned")
	require.Empty(t, conf.Unsendable.Fields, "SETUP: nothing unsendable")
	require.NotZero(t, conf.Unsendable.Inspected, "SETUP: the sendability check examined fields, so empty means found nothing")
	require.NotZero(t, conf.Pruned.Inspected)

	announceTo(t, h, mg, conf)
	announceUnsendable(mg, conf, logging.NewNopLogger())
	got := persisted(t, h, mg)

	c, ok := conditionOfType(got, customcondition.TypeUpdateBodyComplete)
	require.True(t, ok)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, customcondition.ReasonUpdateBodyComplete, c.Reason)
	_, found := conditionOfType(got, customcondition.TypeRequestBodyAddressable)
	assert.False(t, found)
}

// CONTROLS on the other arms of pruneConditionFor: the gate touches only the clean arm.
func TestPruneConditionGateLeavesTheOtherArmsAlone(t *testing.T) {
	unsendable := restclient.UnsendableReport{Fields: []string{"properties"}, Inspected: 5}

	pruned := restclient.PruneReport{Ran: true, Inspected: 4, Removed: []string{"a.b"}, RemovedAt: []string{"a.b"}}
	c, ok := pruneConditionFor(pruned, unsendable)
	require.True(t, ok)
	assert.Equal(t, customcondition.ReasonUpdateBodyPruned, c.Reason, "real nested pruning still reads UpdateBodyPathsPruned")
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Contains(t, c.Message, "a.b")

	c, ok = pruneConditionFor(restclient.PruneReport{Disabled: true}, unsendable)
	require.True(t, ok)
	assert.Equal(t, customcondition.ReasonUpdateBodyPruneDisabled, c.Reason)

	c, ok = pruneConditionFor(restclient.PruneReport{Ran: true}, unsendable)
	require.True(t, ok)
	assert.Equal(t, customcondition.ReasonUpdateBodyNothingInspected, c.Reason)

	_, ok = pruneConditionFor(restclient.PruneReport{}, unsendable)
	assert.False(t, ok, "no prune ran: still no condition")
}

func TestUpdateBodyFieldsUnsendableMessageListIsCapped(t *testing.T) {
	var fields []string
	for i := 0; i < customcondition.MaxUnsendableFieldsListed+5; i++ {
		fields = append(fields, "f")
	}
	c := customcondition.UpdateBodyFieldsUnsendable(fields, 100)
	assert.Contains(t, c.Message, "+5 more")
	assert.Less(t, len(c.Message), 32768)
}
