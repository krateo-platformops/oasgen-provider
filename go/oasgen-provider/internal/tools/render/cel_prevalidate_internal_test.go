package render

import (
	"testing"

	"github.com/krateo-platformops/plumbing/crdgen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The walk must find a rule list wherever a SCHEMA can carry one, report the path in validatePatterns'
// notation, and must NOT mistake a property that happens to be NAMED like the keyword for a rule list --
// a property name is a map key under `properties`, not a schema keyword.
func TestTheRuleWalkFindsRulesAtEverySchemaPositionAndOnlyThere(t *testing.T) {
	opts := crdgen.Options{
		SpecSchema: []byte(`{
		  "type": "object",
		  "properties": {
		    "a": {"type": "string", "x-kubernetes-validations": [{"rule": "true"}]},
		    "list": {"type": "array", "items": {"type": "string", "x-kubernetes-validations": [{"rule": "true"}]}},
		    "map": {"type": "object", "additionalProperties": {"type": "string", "x-kubernetes-validations": [{"rule": "true"}]}},
		    "x-kubernetes-validations": {"type": "string"},
		    "u": {"allOf": [{"type": "string", "x-kubernetes-validations": [{"rule": "true"}]}]},
		    "n": {"not": {"type": "string", "x-kubernetes-validations": [{"rule": "true"}]}}
		  }
		}`),
		StatusSchema: []byte(`{"type":"object","properties":{"s":{"type":"string","x-kubernetes-validations":[{"rule":"true"},{"rule":"false"}]}}}`),
	}
	d, ok := parseCELDocs(&opts)
	require.True(t, ok)

	var got []string
	for _, r := range d.rules {
		got = append(got, r.site.path)
	}
	assert.ElementsMatch(t, []string{"spec.a", "spec.list[]", "spec.map.additionalProperties", "spec.u.allOf[0]", "spec.n.not", "status.s", "status.s"}, got)
	// CONTROL: the property named like the keyword exists in the document, so a walk that treated it as a
	// rule list would have reported an extra rule here.
	assert.Len(t, d.rules, 7)
}

// keep() is what makes a variant: it must remove exactly the rules not kept, keep declared order, and
// delete an emptied list, so the baseline is the schema a rule-free document would have produced.
func TestKeepRendersExactlyTheChosenRulesInDocumentOrder(t *testing.T) {
	// 9007199254740993 is 2^53+1: it survives a round trip only if numbers are not decoded as float64.
	opts := crdgen.Options{SpecSchema: []byte(`{"type":"object","properties":{"s":{"type":"string","maxLength":9007199254740993,"x-kubernetes-validations":[{"rule":"r0"},{"rule":"r1"},{"rule":"r2"}]}}}`)}
	d, ok := parseCELDocs(&opts)
	require.True(t, ok)
	require.Len(t, d.rules, 3)

	d.keep(map[*celRule]bool{d.rules[2]: true, d.rules[0]: true})
	require.True(t, d.apply(&opts))
	assert.JSONEq(t, `{"type":"object","properties":{"s":{"type":"string","maxLength":9007199254740993,"x-kubernetes-validations":[{"rule":"r0"},{"rule":"r2"}]}}}`, string(opts.SpecSchema))
	assert.Contains(t, string(opts.SpecSchema), "9007199254740993", "a number beside the rules lost precision in the round trip")

	d.keep(nil)
	require.True(t, d.apply(&opts))
	assert.JSONEq(t, `{"type":"object","properties":{"s":{"type":"string","maxLength":9007199254740993}}}`, string(opts.SpecSchema),
		"the baseline must carry no validations key at all, not an empty list")
}

// A refusal that is NOT the rules' fault must come back as it is. The baseline (every rule removed) is
// what tells the two apart: if the document is bad without any rule, probing rules one by one would
// blame each of them for the document's own defect, drop them all, and hand back no CRD and no error.
//
// The defect used here is a `default` outside its own `enum`, which crdgen refuses on its own. The
// controls show both halves of the setup: the same document without the default generates, and the same
// document without the rule is still refused.
func TestARefusalThatIsNotTheRulesFaultIsReturnedNotBlamedOnTheRules(t *testing.T) {
	spec := func(defaultAndEnum, rule string) crdgen.Options {
		return crdgen.Options{
			Group: "example.io", Version: "v1", Kind: "Thing", Managed: true,
			SpecSchema: []byte(`{"type":"object","properties":{"a":{"type":"string"` + defaultAndEnum + rule + `}}}`),
		}
	}
	const brokenDefault = `,"enum":["x"],"default":"y"`
	const rule = `,"x-kubernetes-validations":[{"rule":"size(self) > 0"}]`

	_, _, _, err := generateCRD(spec("", rule))
	require.NoError(t, err, "control: without the broken default this document generates, so the setup is sound")

	_, _, _, err = generateCRD(spec(brokenDefault, ""))
	require.Error(t, err, "control: the broken default is refused with no rule in the document")

	res, _, dropped, err := generateCRD(spec(brokenDefault, rule))
	require.Error(t, err, "the document's own defect must be returned as an error")
	assert.Nil(t, res)
	assert.Empty(t, dropped, "a rule was blamed for a defect that is not its own")
}
