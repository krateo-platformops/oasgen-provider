package oas2jsonschema

import "fmt"

// warnOffsetLimitWithoutStopRule reports every verb that declares offsetLimit pagination whose response
// declares neither stop rule or declares both (issue 1240).
//
// WHY THIS IS NOT A CRD RULE. It was one: an XValidation on OffsetLimitResponse saying
// `has(self.body) != (has(self.endsOnEmptyPage) && self.endsOnEmptyPage)`. Pagination is embedded at two
// paths -- verbsDescription[].pagination and verbsDescription[].correlation.observe.pagination -- so that
// single rule was instantiated four times, and the schema measured 1.043092x over the apiserver's
// schema-wide CEL cost budget. Over budget is not a rule that fails to fire: the apiserver refuses the
// CustomResourceDefinition, `helm install` fails and the provider never comes up. A validation expensive
// enough to take the install down is worse than no validation, so it moved here, which is what
// crd_cost_budget_test.go instructs. PageNumberWithoutEndSignal is the same split for a different reason.
//
// The check is not lost in the meantime: NewPaginator refuses both shapes as a DeclarationError, which
// the controller classifies as terminal rather than retrying. This is the earlier of the two, reaching
// the author when the RestDefinition is processed rather than when a CR of the kind is reconciled.
func (g *OASSchemaGenerator) warnOffsetLimitWithoutStopRule() []error {
	var out []error
	for i, v := range g.resourceConfig.Verbs {
		if !v.OffsetLimitWithoutStopRule {
			continue
		}
		out = append(out, WithCodeAt(CodeOffsetLimitWithoutStopRule,
			fmt.Sprintf("spec.resource.verbsDescription[%d]", i), fmt.Errorf(
				"the %s verb declares offsetLimit pagination without exactly one response stop rule, and the "+
					"controller refuses to walk it. Declare EITHER "+
					"pagination.offsetLimit.response.body.totalItemsPath (a total the API reports, compared "+
					"against the items actually read) OR pagination.offsetLimit.response.endsOnEmptyPage: true "+
					"(for an API that reports no total, where a window returning zero items is the end). With "+
					"neither, an empty window is undecidable, because the walk advances by the number of items "+
					"received and so cannot move past one; with both, two authorities on where the collection "+
					"ends can disagree on the same response", v.Action)))
	}
	return out
}
