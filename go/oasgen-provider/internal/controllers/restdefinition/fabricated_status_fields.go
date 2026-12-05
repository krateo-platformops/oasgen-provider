package restdefinition

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// ReasonStatusFieldsDefaulted marks a definition whose declared status fields include at least one
// that did not resolve against the response schema and was GENERATED AS A STRING instead (issue 1111).
const ReasonStatusFieldsDefaulted rtv1.ConditionReason = "StatusFieldsDefaultedToString"

// ReasonStatusFieldsResolved is the healthy counterpart.
const ReasonStatusFieldsResolved rtv1.ConditionReason = "StatusFieldsResolved"

// TypeStatusFieldsResolved is the condition type this is reported on.
//
// WHY A CONDITION AND NOT status.schemaWarnings. The generated CRD carries the property NAME either
// way -- an unresolved field is invented as {"type":"string"} -- so the schema cannot tell a resolved
// field from a fabricated one, and a typo ships a working CRD with a wrong type. The warning the
// generator emits lands in schemaWarnings, which issue 708 measured non-empty on 23 of 25 HEALTHY
// RestDefinitions: a new entry there is a warning nobody reads. This follows
// unanswerable_existence.go, which solves the same problem the same way (a condition type of its
// own, a defect reason, and a healthy counterpart so it clears when the document is fixed).
//
// IT WARNS AND THE RESOURCE IS STILL GENERATED. Refusing would take definitions that work today out
// of service.
const TypeStatusFieldsResolved rtv1.ConditionType = "StatusFieldsResolved"

// defaultedStatusFields returns, sorted and de-duplicated, the declared status fields the generator
// had to default to a string, read from the render's generation warnings.
func defaultedStatusFields(warnings []error) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range warnings {
		var sge oas2jsonschema.SchemaGenerationError
		if !errors.As(w, &sge) || sge.Code != oas2jsonschema.CodeStatusFieldNotFound {
			continue
		}
		name := sge.Path
		if name == "" {
			name = sge.Message
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func statusFieldsDefaultedCondition(kind string, fields []string) rtv1.Condition {
	return rtv1.Condition{
		Type:               TypeStatusFieldsResolved,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonStatusFieldsDefaulted,
		Message: fmt.Sprintf(
			"%s is generated, but %d declared status field(s) did not resolve against the response "+
				"schema and were defaulted to type string, so the CRD carries the name with an invented "+
				"type: %s. Check the field names (a typo looks identical to a real field in the CRD) "+
				"or the OAS response schema",
			kind, len(fields), strings.Join(fields, ", ")),
	}
}

func statusFieldsResolvedCondition() rtv1.Condition {
	return rtv1.Condition{
		Type:               TypeStatusFieldsResolved,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonStatusFieldsResolved,
	}
}

// statusFieldsConditionFor is the whole decision as a VALUE, so a test can assert what the CR receives.
func statusFieldsConditionFor(kind string, generationWarnings []error) rtv1.Condition {
	if fields := defaultedStatusFields(generationWarnings); len(fields) > 0 {
		return statusFieldsDefaultedCondition(kind, fields)
	}
	return statusFieldsResolvedCondition()
}
