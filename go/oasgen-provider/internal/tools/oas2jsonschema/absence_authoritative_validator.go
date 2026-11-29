package oas2jsonschema

import (
	"fmt"
	"strings"
)

// ValidateAbsenceIsAuthoritative refuses a resource that opts into absenceIsAuthoritative (issue 987)
// when the conditions generation CAN check do not hold.
//
// The block asserts that a successful findby no-match proves non-existence, and the runtime acts on it by
// releasing a finalizer. Being wrong there orphans or duplicates a live external resource, so the
// statically checkable conditions are a refusal rather than a warning: a warning would be read once, and
// the failure it describes happens later, in production, with nothing failing anywhere.
//
// Four refusals, each reported by name and all reported together so an author fixes the definition once:
//
//   - observeApiRef IS SET. The observe is delegated and the findby is declared but never executed, so the
//     block would be the same silent no-op as having no findby.
//   - NO FINDBY VERB. There is no findby no-match to be authoritative about, so the block would be a
//     silent no-op that reads as a safeguard. Refused rather than ignored.
//   - NO PAGINATION on the findby AND NO lookupIsComplete. Absent pagination means ONE PAGE (issue 818):
//     a resource that exists beyond the vendor's default page is reported not found. An API that returns
//     everything in one call is complete and has no pagination to declare, hence lookupIsComplete.
//   - identifiersMatchPolicy OR or unset. A match under OR is not proof of identity.
//
// What it cannot check is immutability of the match fields, completeness of the lookup and the vendor's
// listing lag, which is why the API carries matchFieldsAreImmutable, lookupIsComplete and after.
//
// It runs at generation rather than admission for the reason dependentLookups' checks do: it traverses
// verbsDescription, and as CEL over an unbounded list it would be costed as effectively infinite (#169).
//
// A resource without the block is never touched: this returns nil before reading anything else.
func (g *OASSchemaGenerator) ValidateAbsenceIsAuthoritative() error {
	if !g.resourceConfig.AbsenceIsAuthoritative {
		return nil
	}

	findByIndex := -1
	for i, v := range g.resourceConfig.Verbs {
		if strings.EqualFold(v.Action, ActionFindBy) {
			findByIndex = i
			break
		}
	}
	const path = "spec.resource.absenceIsAuthoritative"
	var problems []string
	if g.resourceConfig.ObserveDelegated {
		// observeApiRef DELEGATES the observe: rest-dynamic-controller returns before the get/findby path
		// (exists.go), so a findby declared under it is never executed and has no no-match to be
		// authoritative about. Same class as no findby at all: a declaration that does nothing and reads as
		// a safeguard.
		problems = append(problems, "observeApiRef is set, so the observe is DELEGATED and the findby never "+
			"runs: there is no findby no-match for the declaration to be authoritative about, so it would "+
			"do nothing. Remove absenceIsAuthoritative, or drop observeApiRef")
	}

	var got string
	if findByIndex < 0 {
		problems = append(problems, "the resource declares no findby verb: there is no findby no-match for "+
			"the declaration to be authoritative about, so it would do nothing. Remove it, or declare a findby")
	} else {
		findBy := g.resourceConfig.Verbs[findByIndex]
		got = findBy.IdentifiersMatchPolicy
		if !findBy.HasPagination && !g.resourceConfig.LookupIsComplete {
			problems = append(problems, fmt.Sprintf(
				"verbsDescription[%d] (findby) declares no pagination and absenceIsAuthoritative does not set "+
					"lookupIsComplete, and absent pagination means a SINGLE PAGE: a resource that exists beyond "+
					"the vendor's default page would be reported absent and its finalizer released. Either "+
					"declare pagination on the findby, or set absenceIsAuthoritative.lookupIsComplete: true if "+
					"the API returns every candidate in one call and the findby's comparison matches the "+
					"vendor's own equality", findByIndex))
		}
		if findBy.IdentifiersMatchPolicy != "AND" {
			shown := findBy.IdentifiersMatchPolicy
			if shown == "" {
				shown = "unset, which defaults to OR"
			}
			problems = append(problems, fmt.Sprintf(
				"verbsDescription[%d] (findby) identifiersMatchPolicy is %s: under OR a match needs only ONE "+
					"identifier, so it is not proof of identity and cannot support an authoritative absence. "+
					"Set identifiersMatchPolicy: AND", findByIndex, shown))
		}
	}
	if len(problems) == 0 {
		return nil
	}

	return SchemaGenerationError{
		Path:     path,
		Code:     CodeAbsenceIsAuthoritativeRefused,
		Message:  "absenceIsAuthoritative refused: " + strings.Join(problems, "; "),
		Got:      got,
		Expected: "findby with pagination (or absenceIsAuthoritative.lookupIsComplete: true) and identifiersMatchPolicy AND",
	}
}
