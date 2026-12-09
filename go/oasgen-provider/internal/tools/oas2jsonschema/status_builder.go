package oas2jsonschema

import (
	"context"
	"fmt"
	"slices"
	"strings"

	pathparsing "github.com/krateo-platformops/oasgen-provider/internal/tools/pathparsing"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/safety"
)

// BuildStatusSchema generates the complete status schema for a given resource.
func (g *OASSchemaGenerator) BuildStatusSchema() ([]byte, []error, error) {
	var warnings []error

	allStatusFields, err := statusFieldsFor(g.resourceConfig)
	if err != nil {
		return nil, nil, err
	}
	if len(allStatusFields) == 0 {
		return nil, []error{SchemaGenerationError{Code: CodeNoStatusSchema, Message: "no identifiers or additional status fields defined, skipping status schema generation"}}, nil
	}

	responseSchema, err := g.getBaseSchemaForStatus()
	if err != nil {
		warnings = append(warnings, SchemaGenerationError{Message: fmt.Sprintf("schema validation warning: %v", err)})
	}
	if responseSchema == nil {
		warnings = append(warnings, SchemaGenerationError{Code: CodeNoStatusSchema, Message: "could not find a GET or FINDBY response schema for status generation"})
	}

	if err := prepareSchemaForCRD(responseSchema, g.generatorConfig); err != nil {
		return nil, warnings, fmt.Errorf("could not prepare status schema for CRD: %w", err)
	}

	statusSchema, buildWarnings := g.composeStatusSchema(allStatusFields, responseSchema)
	warnings = append(warnings, buildWarnings...)
	warnings = append(warnings, warnRefusedExtensions(statusSchema, "status")...)

	byteSchema, err := GenerateJsonSchema(statusSchema, g.generatorConfig)
	if err != nil {
		return nil, warnings, fmt.Errorf("could not generate final JSON schema for status: %w", err)
	}

	return byteSchema, warnings, nil
}

// composeStatusSchema builds the status schema by finding nested fields in the response schema
// and constructing a corresponding nested structure in the new status schema.
//
// When a status field is produced by a response-direction fieldMapping (inResponse -> inCustomResource),
// the field's CR-domain name will not exist in the raw response schema; its type is instead resolved
// through the mapping's source path (inResponse). A 'jq' value transform yields a type that is not
// statically analyzable, so such fields fall back to string (documented, not a "not found" error).
func (g *OASSchemaGenerator) composeStatusSchema(allStatusFields []string, responseSchema *Schema) (*Schema, []error) {
	var warnings []error
	statusSchema := &Schema{Type: []string{"object"}, Properties: []Property{}}

	// A PROVIDER-OWNED STATUS FIELD, declared only for a resource that has a secretRef resolver
	// (#598).
	//
	// WHY IT HAS TO BE DECLARED AT ALL. The generated status is a CLOSED schema -- measured on a
	// rendered CRD, its properties are [conditions, html_url, id, name, observedGeneration] with no
	// `x-kubernetes-preserve-unknown-fields`. `conditions` and `observedGeneration` are injected by
	// crdgen, not here. So an undeclared field written by the controller is PRUNED SILENTLY: the
	// write exits 0, nothing is reported, and the rotation this field exists to detect is still
	// missed. That is issue 598's own defect arriving through its fix.
	//
	// WHY IT IS CONDITIONAL. Declaring it on every kind would change the generated CRD's shape for
	// every consumer, including one who fingerprints theirs and treats an unattributable diff as a
	// spoiled instrument. A resource whose UPDATE verb has no secretRef resolver has nothing an update
	// could push, so the field would be permanently empty -- a shape change that buys nothing.
	if g.hasUpdatableSecretRefResolver() {
		statusSchema.Properties = append(statusSchema.Properties, Property{
			Name: StatusResolvedResolversDigest,
			Schema: &Schema{
				Type: []string{"string"},
				Description: "A digest identifying the Secrets this resource's update mapping resolves " +
					"to -- their names, keys and resourceVersions -- recorded when an update last " +
					"succeeded. The controller compares it against those Secrets as they are now; a " +
					"difference means a referenced Secret changed and its value must be pushed to the " +
					"API. It deliberately contains NO SECRET VALUE: this field is readable by anyone " +
					"who can get the resource, and a digest of the value itself would be " +
					"brute-forceable for a low-entropy secret.",
			},
		})
	}
	respMappings := g.responseFieldMappingsForStatus()

	for _, fieldName := range allStatusFields {
		pathSegments, err := pathparsing.ParsePath(fieldName)
		if err != nil {
			warnings = append(warnings, SchemaGenerationError{Path: g.statusFieldPath(fieldName), Code: CodeFieldNotFound, Message: fmt.Sprintf("invalid path format for status field '%s': %v", fieldName, err)})
			continue
		}
		leaf := pathSegments[len(pathSegments)-1]

		// If a response fieldMapping relocates this status field, resolve its type through the source path
		// instead of looking up the CR-domain name (which is absent from the raw response).
		if m, ok := respMappings[fieldName]; ok {
			if m.ValueMappingType == "jq" {
				// A jq transform's output type is not statically analyzable: default to string.
				warnings = append(warnings, SchemaGenerationError{Path: g.statusFieldPath(fieldName), Code: CodeStatusFieldNotFound, Message: fmt.Sprintf("status field '%s' is produced by a jq value transform (inResponse '%s'); type is not statically known, defaulting to string", fieldName, m.InResponse)})
				g.addPropertyByPath(statusSchema, pathSegments, Property{Name: leaf, Schema: &Schema{Type: []string{"string"}}})
				continue
			}

			srcSegments, srcErr := pathparsing.ParsePath(m.InResponse)
			if srcErr == nil {
				if srcProp, srcFound := g.findPropertyByPath(responseSchema, srcSegments); srcFound {
					schema := srcProp.Schema
					if m.ValueMappingType == "alias" {
						// Aliased values are CR-domain strings/enums; the source's own enum no longer applies.
						schema = &Schema{Type: []string{"string"}, Description: srcProp.Schema.Description}
					}
					g.addPropertyByPath(statusSchema, pathSegments, Property{Name: leaf, Schema: schema})
					continue
				}
			}
			// Mapping declared but its source path is unresolvable: warn and fall back to string.
			warnings = append(warnings, SchemaGenerationError{Path: g.statusFieldPath(fieldName), Code: CodeStatusFieldNotFound, Message: fmt.Sprintf("status field '%s' maps from response path '%s' which was not found, defaulting to string", fieldName, m.InResponse)})
			g.addPropertyByPath(statusSchema, pathSegments, Property{Name: leaf, Schema: &Schema{Type: []string{"string"}}})
			continue
		}

		// Find the property in the source response schema.
		foundProp, found := g.findPropertyByPath(responseSchema, pathSegments)
		if found {
			// `findPropertyByPath` returns a deep-copied property, so we can use it directly.
			g.addPropertyByPath(statusSchema, pathSegments, foundProp)
		} else {
			// Fallback for fields not found in the response schema.
			warnings = append(warnings, SchemaGenerationError{Path: g.statusFieldPath(fieldName), Code: CodeStatusFieldNotFound, Message: fmt.Sprintf("status field '%s' not found in response, defaulting to string", fieldName)})
			fallbackProp := Property{Name: leaf, Schema: &Schema{Type: []string{"string"}}} // Fallback to string type
			g.addPropertyByPath(statusSchema, pathSegments, fallbackProp)
		}
	}

	return statusSchema, warnings
}

// responseFieldMappingsForStatus collects the response-direction fieldMapping entries declared on the
// GET/FINDBY verbs (the verbs whose response feeds the status), keyed by their CR-domain destination.
// A leading "status." prefix on inCustomResource is stripped so the key matches the bare status field
// names in identifiers/additionalStatusFields. The GET verb takes precedence over FINDBY on conflict.
func (g *OASSchemaGenerator) responseFieldMappingsForStatus() map[string]FieldMappingEntry {
	out := map[string]FieldMappingEntry{}
	if g.resourceConfig == nil {
		return out
	}
	for _, action := range []string{ActionGet, ActionFindBy} {
		for _, verb := range g.resourceConfig.Verbs {
			if !strings.EqualFold(verb.Action, action) {
				continue
			}
			for _, m := range verb.FieldMapping {
				if m.InResponse == "" || m.InCustomResource == "" {
					continue
				}
				dest := strings.TrimPrefix(m.InCustomResource, "status.")
				if _, exists := out[dest]; !exists {
					out[dest] = m
				}
			}
		}
	}
	return out
}

// findPropertyByPath is the public entry point for finding a nested property.
// It sets up a recursion guard, inspired by the pattern in spec_builder.go.
func (g *OASSchemaGenerator) findPropertyByPath(schema *Schema, path []string) (Property, bool) {
	guard := safety.NewRecursionGuard(g.generatorConfig.MaxRecursionDepth, g.generatorConfig.MaxRecursionNodes, g.generatorConfig.RecursionTimeout)
	ctx, cancel := guard.WithContext()
	defer cancel()
	return g.findPropertyByPathRec(ctx, schema, path, guard, 0)
}

// findPropertyByPathRec recursively traverses a schema to find a nested property.
// Returns a deep copy of the found property and true, or an empty property and false if not found.
func (g *OASSchemaGenerator) findPropertyByPathRec(ctx context.Context, schema *Schema, path []string, guard *safety.RecursionGuard, depth int) (Property, bool) {
	if schema == nil || len(path) == 0 || guard.Check(ctx, depth) != nil {
		return Property{}, false
	}

	fieldName := path[0]
	//log.Printf("Processing field: %s", fieldName)
	remainingPath := path[1:]
	//log.Printf("Remaining fields to process: %v", remainingPath)

	for _, prop := range schema.Properties {
		if prop.Name == fieldName {
			if len(remainingPath) == 0 {
				// Return a deep copy
				return Property{
					Name:   prop.Name,
					Schema: prop.Schema.deepCopy(),
				}, true
			}
			if prop.Schema == nil || getPrimaryType(prop.Schema.Type) != "object" {
				// Can't traverse further if it's not an object.
				// E.g., the case of "metadata.nested.leaf" where "nested" is a string.
				continue
			}
			// Continue traversing into the sub-schema.
			return g.findPropertyByPathRec(ctx, prop.Schema, remainingPath, guard, depth+1)
		}
	}

	return Property{}, false // Not found at this level
}

// addPropertyByPath is the public entry point for adding a nested property.
// It sets up a recursion guard for safety.
func (g *OASSchemaGenerator) addPropertyByPath(schema *Schema, path []string, propToAdd Property) {
	guard := safety.NewRecursionGuard(g.generatorConfig.MaxRecursionDepth, g.generatorConfig.MaxRecursionNodes, g.generatorConfig.RecursionTimeout)
	ctx, cancel := guard.WithContext()
	defer cancel()
	g.addPropertyByPathRec(ctx, schema, path, propToAdd, guard, 0)
}

// addPropertyByPathRec recursively builds the nested object structure in a schema
// and adds the target property at the correct location.
func (g *OASSchemaGenerator) addPropertyByPathRec(ctx context.Context, schema *Schema, path []string, propToAdd Property, guard *safety.RecursionGuard, depth int) {
	if schema == nil || len(path) == 0 || guard.Check(ctx, depth) != nil {
		return
	}

	fieldName := path[0]
	remainingPath := path[1:]

	// If this is the last part of the path, add the property here.
	if len(remainingPath) == 0 {
		// Avoid adding duplicates.
		for _, p := range schema.Properties {
			if p.Name == fieldName {
				return
			}
		}
		schema.Properties = append(schema.Properties, propToAdd)
		return
	}

	//  Intermediate path segment. Find or create the next object schema.
	var nextSchema *Schema
	found := false
	for _, p := range schema.Properties {
		if p.Name == fieldName {
			nextSchema = p.Schema
			found = true
			break
		}
	}

	if nextSchema != nil && getPrimaryType(nextSchema.Type) != "object" {
		// Error: expected an object to traverse further, but found a different type.
		// Example: if the path is "metadata.nested.leaf" but "nested" is a string and not an object.
		// So we cannot reach "leaf".
		//log.Printf("Warning: expected object type at '%s' but found type '%v'.", fieldName, nextSchema.Type)
		return
	}

	if !found {
		nextSchema = &Schema{Type: []string{"object"}, Properties: []Property{}}
		schema.Properties = append(schema.Properties, Property{Name: fieldName, Schema: nextSchema})
	}

	// Recurse into the next level.
	g.addPropertyByPathRec(ctx, nextSchema, remainingPath, propToAdd, guard, depth+1)
}

// statusFieldsFor returns the field names the status schema is built from: identifiers first, then
// additionalStatusFields. The order matters -- statusFieldPath reports a name present in both stanzas
// against identifiers, matching the entry reached first.
//
// slices.Concat, NOT append(Identifiers, AdditionalStatusFields...): appending onto a slice the caller
// still owns writes into ITS backing array whenever that array has spare capacity, replacing whatever
// the owner had after the append point. Nothing depends on that today, because Identifiers arrives from
// JSON unmarshalling with cap == len so the append always allocates -- but that is a property of the
// caller, not of this function, and one appended-to Identifiers anywhere upstream would turn this into
// silent corruption of the resource config. Same class as the childPath fix in
// rest-dynamic-controller#216.
//
// The error is StatusFieldsOf's refusal of a reserved IDENTIFIER and is passed up unchanged: it is not
// a failure to enumerate, it is the generator declining to build this kind (issue 1154).
func statusFieldsFor(rc *ResourceConfig) ([]string, error) {
	if rc == nil {
		return nil, nil
	}
	kept, _ := PartitionReservedStatusFields(rc.AdditionalStatusFields)
	return StatusFieldsOf(rc.Identifiers, kept)
}

// ReservedStatusFieldNames are the status properties crdgen injects itself (plumbing crdgen
// mergeConditionedStatus), so an entry of the same name cannot be generated: crdgen overwrites
// `conditions` unconditionally, and for `observedGeneration` it REPLACES an untyped declaration and
// REFUSES a non-integer one with *ConventionConflictError (plumbing v1.138.0, plumbing#298). It used to
// KEEP a non-integer one and warn (KindConventionConflict, plumbing#82); that is what this comment said
// until the v1.138.0 bump, and it is why the drop in declaredObserveStatusSchema is load-bearing rather
// than tidiness. The match is EXACT and case-sensitive because crdgen's keys are -- `Conditions` and
// `observedgeneration` are different properties and do not collide.
//
// THREE CHANNELS name a status property, and each gets the treatment its consequence earns: an
// identifier is REFUSED (StatusFieldsOf, issue 1154), an additionalStatusFields entry is DROPPED and
// reported (PartitionReservedStatusFields, issue 1146), and an observeApiRef.statusSchema entry is
// DROPPED and reported (declaredObserveStatusSchema with warnReservedStatusSchemaFieldDropped).
var ReservedStatusFieldNames = []string{"conditions", "observedGeneration"}

// PartitionReservedStatusFields splits additionalStatusFields into the entries that are generated
// (kept, order preserved) and the reserved ones dropped, in declaration order, duplicates kept so
// the count is of entries. It is the ONE place that decides, shared by the generator and the controller's
// condition so the schema and the report cannot disagree.
func PartitionReservedStatusFields(additional []string) (kept, dropped []string) {
	for _, n := range additional {
		if slices.Contains(ReservedStatusFieldNames, n) {
			dropped = append(dropped, n)
		} else {
			kept = append(kept, n)
		}
	}
	return kept, dropped
}

// StatusFieldsOf is the ONE place that answers "which status fields did a definition declare": the
// identifiers, then the additionalStatusFields, not de-duplicated (a name in both stanzas appears twice).
// statusFieldsFor delegates here, and the controller calls it for the StatusFieldsResolved denominator
// (issue 1136), so the count and the generator cannot enumerate different sets.
//
// IT REFUSES A RESERVED IDENTIFIER (issue 1154), and that is deliberately NOT what happens to a reserved
// additionalStatusFields entry. The two inputs have different consequences, so they get different
// treatment, and a future reader must not unify them for tidiness:
//
//   - A reserved additionalStatusFields entry is cosmetic: it only decides whether a status property is
//     mirrored. PartitionReservedStatusFields DROPS it and the controller reports it on
//     StatusFieldsResolved; the kind still serves. That path is not touched here -- additionalStatusFields
//     is concatenated as given, so the caller decides what to pass (the generator passes the kept set,
//     the controller the declared set for its denominator).
//   - A reserved IDENTIFIER is load-bearing: an identifier is how the controller locates the external
//     resource. Dropping one would yield a kind that serves and can never match -- it reconciles forever
//     with every health signal green. That is strictly worse than no CRD, so generation is refused.
//
// The refusal is an error, never an empty slice: a silent zero-value return reads as success to every
// layer above. The check sits here, in the single source for both consumers, so a third caller cannot
// skip it.
func StatusFieldsOf(identifiers, additionalStatusFields []string) ([]string, error) {
	var reserved []string
	for _, id := range identifiers {
		if slices.Contains(ReservedStatusFieldNames, id) {
			reserved = append(reserved, id)
		}
	}
	if len(reserved) > 0 {
		quoted := make([]string, len(reserved))
		for i, n := range reserved {
			quoted[i] = fmt.Sprintf("%q", n)
		}
		return nil, SchemaGenerationError{
			Path: "identifiers." + reserved[0],
			Code: CodeReservedIdentifierRefused,
			Message: fmt.Sprintf(
				"no CRD was generated: identifier(s) %s name a status property the CRD generator "+
					"owns (%s). An identifier is how the controller locates the resource, so it cannot be "+
					"dropped. Rename the identifier to the field the vendor actually returns",
				strings.Join(quoted, ", "), strings.Join(ReservedStatusFieldNames, ", ")),
			Got:      reserved,
			Expected: "identifiers that do not name a generator-owned status property",
		}
	}
	return slices.Concat(identifiers, additionalStatusFields), nil
}

// statusFieldPath names where a status-field warning came from, so the rendered message locates itself.
// These warnings are read by someone holding a RestDefinition, and the stanza plus the entry name is the
// coordinate they can act on.
//
// The status schema is built from identifiers AND additionalStatusFields combined, so a warning could
// always have come from either. This hardcoded "additionalStatusFields.", which sent anyone whose
// IDENTIFIER failed to resolve searching a stanza that does not contain the name. Observed while
// generating a dispatch resource: `workflowId` is an identifier and a path parameter, so it is absent
// from the correlated-run response and warned -- and removing it from additionalStatusFields, where it
// had never been, changed nothing and the warning persisted. The doc comment above already said the
// coordinate should name either stanza; only the implementation disagreed.
func (g *OASSchemaGenerator) statusFieldPath(fieldName string) string {
	// Nil-safe: composeStatusSchema takes the field list as an argument, so it is reachable from a
	// generator built without a resource config (several tests do exactly that). Falling back to the
	// additionalStatusFields label there keeps the previous behaviour rather than panicking.
	if g.resourceConfig != nil && slices.Contains(g.resourceConfig.Identifiers, fieldName) {
		return "identifiers." + fieldName
	}
	return "additionalStatusFields." + fieldName
}
