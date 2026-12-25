package oas2jsonschema

import (
	"fmt"
	"strings"
)

// A COLLECTING GET is a 'get' that declares pagination: it reads every page of a collection and publishes
// the join (issue 1379). The two checks here are the shapes that make such a walk impossible or unbounded.
//
// WHY THEY ARE HERE AND NOT IN THE CRD. Pagination is embedded at two schema paths, so one XValidation on
// verbsDescription is instantiated several times, and the schema's measured headroom against the
// apiserver's CEL cost budget is small -- a previous rule of this shape put the total 1.043092x over, and
// over budget means the apiserver REFUSES the CustomResourceDefinition, so helm install fails and the
// provider never comes up. crd_cost_budget_test.go says, in those terms, to move a new check here instead.
// Nothing is unguarded in the meantime: CollectPaginated refuses both shapes at runtime, and these reach
// the author earlier -- when the RestDefinition is processed rather than when a CR is reconciled.

// warnCollectingGetWithoutItemsPath reports a 'get' that declares pagination but no itemsPath.
//
// A findby can do without itemsPath: a bare array body is already a list of candidates, and the inference
// only has to find SOMETHING to compare against. A collecting get cannot, in both directions -- itemsPath
// says which envelope property the pages are read FROM, and it is also where the joined items are written
// BACK, so without it the published envelope would be a guess about the vendor's shape.
func (g *OASSchemaGenerator) warnCollectingGetWithoutItemsPath() []error {
	var out []error
	for i, v := range g.resourceConfig.Verbs {
		if !strings.EqualFold(v.Action, ActionGet) || !v.HasPagination {
			continue
		}
		if strings.TrimSpace(v.ItemsPath) != "" {
			continue
		}
		out = append(out, WithCodeAt(CodeCollectingGetWithoutItemsPath,
			fmt.Sprintf("spec.resource.verbsDescription[%d]", i), fmt.Errorf(
				"the get verb declares pagination but no itemsPath, and the controller refuses to collect it. "+
					"A paginated get reads EVERY page and publishes the pages joined, so it needs the envelope "+
					"property holding the collection named explicitly: that property is both where each page's "+
					"items are read from and where the joined list is written back. Declare itemsPath, e.g. "+
					"\".items\" or \".value\". (A findby needs no itemsPath because it only has to find one "+
					"item to compare against, and may infer an unambiguous array; a get publishes the shape, "+
					"so inferring it would make the published envelope a guess.)")))
	}
	return out
}

// warnCollectingGetWithoutMaxPages reports a 'get' paginated with continuationToken and no maxPages.
//
// THE BOUND IS OPTIONAL FOR THIS STRATEGY ON PURPOSE, and that is right for a findby: token absence ends
// the walk on its own, four live header-token findby kinds rely on exactly that, and requiring it was tried
// and reverted before release because it rejects an unchanged chart's apply. A COLLECTING GET has neither
// of a findby's escapes -- it never exits early on a match, and it accumulates every item it reads -- so
// a cursor that does not disappear leaves it reading and growing until the hard ceiling.
func (g *OASSchemaGenerator) warnCollectingGetWithoutMaxPages() []error {
	var out []error
	for i, v := range g.resourceConfig.Verbs {
		if !strings.EqualFold(v.Action, ActionGet) || !v.HasPagination {
			continue
		}
		if !v.ContinuationTokenWithoutMaxPages {
			continue
		}
		out = append(out, WithCodeAt(CodeCollectingGetWithoutMaxPages,
			fmt.Sprintf("spec.resource.verbsDescription[%d]", i), fmt.Errorf(
				"the get verb is paginated with continuationToken and declares no maxPages, so the collecting "+
					"walk is bounded only by the hard ceiling. Declare "+
					"pagination.continuationToken.maxPages: a collecting get has no early exit on a match and "+
					"accumulates every item it reads, so a vendor whose cursor does not disappear on the last "+
					"page (declare hasMorePath for that) is read until the ceiling. The field stays optional "+
					"for findby, where token absence ends the walk and a match ends it sooner")))
	}
	return out
}
