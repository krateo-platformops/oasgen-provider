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
// Three refusals, each reported by name and all reported together so an author fixes the definition once:
//
//   - NO FINDBY VERB. There is no findby no-match to be authoritative about, so the block would be a
//     silent no-op that reads as a safeguard. Refused rather than ignored.
//   - NO PAGINATION on the findby. Absent pagination means ONE PAGE (issue 818): a resource that exists
//     beyond the vendor's default page is reported not found.
//   - identifiersMatchPolicy OR or unset. A match under OR is not proof of identity.
//
// What it cannot check is immutability of the match fields and the vendor's listing lag, which is why the
// API carries matchFieldsAreImmutable and after.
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
	if findByIndex < 0 {
		return SchemaGenerationError{
			Path: path,
			Code: CodeAbsenceIsAuthoritativeRefused,
			Message: "absenceIsAuthoritative is set but the resource declares no findby verb: there is no " +
				"findby no-match for the declaration to be authoritative about, so it would do nothing. " +
				"Remove it, or declare a findby",
		}
	}

	findBy := g.resourceConfig.Verbs[findByIndex]
	var problems []string
	if !findBy.HasPagination {
		problems = append(problems, fmt.Sprintf(
			"verbsDescription[%d] (findby) declares no pagination, and absent pagination means a SINGLE PAGE: "+
				"a resource that exists beyond the vendor's default page would be reported absent and its "+
				"finalizer released. Declare pagination, or narrow the findby to a query that returns 0 or 1 items "+
				"and drop absenceIsAuthoritative", findByIndex))
	}
	if findBy.IdentifiersMatchPolicy != "AND" {
		got := findBy.IdentifiersMatchPolicy
		if got == "" {
			got = "unset, which defaults to OR"
		}
		problems = append(problems, fmt.Sprintf(
			"verbsDescription[%d] (findby) identifiersMatchPolicy is %s: under OR a match needs only ONE "+
				"identifier, so it is not proof of identity and cannot support an authoritative absence. "+
				"Set identifiersMatchPolicy: AND", findByIndex, got))
	}
	if len(problems) == 0 {
		return nil
	}

	return SchemaGenerationError{
		Path:     path,
		Code:     CodeAbsenceIsAuthoritativeRefused,
		Message:  "absenceIsAuthoritative refused: " + strings.Join(problems, "; "),
		Got:      findBy.IdentifiersMatchPolicy,
		Expected: "findby with pagination and identifiersMatchPolicy AND",
	}
}
