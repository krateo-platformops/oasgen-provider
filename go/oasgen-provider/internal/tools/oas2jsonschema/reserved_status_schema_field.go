package oas2jsonschema

import (
	"fmt"
	"slices"
	"sort"
)

// warnReservedStatusSchemaFieldDropped reports an observeApiRef.statusSchema entry that names a status
// property the CRD generator injects itself, which declaredObserveStatusSchema dropped.
//
// IT READS THE SAME MAP THE DROP READS, g.resourceConfig.ObserveStatusSchema, so the schema and the
// report cannot disagree about which entries went. That is the same reason
// PartitionReservedStatusFields is the one place deciding the additionalStatusFields case.
//
// WHY A WARNING AND NOT AN ERROR. Typing a generator-owned status property is cosmetic: crdgen injects
// conditions unconditionally and observedGeneration as {type: integer, format: int64}, so the author's
// entry decides nothing the controller depends on. The identifier case is refused instead, because an
// identifier is how the controller locates the external resource and a dropped one yields a kind that
// serves and can never match (issue 1154).
//
// WHAT MAKES THE DROP LOAD-BEARING rather than tidiness: from plumbing v1.138.0, crdgen REFUSES a
// non-integer status.observedGeneration with *ConventionConflictError (plumbing#298) where v1.135.0
// kept it and emitted KindConventionConflict (plumbing#82). Without the drop, bumping the dependency
// would turn a RestDefinition that generated yesterday into one that generates nothing, and crdgen's
// message names "the input schema" rather than observeApiRef.statusSchema, which is the stanza the
// author would have to edit.
func (g *OASSchemaGenerator) warnReservedStatusSchemaFieldDropped() []error {
	declared := g.resourceConfig.ObserveStatusSchema
	if len(declared) == 0 {
		return nil
	}

	// Sorted, for the same reason declaredObserveStatusSchema sorts: a render that reorders between
	// identical inputs is an unattributable diff for a consumer who fingerprints theirs.
	dropped := make([]string, 0, len(declared))
	for name := range declared {
		if slices.Contains(ReservedStatusFieldNames, name) {
			dropped = append(dropped, name)
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	sort.Strings(dropped)

	warnings := make([]error, 0, len(dropped))
	for _, name := range dropped {
		warnings = append(warnings, SchemaGenerationError{
			Path: "observeApiRef.statusSchema." + name,
			Code: CodeReservedStatusSchemaFieldDropped,
			Message: fmt.Sprintf(
				"observeApiRef.statusSchema declares %q, a status property the CRD generator owns (%v); "+
					"the entry is dropped and the generator's own definition is used. Remove it, or rename "+
					"it to the field the vendor actually returns",
				name, ReservedStatusFieldNames),
			Got:      name,
			Expected: "a statusSchema entry that does not name a generator-owned status property",
		})
	}
	return warnings
}
