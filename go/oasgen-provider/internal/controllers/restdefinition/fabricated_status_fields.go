package restdefinition

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/pathparsing"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// ReasonStatusFieldsDefaulted marks a definition whose declared status fields include at least one
// that did not resolve against the response schema and was GENERATED AS A STRING instead (issue 1111).
const ReasonStatusFieldsDefaulted rtv1.ConditionReason = "StatusFieldsDefaultedToString"

// ReasonStatusFieldsResolved is the healthy counterpart.
const ReasonStatusFieldsResolved rtv1.ConditionReason = "StatusFieldsResolved"

// ReasonReservedStatusFieldIgnored marks a definition whose additionalStatusFields names a property
// the CRD generator injects itself (conditions, observedGeneration). The entry is DROPPED and the kind
// is still generated and served, so this reason is deliberately NOT terminal in any consumer's table
// (issue 1146).
const ReasonReservedStatusFieldIgnored rtv1.ConditionReason = "ReservedStatusFieldIgnored"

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

// declaredStatusFields returns the DISTINCT declared status field names. The enumeration itself is
// oas2jsonschema.StatusFieldsOf, the one the generator builds the status schema from; only the
// de-duplication is added here, because a name in both stanzas is ONE property and one warning, so
// counting it twice would overstate what was checked.
//
// The error is StatusFieldsOf's refusal of a reserved identifier (issue 1154). The render has already
// refused such a definition before this runs, so it is not expected here; it is returned rather than
// swallowed so that no caller can read a refused definition as "declares no status fields".
func declaredStatusFields(identifiers, additional []string) ([]string, error) {
	all, err := oas2jsonschema.StatusFieldsOf(identifiers, additional)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, n := range all {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, nil
}

// statusFieldsResolvedCondition is the True counterpart. Its Message states a DENOMINATOR, because a bare
// True cannot tell "4 declared, 4 resolved" from "0 declared, nothing to check": the second is a vacuous
// True, so it gets its own wording rather than "0 of 0", which reads as the first.
//
// The count is derived from the declared set, NOT from declared minus defaulted: this is only reached
// when defaultedStatusFields is empty, and a field can fail to resolve WITHOUT being defaulted -- an
// unparseable path is skipped (CodeFieldNotFound), and a failed status-schema build never examines any
// field. Both are stated rather than counted as resolved.
func statusFieldsResolvedCondition(kind string, declared []string, generationWarnings []error) rtv1.Condition {
	c := rtv1.Condition{
		Type:               TypeStatusFieldsResolved,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonStatusFieldsResolved,
	}
	n := len(declared)
	switch {
	case n == 0:
		c.Message = fmt.Sprintf(
			"%s declares no status fields (no identifiers and no additionalStatusFields), so there was "+
				"nothing to resolve against the response schema", kind)
	case statusSchemaBuildFailed(generationWarnings):
		c.Message = fmt.Sprintf(
			"%s is generated, but the status schema could not be built, so none of its %d declared "+
				"status field(s) were checked against the response schema", kind, n)
	default:
		unparseable := 0
		for _, f := range declared {
			if _, err := pathparsing.ParsePath(f); err != nil {
				unparseable++
			}
		}
		if unparseable > 0 {
			c.Message = fmt.Sprintf(
				"%s is generated; %d of %d declared status field(s) resolved against the response schema, "+
					"and %d with an invalid path were skipped (see schemaWarnings)",
				kind, n-unparseable, n, unparseable)
		} else {
			c.Message = fmt.Sprintf(
				"%s is generated and all %d of %d declared status field(s) resolved against the response "+
					"schema, none defaulted to type string", kind, n, n)
		}
	}
	return c
}

func statusSchemaBuildFailed(warnings []error) bool {
	for _, w := range warnings {
		if code, ok := oas2jsonschema.CodeOf(w); ok && code == string(oas2jsonschema.CodeStatusSchemaGenerationFailed) {
			return true
		}
	}
	return false
}

// statusFieldsConditionFor is the whole decision as a VALUE, so a test can assert what the CR receives.
// declared is the set from declaredStatusFields.
// ignored is the reserved additionalStatusFields entries the generator dropped
// (oas2jsonschema.PartitionReservedStatusFields).
func statusFieldsConditionFor(kind string, declared, ignored []string, generationWarnings []error) rtv1.Condition {
	if len(ignored) > 0 {
		return reservedStatusFieldIgnoredCondition(declared, ignored)
	}
	if fields := defaultedStatusFields(generationWarnings); len(fields) > 0 {
		return statusFieldsDefaultedCondition(kind, fields)
	}
	return statusFieldsResolvedCondition(kind, declared, generationWarnings)
}

// reservedStatusFieldIgnoredCondition reports the dropped entries with a DENOMINATOR over the declared
// set. The generated CRD is unaffected apart from the missing entry; remove the entry to clear it.
func reservedStatusFieldIgnoredCondition(declared, ignored []string) rtv1.Condition {
	quoted := make([]string, len(ignored))
	for i, n := range ignored {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	is, it := "is", "it"
	if len(ignored) > 1 {
		is, it = "are", "them"
	}
	return rtv1.Condition{
		Type:               TypeStatusFieldsResolved,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             ReasonReservedStatusFieldIgnored,
		Message: fmt.Sprintf(
			"%d of %d declared status field(s) ignored: %s %s owned by the CRD generator and cannot "+
				"be declared. Remove %s from additionalStatusFields.",
			len(ignored), len(declared), strings.Join(quoted, ", "), is, it),
	}
}
