package v1alpha1

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// descriptionRule is one assertion over a property description in the SHIPPED CRD. The description is user-facing
// (kubectl explain, docs/restdefinition-crd-reference.md), so a wrong one answers questions authoritatively until a
// release replaces the CRD. Add a rule by appending to descriptionRules; nothing else needs to change.
type descriptionRule struct {
	// propertyPath is the property names from the schema root (array "items" are descended into automatically).
	propertyPath []string
	// mustContain are case-insensitive substrings the description must carry.
	mustContain []string
	// mustNotMatch are regexps the description must not match (case-insensitive).
	mustNotMatch []*regexp.Regexp
	// why is printed on failure so the failure says why the rule exists.
	why string
}

// negatedDrift catches the "never drift detection" family: a negation directly governing the word drift, or
// governing a verb that is directly followed by it. It deliberately does not match "not in drift" or "Without the
// drift half", which are accurate statements in the current text.
var negatedDrift = []*regexp.Regexp{
	regexp.MustCompile(`\b(never|not|no|nor|neither)\s+(the\s+)?drift`),
	regexp.MustCompile(`\b(never|not|n't)\s+(affect|apply|applies|change|touch|use|used|alter|influence|compare|compared)\w*\s+(to\s+|in\s+|on\s+|the\s+)*drift`),
	regexp.MustCompile(`\bonly\b[^.]{0,40}\b(never|not)\b[^.]{0,20}drift`),
}

var descriptionRules = []descriptionRule{
	{
		propertyPath: []string{"spec", "resource", "verbsDescription", "identifierComparison"},
		mustContain:  []string{"drift"},
		mustNotMatch: negatedDrift,
		why: "identifierComparison folds the declared identifier paths in the drift comparison as well as in findby matching " +
			"(without it an adopted resource reads as drifted every Observe). 1.5.0 shipped 'This affects identifier matching " +
			"ONLY, never drift detection', which was wrong.",
	},
}

// checkDescription returns the violations of rule in desc, empty when it holds.
func checkDescription(rule descriptionRule, desc string) []string {
	var out []string
	lower := strings.ToLower(desc)
	for _, s := range rule.mustContain {
		if !strings.Contains(lower, strings.ToLower(s)) {
			out = append(out, fmt.Sprintf("does not contain %q", s))
		}
	}
	for _, re := range rule.mustNotMatch {
		if m := regexp.MustCompile(`(?i)` + re.String()).FindString(desc); m != "" {
			out = append(out, fmt.Sprintf("matches forbidden pattern %s (%q)", re, m))
		}
	}
	return out
}

func descriptionAt(t *testing.T, path []string) string {
	t.Helper()
	raw, err := os.ReadFile(generatedCRDPath)
	require.NoError(t, err)
	var crd map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &crd))
	node := crd["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
	for _, name := range path {
		if items, ok := node["items"].(map[string]any); ok {
			node = items
		}
		props, ok := node["properties"].(map[string]any)
		require.True(t, ok, "walking the CRD stopped before %q (path %v)", name, path)
		next, ok := props[name].(map[string]any)
		require.True(t, ok, "property %q not found (path %v)", name, path)
		node = next
	}
	desc, ok := node["description"].(string)
	require.True(t, ok && desc != "", "property %v has no description", path)
	return desc
}

// TestShippedCRDDescriptionsDoNotContradictBehaviour reads the generated CRD, not types.go.
func TestShippedCRDDescriptionsDoNotContradictBehaviour(t *testing.T) {
	for _, rule := range descriptionRules {
		t.Run(strings.Join(rule.propertyPath, "."), func(t *testing.T) {
			if v := checkDescription(rule, descriptionAt(t, rule.propertyPath)); len(v) > 0 {
				t.Errorf("description of %v violates its rule: %s\nwhy the rule exists: %s", rule.propertyPath, strings.Join(v, "; "), rule.why)
			}
		})
	}
}

// TestDescriptionRuleDiscriminates keeps proving the identifierComparison rule can fail. The first fixture is
// 1.5.0's description verbatim (git show 1.5.0:go/oasgen-provider/crds/ogen.krateo.io_restdefinitions.yaml).
func TestDescriptionRuleDiscriminates(t *testing.T) {
	rule := descriptionRules[0]
	const shipped150 = `
IdentifierComparison defines how the 'findby' action compares an identifier from the API response with
the one on the custom resource. To be set only for 'findby' actions.
If not set, defaults to 'exact'.
Possible values are 'exact' or 'caseFold'.
- 'exact': values must be equal (the default behavior; no existing definition changes).
- 'caseFold': string identifiers that differ only in letter case are treated as equal, so a findby
  adopts an existing object on a vendor whose uniqueness rule is case-insensitive (for example Azure
  DevOps, where creating 'MyRepo' while 'myrepo' exists is refused with a 409). Non-string identifiers
  are compared exactly as before.
Set 'caseFold' only when the vendor documents case-insensitive uniqueness: on a case-sensitive vendor
it can adopt the wrong one of two objects that differ only in case.
This affects identifier matching ONLY, never drift detection.
`
	cases := []struct {
		name    string
		desc    string
		wantBad bool
	}{
		{"1.5.0 as shipped", shipped150, true},
		{"negation with different wording", "Affects matching. It does not affect drift detection.", true},
		{"never drift", "Matching only; never drift.", true},
		{"no mention of drift", "Folds identifiers for findby matching.", true},
		{"mentions drift as done", "The fold applies in findby matching and the drift comparison.", false},
		{"accurate limitation sentence", "Applies to drift comparison. It folds in matching but not in drift for array elements. Without the drift half it would loop.", false},
		{"upper case drift", "Also applied in the DRIFT comparison.", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := checkDescription(rule, c.desc)
			require.Equal(t, c.wantBad, len(v) > 0, "violations: %v", v)
		})
	}
}
