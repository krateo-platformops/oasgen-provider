package restdefinition

import (
	"fmt"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/fieldpath"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// Reasons for TypeResponseSourcesRetained (issue 1141).
const (
	// ReasonResponseSourcesConsumed marks a definition with at least one response-direction fieldMapping
	// whose source key the controller removes from the observed body.
	ReasonResponseSourcesConsumed rtv1.ConditionReason = "ResponseSourceKeysConsumed"
	// ReasonResponseSourcesRetained is the healthy counterpart: mappings were inspected and none removes
	// its source.
	ReasonResponseSourcesRetained rtv1.ConditionReason = "ResponseSourceKeysRetained"
	// ReasonNoResponseMappings is its OWN reason, never ReasonResponseSourcesRetained: nothing was
	// inspected, so it must not read as "inspected and clean".
	ReasonNoResponseMappings rtv1.ConditionReason = "NoResponseMappingsInspected"
)

// TypeResponseSourcesRetained reports which response-direction fieldMapping source keys the
// rest-dynamic-controller REMOVES from the observed body (issue 1141).
//
// THE BEHAVIOUR IS UNCHANGED AND IS NOT A DEFECT TO REFUSE: a response mapping relocates its source, and
// consumption may be load-bearing. What was missing was any signal that it happens, so a consumer had to
// write an identity entry (inResponse X -> inCustomResource X) and label it "REQUIRED, not redundant".
//
// THE RULE IS READ FROM THE CODE, NOT FROM THAT COMMENT. rest-dynamic-controller
// internal/tools/fieldmapping/fieldmapping.go NormalizeResponseBody removes a source after all writes,
// unless equalPath(src, dst) or dstKeys[src], where dstKeys holds the body-relative destination of EVERY
// applicable entry in the same call. Consequences, all mirrored below:
//   - exact path equality, not prefix: an entry writing `a` does not protect `a.b`;
//   - in-place is a special case of "another entry (itself) writes the key";
//   - entries are grouped by verb action, because NormalizeResponseBody runs once per action set
//     (observe: get or findby; create; update), so a writer on another verb protects nothing;
//   - a leading `spec.`/`status.` on inCustomResource is stripped (bodyRelativePath), so
//     `inCustomResource: status.role_name` writes the body key `role_name`.
//
// KNOWN LIMITS, stated rather than hidden: whether a source is PRESENT is decided per request, and a
// writer whose own source is absent does not protect at runtime but is counted as a writer here. A
// responseTransform runs before the mappings and may rename keys this does not see. Hence the message
// says the key is removed WHEN PRESENT.
//
// A DEDICATED TYPE, NOT Ready. Measured by the composition-dynamic-controller's owner: its rollup skips
// any type other than Ready, and a Ready reason it does not map holds a parent at Creating for as long as
// the state lasts. A consumed key is a steady state, not an unhealthy one. Not schemaWarnings either:
// issue 708 measured that field non-empty on 23 of 25 healthy definitions.
const TypeResponseSourcesRetained rtv1.ConditionType = "ResponseSourcesRetained"

// consumedKey is a response source key removed from the body of one verb's response.
type consumedKey struct {
	Action string
	Key    string // the inResponse text as the author wrote it
}

// responseSourceReport returns the response source keys the controller will remove (ordered by verb), and
// the number of distinct (verb, source key) pairs inspected -- the denominator.
func responseSourceReport(verbs []definitionv1alpha1.VerbsDescription) (consumed []consumedKey, inspected int) {
	byAction := map[string][]definitionv1alpha1.FieldMappingItem{}
	var order []string
	for _, v := range verbs {
		a := strings.ToLower(v.Action)
		if _, ok := byAction[a]; !ok {
			order = append(order, a)
		}
		byAction[a] = append(byAction[a], v.FieldMapping...)
	}
	sort.Strings(order)

	type applied struct {
		label string
		src   string
		dst   string
	}
	for _, action := range order {
		var entries []applied
		for _, m := range byAction[action] {
			if m.InResponse == "" || m.InCustomResource == "" {
				continue
			}
			// A jq valueMapping with no inline program is left unapplied by the controller
			// (resolveResponseEntry): it neither reads nor writes anything.
			if m.ValueMapping != nil && m.ValueMapping.Type == "jq" &&
				(m.ValueMapping.JQ == nil || m.ValueMapping.JQ.Inline == "") {
				continue
			}
			src, serr := bodyKey(m.InResponse)
			dst, derr := bodyKey(trimCRPrefix(m.InCustomResource))
			if serr != nil || derr != nil || src == "" || dst == "" {
				continue
			}
			entries = append(entries, applied{label: m.InResponse, src: src, dst: dst})
		}

		written := map[string]bool{}
		for _, e := range entries {
			written[e.dst] = true
		}
		seen := map[string]bool{}
		for _, e := range entries {
			if seen[e.src] {
				continue
			}
			seen[e.src] = true
			inspected++
			if !written[e.src] {
				consumed = append(consumed, consumedKey{Action: action, Key: e.label})
			}
		}
	}
	return consumed, inspected
}

func trimCRPrefix(p string) string {
	switch {
	case strings.HasPrefix(p, "spec."):
		return strings.TrimPrefix(p, "spec.")
	case strings.HasPrefix(p, "status."):
		return strings.TrimPrefix(p, "status.")
	}
	return p
}

// bodyKey is the controller's ParsePath (fieldpath.Parse then Keys), joined into a comparable key.
func bodyKey(p string) (string, error) {
	segs, err := fieldpath.Parse(p)
	if err != nil {
		return "", err
	}
	return strings.Join(fieldpath.Keys(segs), "\x00"), nil
}

// responseSourcesCondition is the whole decision as a VALUE. Its message states a denominator, and the
// zero case has its own reason and wording so it cannot be read as a clean result.
func responseSourcesCondition(kind string, verbs []definitionv1alpha1.VerbsDescription) rtv1.Condition {
	consumed, inspected := responseSourceReport(verbs)
	c := rtv1.Condition{
		Type:               TypeResponseSourcesRetained,
		LastTransitionTime: metav1.Now(),
	}
	switch {
	case inspected == 0:
		c.Status = metav1.ConditionTrue
		c.Reason = ReasonNoResponseMappings
		c.Message = fmt.Sprintf(
			"%s declares no response-direction fieldMapping entry the controller would apply, so no "+
				"response source keys were inspected", kind)
	case len(consumed) == 0:
		c.Status = metav1.ConditionTrue
		c.Reason = ReasonResponseSourcesRetained
		c.Message = fmt.Sprintf(
			"%s is generated; 0 of %d response source key(s) are removed from the body by a fieldMapping",
			kind, inspected)
	default:
		names := make([]string, len(consumed))
		for i, k := range consumed {
			names[i] = fmt.Sprintf("%s (%s)", k.Key, k.Action)
		}
		c.Status = metav1.ConditionFalse
		c.Reason = ReasonResponseSourcesConsumed
		c.Message = fmt.Sprintf(
			"%s is generated; %d of %d response source key(s) are removed from the body by a "+
				"fieldMapping when present: %s. A status field that reads a removed key will not populate "+
				"from it. A key is kept when the mapping is in place or another entry on the same verb "+
				"writes it back (inResponse X, inCustomResource X)",
			kind, len(consumed), inspected, strings.Join(names, ", "))
	}
	return c
}
