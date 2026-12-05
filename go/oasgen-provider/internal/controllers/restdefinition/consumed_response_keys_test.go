package restdefinition

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// issue 1141: a response fieldMapping REMOVES its source key from the body unless the mapping is in place
// or another entry writes it back. The condition names the keys and states a denominator.

func respVerb(action string, m ...definitionv1alpha1.FieldMappingItem) definitionv1alpha1.VerbsDescription {
	return definitionv1alpha1.VerbsDescription{Action: action, Method: "GET", Path: "/x", FieldMapping: m}
}

func resp(in, cr string) definitionv1alpha1.FieldMappingItem {
	return definitionv1alpha1.FieldMappingItem{InResponse: in, InCustomResource: cr}
}

func TestAConsumingMappingNamesTheKeyAndTheDenominator(t *testing.T) {
	c := responseSourcesCondition("Role", []definitionv1alpha1.VerbsDescription{
		respVerb("get",
			resp("role_name", "spec.permission"), // consumes role_name
			resp("id", "status.id"),              // in place
			resp("owner", "status.owner"),        // in place
		),
	})

	assert.Equal(t, TypeResponseSourcesRetained, c.Type)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, ReasonResponseSourcesConsumed, c.Reason)
	assert.Contains(t, c.Message, "1 of 3 response source key(s)", "the denominator, not a bare count")
	assert.Contains(t, c.Message, "role_name (get)", "the KEY and its verb, not a count")
	assert.NotContains(t, c.Message, "id (get)")
	assert.True(t, strings.HasPrefix(c.Message, "Role is generated"))
	// the consequence, without asserting anything about the vendor or a reconcile outcome
	assert.Contains(t, c.Message, "will not populate")
	for _, overclaim := range []string{"vendor", "reject", "fail", "Creating"} {
		assert.NotContains(t, c.Message, overclaim)
	}
}

func TestAnIdentityEntryThatWritesTheKeyBackIsNotReported(t *testing.T) {
	c := responseSourcesCondition("Role", []definitionv1alpha1.VerbsDescription{
		respVerb("get",
			resp("role_name", "spec.permission"),
			resp("role_name", "status.role_name"), // writes role_name back
		),
	})
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, ReasonResponseSourcesRetained, c.Reason)
	assert.NotContains(t, c.Message, "role_name")
	assert.Contains(t, c.Message, "0 of 1")
}

// The consumer's real shape: two entries on the same inResponse key, the first relocating it and the second
// writing it back identically. Must report nothing, whichever order they are declared in.
func TestTheConsumersRealShapeReportsNothing(t *testing.T) {
	for name, entries := range map[string][]definitionv1alpha1.FieldMappingItem{
		"relocate then identity": {resp("role_name", "spec.permission"), resp("role_name", "status.role_name")},
		"identity then relocate": {resp("role_name", "status.role_name"), resp("role_name", "spec.permission")},
	} {
		t.Run(name, func(t *testing.T) {
			verbs := []definitionv1alpha1.VerbsDescription{respVerb("findby", entries...)}
			c := responseSourcesCondition("Role", verbs)
			assert.Equal(t, metav1.ConditionTrue, c.Status)
			assert.Equal(t, ReasonResponseSourcesRetained, c.Reason)
			consumed, inspected := responseSourceReport(verbs)
			assert.Empty(t, consumed)
			assert.Equal(t, 1, inspected, "one distinct source key was inspected")
		})
	}
}

func TestAnInPlaceMappingIsNotReported(t *testing.T) {
	c := responseSourcesCondition("Role", []definitionv1alpha1.VerbsDescription{
		respVerb("get", resp("state", "status.state"), resp("a.b", "spec.a.b")),
	})
	assert.Equal(t, ReasonResponseSourcesRetained, c.Reason)
	assert.Contains(t, c.Message, "0 of 2")
}

func TestZeroMappingsSaysItInspectedNothingAndIsNotClean(t *testing.T) {
	for name, verbs := range map[string][]definitionv1alpha1.VerbsDescription{
		"no verbs":           nil,
		"verbs, no mappings": {respVerb("get"), respVerb("create")},
		"request mappings only": {respVerb("get", definitionv1alpha1.FieldMappingItem{
			InPath: "id", InCustomResource: "spec.id"})},
		"response entry with no destination": {respVerb("get", resp("x", ""))},
	} {
		t.Run(name, func(t *testing.T) {
			c := responseSourcesCondition("Role", verbs)
			assert.Equal(t, ReasonNoResponseMappings, c.Reason)
			assert.NotEqual(t, ReasonResponseSourcesRetained, c.Reason, "must not read as inspected-and-clean")
			assert.Contains(t, c.Message, "no response source keys were inspected")
			assert.NotContains(t, c.Message, "0 of")
		})
	}
}

// A writer on another verb protects nothing: the controller normalizes once per action set.
func TestAWriterOnAnotherVerbDoesNotProtect(t *testing.T) {
	consumed, inspected := responseSourceReport([]definitionv1alpha1.VerbsDescription{
		respVerb("get", resp("role_name", "spec.permission")),
		respVerb("create", resp("role_name", "status.role_name")),
	})
	assert.Equal(t, []consumedKey{{Action: "get", Key: "role_name"}}, consumed)
	assert.Equal(t, 2, inspected)
}

// Exact path equality, as in the controller: writing `a` does not protect `a.b`.
func TestProtectionIsExactPathNotPrefix(t *testing.T) {
	consumed, _ := responseSourceReport([]definitionv1alpha1.VerbsDescription{
		respVerb("get", resp("a.b", "spec.x"), resp("a", "status.a")),
	})
	assert.Equal(t, []consumedKey{{Action: "get", Key: "a.b"}}, consumed)
}

// A jq valueMapping with no inline program is unapplied by the controller, so it neither reads nor writes.
func TestAnUnappliedRefJQEntryIsNotInspected(t *testing.T) {
	m := resp("role_name", "spec.permission")
	m.ValueMapping = &definitionv1alpha1.ValueMapping{Type: "jq", JQ: &definitionv1alpha1.JQProgram{Ref: "https://x/y.jq"}}
	c := responseSourcesCondition("Role", []definitionv1alpha1.VerbsDescription{respVerb("get", m)})
	assert.Equal(t, ReasonNoResponseMappings, c.Reason)
}

func TestTheConditionIsNeverReady(t *testing.T) {
	require.NotEqual(t, rtv1.TypeReady, TypeResponseSourcesRetained)
	for _, verbs := range [][]definitionv1alpha1.VerbsDescription{
		nil,
		{respVerb("get", resp("a", "spec.b"))},
		{respVerb("get", resp("a", "status.a"))},
	} {
		assert.NotEqual(t, rtv1.TypeReady, responseSourcesCondition("K", verbs).Type)
	}
}

func TestReportIsDeterministicAcrossVerbOrder(t *testing.T) {
	a := responseSourcesCondition("K", []definitionv1alpha1.VerbsDescription{
		respVerb("update", resp("u", "spec.u2")), respVerb("get", resp("g", "spec.g2"))})
	b := responseSourcesCondition("K", []definitionv1alpha1.VerbsDescription{
		respVerb("get", resp("g", "spec.g2")), respVerb("update", resp("u", "spec.u2"))})
	assert.Equal(t, a.Message, b.Message)
	assert.Contains(t, a.Message, "g (get), u (update)")
}
