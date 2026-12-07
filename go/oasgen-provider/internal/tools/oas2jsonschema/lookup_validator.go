package oas2jsonschema

import (
	"fmt"
	"slices"
	"strings"
)

// ValidateDependentLookups refuses a resource whose dependentLookup resolvers do not line up with its
// declared lookups.
//
// These two checks would naturally be CRD validation -- they reject a declaration, not a document -- and
// they are here only because they cannot be. Both have to traverse verbsDescription x fieldMapping, and
// neither list carries a maxItems bound; verbsDescription's was removed on purpose (#169). Written as CEL
// they measure over 100x the apiserver's per-rule cost budget AND push the whole schema past its total,
// which makes the apiserver refuse the CustomResourceDefinition outright: the chart fails to install and
// the provider never starts. apis/restdefinitions/v1alpha1/crd_cost_budget_test.go measures that with the
// apiserver's own estimator so the tradeoff cannot be silently undone.
//
// The cost of enforcing here instead is that a bad declaration is ADMITTED and then fails to generate,
// rather than being rejected at write time. That is the same bargain the per-verb oasPath disagreement
// check makes, and it is the right way round: a resolver naming a lookup that does not exist would
// otherwise send the request without the value it was supposed to carry.
//
// Returns a non-nil error for the FIRST problem found, with the verb's action and the offending name in
// the message, because the caller maps it onto a field path for the user.
func (g *OASSchemaGenerator) ValidateDependentLookups() error {
	declared := make([]string, 0, len(g.resourceConfig.DependentLookups))
	for _, l := range g.resourceConfig.DependentLookups {
		declared = append(declared, l.Name)
	}

	for _, verb := range g.resourceConfig.Verbs {
		for _, m := range verb.FieldMapping {
			if m.ResolverLookupName == "" {
				continue
			}
			if len(declared) == 0 {
				return SchemaGenerationError{
					Path:    fmt.Sprintf("verbsDescription[%s].fieldMapping", verb.Action),
					Code:    CodeLookupNotFound,
					Message: fmt.Sprintf("verb %q has a dependentLookup resolver naming %q, but the resource declares no dependentLookups", verb.Action, m.ResolverLookupName),
					Got:     m.ResolverLookupName,
				}
			}
			if !slices.Contains(declared, m.ResolverLookupName) {
				return SchemaGenerationError{
					Path:    fmt.Sprintf("verbsDescription[%s].fieldMapping", verb.Action),
					Code:    CodeLookupNotFound,
					Message: fmt.Sprintf("verb %q has a dependentLookup resolver naming %q, which is not a declared dependentLookups entry (declared: %v)", verb.Action, m.ResolverLookupName, declared),
					Got:     m.ResolverLookupName,
				}
			}
		}
	}
	return nil
}

// LookupPathCheck is what ValidateLookupPaths inspected, so "no problem" can be told apart from "nothing
// was looked at".
type LookupPathCheck struct {
	// Declared is the number of dependentLookups the resource declares.
	Declared int
	// Checked is how many of them were resolved against a document. It is below Declared only when no
	// document was available at all (a nil default and no override).
	Checked int
}

// ValidateLookupPaths WARNS about a dependentLookup whose path does not exist under its method in the
// lookup's OWN document: its oasPath when set, spec.oasPath otherwise. It is the check
// ResourceConfig.DependentLookups documents, and it lives here rather than as CRD validation for the
// reason ValidateDependentLookups gives (#169).
//
// Severity follows one principle: REFUSE when the failure is silent, WARN when it is loud.
//
//	a resolver names a lookup that does not exist  -> the request is sent WITHOUT the value  -> refuse
//	                                                  (ValidateDependentLookups)
//	a lookup's path is missing from its document   -> runOneLookup errors, the phase fails   -> warn
//	                                                  (this check, CodeLookupPathNotFound)
//	a verb's path is missing from its document     -> the call fails with "path not found"   -> warn
//	                                                  (spec_builder.go, CodePathNotFound)
//
// Do not "make these consistent": the one refusal is correct because its failure is the silent one.
//
// Paths are matched by exact string, as a verb's path is. A path that exists with other methods but not
// this one is reported too.
//
// Returns the denominator, every finding as a warning, and an error only for a CONSTRUCTION fault: a
// lookup that declares an oasPath while the document set carries no entry for it (the set was built
// without WithLookupOverrides). Checking such a lookup against the default document would give a
// confident wrong answer, so it fails instead. Builders register every lookup that declares an oasPath,
// including one naming spec.oasPath itself, which makes the condition decidable here.
func (g *OASSchemaGenerator) ValidateLookupPaths() (LookupPathCheck, []error, error) {
	res := LookupPathCheck{Declared: len(g.resourceConfig.DependentLookups)}
	var warnings []error
	for i, l := range g.resourceConfig.DependentLookups {
		if l.OASPath != "" && !g.docs.HasLookupOverride(l.Name) {
			return res, nil, fmt.Errorf("dependentLookup %q declares oasPath %q but the document set has no entry for it: build the set with WithLookupOverrides", l.Name, l.OASPath)
		}
		doc := g.docs.ForLookup(l.Name)
		if doc == nil {
			continue
		}
		res.Checked++
		where := "spec.oasPath's document"
		if l.OASPath != "" {
			where = fmt.Sprintf("the document named by its oasPath %q", l.OASPath)
		}
		item, ok := doc.FindPath(l.Path)
		if !ok {
			warnings = append(warnings, SchemaGenerationError{
				Path:    fmt.Sprintf("spec.resource.dependentLookups[%d].path", i),
				Code:    CodeLookupPathNotFound,
				Message: fmt.Sprintf("dependentLookup %q (%d of %d): path %q is not declared in %s", l.Name, i+1, res.Declared, l.Path, where),
				Got:     l.Path,
			})
			continue
		}
		if _, ok := item.GetOperations()[strings.ToLower(l.Method)]; !ok {
			warnings = append(warnings, SchemaGenerationError{
				Path:    fmt.Sprintf("spec.resource.dependentLookups[%d].method", i),
				Code:    CodeLookupPathNotFound,
				Message: fmt.Sprintf("dependentLookup %q (%d of %d): path %q exists in %s but defines no %s operation", l.Name, i+1, res.Declared, l.Path, where, strings.ToUpper(l.Method)),
				Got:     l.Method,
			})
		}
	}
	return res, warnings, nil
}
