package oas2jsonschema

import (
	"fmt"
	"strings"
)

// paginationParameterFamily maps a NORMALISED query-parameter name to the pagination family it belongs
// to. Normalisation is paginationParameterKey below: lowercase, with `$`, `_`, `-` and `.` removed, so
// `$top`, `page_size`, `page-size` and `pageSize` all arrive here as one key.
//
// THIS IS A VOCABULARY, NOT A FACT THE DOCUMENT STATES. OpenAPI has no way to say "this operation is
// paged"; there is no keyword for it, and the convention lives entirely in parameter names. So the only
// signal available to a generator is the naming, which is why this check warns and never refuses.
//
// The families are carried rather than just a boolean because the remedy differs by family: an
// offset+limit endpoint and a continuation-token endpoint need different pagination blocks, and an
// author reading the warning should be told which one their vendor is asking for.
//
// Deliberately NOT in this map:
//
//   - `size`, `count` and `max`. Each is overwhelmingly something else on a real API -- a machine size, a
//     response's own item count, a quota -- and a false positive here is read as the generator not
//     understanding the document.
//   - `after` and `before`. Both are usually time filters. The cursor families that do use them
//     (`startingAfter`, `endingBefore`) carry their own spelling and are listed.
//   - `p`, `n`, `l`. Too short to mean anything reliably.
//
// A vendor whose spelling is missing here draws no warning, which is the safe direction: the author who
// declared no pagination for an endpoint that needs it is no worse off than before this check existed.
var paginationParameterFamily = map[string]string{
	// offset + limit: a window into the collection, addressed by position.
	"offset":      "offset + limit",
	"limit":       "offset + limit",
	"skip":        "offset + limit",
	"top":         "offset + limit",
	"start":       "offset + limit",
	"startindex":  "offset + limit",
	"startat":     "offset + limit",
	"firstresult": "offset + limit",
	"maxresults":  "offset + limit",
	"maxrecords":  "offset + limit",
	// page number: a page ordinal, with an optional size.
	"page":           "page number",
	"pagenumber":     "page number",
	"pagenum":        "page number",
	"pageindex":      "page number",
	"pagesize":       "page number",
	"perpage":        "page number",
	"resultsperpage": "page number",
	// cursor or continuation token: an opaque handle the vendor returns.
	"cursor":            "cursor or continuation token",
	"marker":            "cursor or continuation token",
	"nexttoken":         "cursor or continuation token",
	"pagetoken":         "cursor or continuation token",
	"continuationtoken": "cursor or continuation token",
	"continue":          "cursor or continuation token",
	"startingafter":     "cursor or continuation token",
	"endingbefore":      "cursor or continuation token",
}

// paginationParameterKey normalises a parameter name for lookup in paginationParameterFamily. The
// separators are removed rather than mapped to one form because vendors disagree about all of them:
// `$top` (OData), `page_size` (snake), `page-size` (kebab) and `pageSize` (camel) are the same
// parameter wearing four conventions.
func paginationParameterKey(name string) string {
	r := strings.NewReplacer("$", "", "_", "", "-", "", ".", "")
	return r.Replace(strings.ToLower(name))
}

// paginationShapedQueryParams returns the operation's QUERY parameters that name a pagination family,
// once each, in the operation's own declaration order, with the family of the first match.
//
// QUERY ONLY, deliberately. A path parameter named `offset` is part of the resource's address, not a
// window into a collection, and a vendor that takes its continuation token in a header gives the
// generator nothing to match on in the first place.
//
// Declaration order, not sorted, to match unmappedQueryParams in the sibling check: within one document
// that order is the document's own and is stable, and two detectors over the same operation listing its
// parameters differently would read as a defect in one of them.
func paginationShapedQueryParams(op Operation) (names []string, family string) {
	if op == nil {
		return nil, ""
	}
	seen := make(map[string]bool)
	for _, p := range op.GetParameters() {
		if !strings.EqualFold(p.In, "query") {
			continue
		}
		fam, ok := paginationParameterFamily[paginationParameterKey(p.Name)]
		if !ok || seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		names = append(names, p.Name)
		if family == "" {
			family = fam
		}
	}
	return names, family
}

// warnFindByPaginationNotDeclared reports every findby verb that declares no pagination block while the
// operation it calls declares pagination-shaped query parameters (issue 1240).
//
// WHY THIS IS NOT ALREADY COVERED. The generator has computed the signal for a long time:
// Verb.HasPagination is set from `v.Pagination != nil`. It has exactly one non-test reader,
// ValidateAbsenceIsAuthoritative, and that runs only for a kind that opted into absenceIsAuthoritative.
// Every kind that did not -- which is most of them -- got no warning at all, however plainly the
// vendor's document said the collection is paged. A signal with one narrow consumer reads as covered
// from either side: the check exists, and the population it protects is a fraction of the population at
// risk.
//
// WHAT GOES WRONG WITHOUT IT, from the issue: FindBy branches on a nil Pagination and calls
// CallFindBySingle, which has no loop. One page is read. On a fresh account every object is on page one
// and the kind reconciles correctly for weeks; as the account fills, the target falls past the first
// page, the findby no-match is synthesised into a 404, and the create path runs again on a resource that
// already exists. Nothing errors at any layer.
//
// SCOPE IS THE FINDBY, not every verb. A get addresses one object and a paged collection is not what it
// reads; a create or update does not read a collection at all. The dispatch correlation.observe runs
// with the findby action at runtime and is deliberately not covered here: it has no pagination channel to
// declare, so a warning naming one would ask an author for something the API does not offer.
//
// An author who has asserted completeness is told that the document disagrees rather than being
// exempted. absenceIsAuthoritative.lookupIsComplete says the vendor returns every candidate in one call;
// an operation declaring offset and limit is the vendor saying it does not have to. That assertion is the
// one load-bearing enough to be worth contradicting out loud, and it is still only a warning, because the
// author may know the collection is bounded below the first page for their account.
func (g *OASSchemaGenerator) warnFindByPaginationNotDeclared() []error {
	var out []error
	for i, v := range g.resourceConfig.Verbs {
		if !strings.EqualFold(v.Action, ActionFindBy) || v.HasPagination {
			continue
		}
		names, family := paginationShapedQueryParams(g.operationFor(v.Action, v.Path, v.Method))
		if len(names) == 0 {
			continue
		}
		msg := fmt.Sprintf(
			"the findby verb declares no pagination block, and the operation it calls declares the "+
				"pagination parameter(s) %s, which is the %s family: a findby with no pagination block reads "+
				"EXACTLY ONE PAGE, so a resource that exists past the vendor's first page is reported absent "+
				"and the reconciler creates a DUPLICATE of it. This is silent and it is late -- it reproduces "+
				"on an account that holds many objects and not on a fresh one. Declare pagination on this "+
				"verb for the %s family, or, if the vendor returns every candidate in one call, say so with "+
				"absenceIsAuthoritative.lookupIsComplete: true",
			strings.Join(names, ", "), family, family)
		if g.resourceConfig.LookupIsComplete {
			msg += ". NOTE that lookupIsComplete IS set on this resource and the document contradicts it: " +
				"these parameters are the vendor stating that it may return a subset"
		}
		out = append(out, WithCodeAt(CodeFindByPaginationNotDeclared,
			fmt.Sprintf("spec.resource.verbsDescription[%d]", i), fmt.Errorf("%s", msg)))
	}
	return out
}
