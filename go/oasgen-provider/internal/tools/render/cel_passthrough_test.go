package render_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
)

// CEL PASSTHROUGH WITH PER-RULE PRE-VALIDATION (issue 847).
//
// The fixture is the SHIPPED example (examples/rdc-sample-resource): its OpenAPI document and its
// RestDefinition are read from disk, and the test only adds the extension under test to the `Resource`
// schema. Nothing about the document's shape is authored alongside the code being tested.
//
// Every assertion about what reached the CRD reads the SERIALISED CRD (yaml.Marshal of the result), not
// the Go struct, and what the apiserver would do is asked of the apiserver's own libraries: the CRD
// validator for admission and the CEL validator for enforcement.

const sampleDir = "../../../../../examples/rdc-sample-resource"

// sampleOAS reads the OpenAPI document embedded in the shipped example's ConfigMap.
func sampleOAS(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(sampleDir, "oas-configmap.yaml"))
	require.NoError(t, err)
	var cm struct {
		Data map[string]string `json:"data"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &cm))
	doc := cm.Data["openapi.yaml"]
	require.NotEmpty(t, doc, "the shipped example no longer carries data[openapi.yaml]")
	var m map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(doc), &m))
	return m
}

// resourceSchema returns the `Resource` schema of the sample document, which is the create body, the
// get response and the findby response at once.
func resourceSchema(t *testing.T, oas map[string]any) map[string]any {
	t.Helper()
	comps := oas["components"].(map[string]any)["schemas"].(map[string]any)
	res, ok := comps["Resource"].(map[string]any)
	require.True(t, ok, "the shipped example no longer defines components.schemas.Resource")
	return res
}

func rules(rs ...map[string]any) []any {
	out := make([]any, 0, len(rs))
	for _, r := range rs {
		out = append(out, r)
	}
	return out
}

// renderSample renders the shipped example after mutate has edited its Resource schema.
func renderSample(t *testing.T, mutate func(resource map[string]any)) *render.Result {
	t.Helper()
	return renderSampleWith(t, func(oas map[string]any) { mutate(resourceSchema(t, oas)) }, func(*definitionv1alpha1.RestDefinition) {})
}

// renderSampleWith is renderSample with the whole OAS document and the RestDefinition both editable.
func renderSampleWith(t *testing.T, mutateOAS func(oas map[string]any), mutateRD func(rd *definitionv1alpha1.RestDefinition)) *render.Result {
	t.Helper()
	oas := sampleOAS(t)
	mutateOAS(oas)
	oasBytes, err := yaml.Marshal(oas)
	require.NoError(t, err)

	rdRaw, err := os.ReadFile(filepath.Join(sampleDir, "restdefinition.yaml"))
	require.NoError(t, err)
	rd := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, yaml.Unmarshal(rdRaw, rd))
	mutateRD(rd)

	doc, err := oas2jsonschema.NewLibOASParser().Parse(oasBytes)
	require.NoError(t, err)

	res, err := render.CRDs(context.Background(), rd, render.TargetGVK(rd, doc), oas2jsonschema.NewDocumentSet(doc), render.HasSecuritySchemes(doc))
	require.NoError(t, err)
	require.NotNil(t, res.CRD)
	return res
}

// ruleTexts returns the CEL rules the SERIALISED CRD carries on spec.<prop> or status.<prop>. It goes
// through YAML text and back rather than reading the Go struct, so it sees what `kubectl apply` would
// send, and it compares parsed values because YAML quotes a rule like `!self.x` and a substring search
// for the unquoted text would fail on a rule that is present.
func ruleTexts(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition, section string, props ...string) []string {
	t.Helper()
	var doc apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal([]byte(serialised(t, crd)), &doc))
	root := doc.Spec.Versions[0].Schema.OpenAPIV3Schema
	p, ok := root.Properties[section]
	require.True(t, ok, "%s is not in the serialised CRD", section)
	for _, name := range props {
		p, ok = p.Properties[name]
		require.True(t, ok, "%s.%s is not in the serialised CRD", section, strings.Join(props, "."))
	}
	var out []string
	for _, r := range p.XValidations {
		out = append(out, r.Rule)
	}
	return out
}

func serialised(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) string {
	t.Helper()
	raw, err := yaml.Marshal(crd)
	require.NoError(t, err)
	return string(raw)
}

// celWarnings returns the CELRuleDropped warnings in res.
func celWarnings(res *render.Result) []error {
	var out []error
	for _, w := range res.GenerationWarnings {
		if code, ok := oas2jsonschema.CodeOf(w); ok && code == string(oas2jsonschema.CodeCELRuleDropped) {
			out = append(out, w)
		}
	}
	return out
}

// enforce runs the apiserver's own CEL validator over spec against the generated CRD and returns what it
// rejects. It is how "a rule that compiles ENFORCES" is asserted: not that the rule text is present, but
// that an object violating it is refused and a conforming one is not.
func enforce(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition, obj map[string]any) field.ErrorList {
	t.Helper()
	var internal apiextensions.JSONSchemaProps
	require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil))
	ss, err := structuralschema.NewStructural(&internal)
	require.NoError(t, err)
	errs, _ := schemacel.NewValidator(ss, true, celconfig.PerCallLimit).
		Validate(context.Background(), field.NewPath("object"), ss, obj, nil, celconfig.RuntimeCELCostBudget)
	return errs
}

func specObj(spec map[string]any) map[string]any {
	return map[string]any{"apiVersion": "sample.krateo.io/v1alpha1", "kind": "Sample", "spec": spec}
}

// A rule that compiles must reach the CRD AND enforce; a rule that does not must be absent from the CRD
// and present in the warnings -- in the SAME document, so the drop is shown to be per rule and not per
// document.
func TestAGoodRuleReachesTheCRDAndEnforcesWhileABadSiblingIsDroppedAndNamed(t *testing.T) {
	t.Attr("okf-feature", "cel-rules")
	const good = "!self.startsWith('bad-')"
	const goodMsg = "name must not start with bad-"
	const keptOnDescription = "size(self) < 64"
	const bad = "self.thisMethodDoesNotExist() > 0"
	const bad2 = "self.alsoNotAMethod() > 0"

	res := renderSample(t, func(r map[string]any) {
		props := r["properties"].(map[string]any)
		props["name"].(map[string]any)["x-kubernetes-validations"] = rules(
			map[string]any{"rule": good, "message": goodMsg})
		// index 0 is bad, index 1 is good: dropping the wrong one, or both, must be visible.
		// document order: bad, good, bad. The second bad rule is index 2 in the document but the SECOND
		// rule the CRD would hold, so a warning that reports the wrong kind of index is distinguishable.
		props["description"].(map[string]any)["x-kubernetes-validations"] = rules(
			map[string]any{"rule": bad},
			map[string]any{"rule": keptOnDescription},
			map[string]any{"rule": bad2})
	})

	// REACHED, in the serialised bytes.
	assert.Equal(t, []string{good}, ruleTexts(t, res.CRD, "spec", "name"))
	assert.Equal(t, []string{keptOnDescription}, ruleTexts(t, res.CRD, "spec", "description"),
		"the good rule next to the bad one must survive and the bad one must not: the drop is per rule")
	// FORBIDDEN: the bad rule emitted anywhere in the bytes, which is what refuses the whole CRD.
	assert.NotContains(t, serialised(t, res.CRD), bad, "a rule that does not compile reached the CRD: the apiserver would refuse the whole thing")

	// The apiserver accepts what was emitted.
	assertApiserverAccepts(t, res.CRD)

	// ENFORCED, by the apiserver's CEL validator.
	ok := enforce(t, res.CRD, specObj(map[string]any{"name": "fine", "description": "short"}))
	assert.Empty(t, ok, "a conforming object must pass")
	bads := enforce(t, res.CRD, specObj(map[string]any{"name": "bad-one"}))
	require.NotEmpty(t, bads, "an object violating the emitted rule was accepted: the rule is in the CRD but does not enforce")
	assert.Contains(t, bads.ToAggregate().Error(), goodMsg)
	long := enforce(t, res.CRD, specObj(map[string]any{"name": "x", "description": strings.Repeat("a", 64)}))
	assert.NotEmpty(t, long, "the rule kept next to the dropped one must enforce")

	// REPORTED: one warning per bad rule, naming the schema path, the DOCUMENT index and the rule.
	ws := celWarnings(res)
	require.Len(t, ws, 2, "exactly the two bad rules must be reported; got %v", ws)
	for _, w := range ws {
		path, _ := oas2jsonschema.PathOf(w)
		assert.Equal(t, "spec.description", path)
	}
	// The index is the rule's position in the DOCUMENT. The second bad rule is the third entry (2) but
	// would be the second rule in the CRD (1), and the apiserver's own message quoted inside the warning
	// says [1]; so the leading, authoritative index must be asserted exactly, not by substring.
	assert.Contains(t, ws[0].Error(), "x-kubernetes-validations[0] at spec.description")
	assert.Contains(t, ws[0].Error(), bad)
	assert.Contains(t, ws[1].Error(), "x-kubernetes-validations[2] at spec.description")
	assert.Contains(t, ws[1].Error(), bad2)
}

// A document with a rule that the apiserver cannot cost must lose that rule and nothing else.
//
// The shape is the one that matters: an UNBOUNDED array of strings carries a rule that is quadratic in
// its length. The estimator prices it against the array's bound, and with none it assumes the largest
// array the request-size limit allows. The CONTROL arm declares the same rule over a bounded array and
// must be KEPT, so the drop is attributable to the bound and not to the rule text or to CEL in general.
func TestARuleOverTheCostBudgetIsDroppedAndTheSameRuleOverABoundedArrayIsKept(t *testing.T) {
	t.Attr("okf-feature", "cel-rules")
	const quadratic = "self.all(a, self.all(b, a == b || a != b))"

	arm := func(maxItems int) *render.Result {
		return renderSample(t, func(r map[string]any) {
			tags := map[string]any{
				"type":                     "array",
				"items":                    map[string]any{"type": "string", "maxLength": 8},
				"x-kubernetes-validations": rules(map[string]any{"rule": quadratic}),
			}
			if maxItems > 0 {
				tags["maxItems"] = maxItems
			}
			r["properties"].(map[string]any)["tags"] = tags
		})
	}

	unbounded := arm(0)
	assert.Empty(t, ruleTexts(t, unbounded.CRD, "spec", "tags"), "an over-budget rule reached the CRD")
	assert.NotContains(t, serialised(t, unbounded.CRD), quadratic)
	assertApiserverAccepts(t, unbounded.CRD)
	ws := celWarnings(unbounded)
	require.Len(t, ws, 1)
	path, _ := oas2jsonschema.PathOf(ws[0])
	assert.Equal(t, "spec.tags", path)
	t.Logf("warning as emitted: %v", ws[0])
	assert.Contains(t, ws[0].Error(), "[0]")
	assert.Contains(t, ws[0].Error(), "estimated rule cost exceeds budget",
		"the apiserver's own reason must be in the warning, not a reworded guess")

	bounded := arm(4)
	assert.Equal(t, []string{quadratic}, ruleTexts(t, bounded.CRD, "spec", "tags"), "the same rule over a bounded array fits the budget and must be kept")
	assert.Empty(t, celWarnings(bounded))
	assertApiserverAccepts(t, bounded.CRD)
}

// A rule declared on a field that lands in STATUS (the sample puts `id` there via additionalStatusFields)
// goes through the same pre-validation, with a `status` path. This is the arm that a spec-only
// implementation would miss.
func TestRulesOnStatusFieldsArePreValidatedToo(t *testing.T) {
	const good = "size(self) > 0"
	const bad = "self.nope()"
	res := renderSample(t, func(r map[string]any) {
		r["properties"].(map[string]any)["id"].(map[string]any)["x-kubernetes-validations"] = rules(
			map[string]any{"rule": good}, map[string]any{"rule": bad}, map[string]any{"message": "no rule"})
	})
	assert.Equal(t, []string{good}, ruleTexts(t, res.CRD, "status", "id"), "a valid rule on a status field must reach the CRD")
	assert.NotContains(t, serialised(t, res.CRD), bad)
	assertApiserverAccepts(t, res.CRD)

	// Two warnings: the index-1 rule the CRD refused (found in the finished CRD) and the index-2 entry
	// the allowlist refused (found while building the status schema). Both must name the status path.
	// Index 2 comes first: shape refusals are reported while the schema is built, before any CRD exists.
	ws := celWarnings(res)
	require.Len(t, ws, 2, "%v", ws)
	for _, w := range ws {
		path, _ := oas2jsonschema.PathOf(w)
		assert.Equal(t, "status.id", path)
	}
	assert.Contains(t, ws[0].Error(), "[2]")
	assert.Contains(t, ws[1].Error(), "[1]")
}

// A rule the OAS author mistyped (a numeric `message`, no `rule`) cannot be carried at all; it is dropped
// at the allowlist with a warning that names the path and index, and the well-formed rule beside it is
// unaffected. Without the warning a declared constraint would simply not exist.
func TestAMalformedRuleEntryIsDroppedAndNamedWithoutLosingItsNeighbour(t *testing.T) {
	const good = "size(self) <= 100"
	res := renderSample(t, func(r map[string]any) {
		r["properties"].(map[string]any)["description"].(map[string]any)["x-kubernetes-validations"] = rules(
			map[string]any{"rule": "true", "message": 42},
			map[string]any{"message": "no rule here"},
			map[string]any{"rule": good})
	})
	assert.Equal(t, []string{good}, ruleTexts(t, res.CRD, "spec", "description"))
	assertApiserverAccepts(t, res.CRD)

	ws := celWarnings(res)
	require.Len(t, ws, 2, "both malformed entries must be reported: %v", ws)
	assert.Contains(t, ws[0].Error(), "[0]")
	assert.Contains(t, ws[0].Error(), "message")
	assert.Contains(t, ws[1].Error(), "[1]")
	p, _ := oas2jsonschema.PathOf(ws[0])
	assert.Equal(t, "spec.description", p)
}

// A document with NO rules must be untouched by all of this: same CRD, no CEL warning. The golden tests
// pin the bytes; this pins the warning channel, which they do not read.
func TestADocumentWithoutRulesProducesNoCELWarning(t *testing.T) {
	res := renderSample(t, func(map[string]any) {})
	assert.Empty(t, celWarnings(res))
	assert.NotContains(t, serialised(t, res.CRD), "x-kubernetes-validations")
}

// The Configuration CRD is generated by a SECOND crdgen call, from a different schema, and a rule on a
// configuration field (here a query parameter moved into the Configuration by configurationFields) must
// get the same pre-validation. A bad rule there refuses the Configuration CRD, and with it every
// resource that references it.
func TestRulesOnConfigurationFieldsArePreValidatedToo(t *testing.T) {
	t.Attr("okf-feature", "cel-rules")
	const good = "self.startsWith('eu-')"
	const bad = "self.nope()"
	res := renderSampleWith(t,
		func(oas map[string]any) {
			get := oas["paths"].(map[string]any)["/resource"].(map[string]any)["get"].(map[string]any)
			get["parameters"] = append(get["parameters"].([]any), map[string]any{
				"in": "query", "name": "region",
				"schema": map[string]any{
					"type":                     "string",
					"x-kubernetes-validations": rules(map[string]any{"rule": good}, map[string]any{"rule": bad}),
				},
			})
		},
		func(rd *definitionv1alpha1.RestDefinition) {
			rd.Spec.Resource.ConfigurationFields = []definitionv1alpha1.ConfigurationField{{
				FromOpenAPI:        definitionv1alpha1.FromOpenAPI{Name: "region", In: "query"},
				FromRestDefinition: definitionv1alpha1.FromRestDefinition{Actions: []string{"findby"}},
			}}
		})
	require.NotNil(t, res.ConfigurationCRD, "no Configuration CRD was generated, so this test would assert nothing")

	assert.Equal(t, []string{good}, ruleTexts(t, res.ConfigurationCRD, "spec", "configuration", "query", "findby", "region"),
		"the valid rule must reach the Configuration CRD and the bad one must not")
	assert.NotContains(t, serialised(t, res.ConfigurationCRD), bad)
	assertApiserverAccepts(t, res.ConfigurationCRD)
	assertApiserverAccepts(t, res.CRD)

	ws := celWarnings(res)
	require.Len(t, ws, 1, "%v", ws)
	assert.Contains(t, ws[0].Error(), "x-kubernetes-validations[1] at spec.configuration.query.findby.region")
	assert.Contains(t, ws[0].Error(), bad)
}

// THE BUDGET THAT IS NOT PER RULE. The apiserver also caps the TOTAL estimated cost of a CRD, so a set of
// rules can each be within budget and still be refused together. A check that tested each rule alone would
// emit them all and the CRD would be refused -- the very outcome this exists to prevent.
//
// Twenty copies of one quadratic rule over arrays of 800 items. The CONTROL arm declares exactly one and
// must keep it, which isolates the count as the cause: the rule is fine alone. With twenty, only a
// prefix (in document order) may be kept, the rest dropped and named, and the CRD must be accepted.
func TestRulesThatFitAloneButNotTogetherAreKeptUpToTheTotalBudget(t *testing.T) {
	const quadratic = "self.all(a, self.all(b, a == b || a != b))"
	arm := func(count int) *render.Result {
		return renderSample(t, func(r map[string]any) {
			for i := 0; i < count; i++ {
				// zero-padded so document order (sorted property names) is numeric order
				r["properties"].(map[string]any)[fmt.Sprintf("tags%02d", i)] = map[string]any{
					"type":                     "array",
					"maxItems":                 800,
					"items":                    map[string]any{"type": "string", "maxLength": 8},
					"x-kubernetes-validations": rules(map[string]any{"rule": quadratic}),
				}
			}
		})
	}

	one := arm(1)
	assert.Equal(t, []string{quadratic}, ruleTexts(t, one.CRD, "spec", "tags00"), "control: the rule fits alone")
	assert.Empty(t, celWarnings(one))

	const total = 20
	many := arm(total)
	assertApiserverAccepts(t, many.CRD)

	kept := map[int]bool{}
	for i := 0; i < total; i++ {
		if len(ruleTexts(t, many.CRD, "spec", fmt.Sprintf("tags%02d", i))) == 1 {
			kept[i] = true
		}
	}
	dropped := celWarnings(many)
	require.NotEmpty(t, dropped, "twenty of these rules cannot all fit the CRD's total budget; none was dropped")
	require.NotEmpty(t, kept, "every rule was dropped, but each fits alone: the accumulation is discarding rules it could keep")
	assert.Equal(t, total, len(kept)+len(dropped), "every rule is either in the CRD or reported, never both and never neither")

	// the kept ones are a prefix of document order
	for i := 0; i < len(kept); i++ {
		assert.True(t, kept[i], "rule %d was dropped while a LATER one was kept", i)
	}
	for _, w := range dropped {
		assert.Contains(t, w.Error(), "total", "a total-budget refusal must say so in the apiserver's words")
	}
}
