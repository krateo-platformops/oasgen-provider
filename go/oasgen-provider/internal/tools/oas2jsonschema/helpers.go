package oas2jsonschema

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/safety"
)

// getPrimaryType returns the primary type from a slice of types.
// The "type" slice of types was introduced in OpenAPI 3.1 which allows multiple types including "null".
// Source: https://www.openapis.org/blog/2021/02/16/migrating-from-openapi-3-0-to-3-1-0
func getPrimaryType(types []string) string {
	for _, t := range types {
		if t != "null" {
			return t
		}
	}
	return ""
}

// areTypesCompatible checks if two slices of types are compatible based on their primary non-null type (OAS 3.1).
// The opinionated compatibility rules are:
// 1. If both have a primary type (e.g., "string", "object"), they must be identical.
// 2. If one has a primary type and the other does not (i.e., is only "null" or empty), they are incompatible.
// 3. If neither has a primary type, they are compatible (e.g., ["null"] vs []).
func areTypesCompatible(types1, types2 []string) bool {
	primaryType1 := getPrimaryType(types1)
	primaryType2 := getPrimaryType(types2)

	// If both have a primary type, they must be the same.
	// If one has a primary type and the other doesn't, they are not compatible.
	return primaryType1 == primaryType2
}

// prepareSchemaForCRD prepares a schema for Kubernetes CRD generation by applying transformations.
// Namely:
//   - it merges "allOf" schemas into the parent. NOT only for object types: the merge is gated on
//     `len(schema.AllOf) > 0` alone, deliberately, because real documents wrap a nested object as
//     `{"allOf": [...], "nullable": true}` WITH NO `type` OF ITS OWN -- a consumer measures that shape
//     485 times across two of their thirteen documents. Such a wrapper inherits its type from the
//     member (see the `len(schema.Type) == 0` branch below). Gating this on `type == "object"` drops
//     every nested property of those wrappers; it fails TestAllOfNullableWrapperKeepsNestedProperties
//     plus three pre-existing tests, so the ungated form is load-bearing and tested (#1104).
//     The conversion layer does not merge and says so: see libopenapi_adapter.go's "AllOf handling".
//
// It handles circular references by tracking visited schemas to prevent infinite recursion.
func prepareSchemaForCRD(schema *Schema, config *GeneratorConfig) error {
	if schema == nil {
		return nil
	}

	guard := safety.NewRecursionGuard(config.MaxRecursionDepth, config.MaxRecursionNodes, config.RecursionTimeout)
	ctx, cancel := guard.WithContext()
	defer cancel()

	return prepareSchemaForCRDWithVisited(ctx, schema, guard, make(map[*Schema]*Schema), 0)
}

// prepareSchemaForCRDWithVisited is the internal implementation that tracks visited schemas
// to handle circular references safely using placeholder schemas.
func prepareSchemaForCRDWithVisited(
	ctx context.Context,
	schema *Schema,
	guard *safety.RecursionGuard,
	visited map[*Schema]*Schema,
	depth int,
) error {
	if schema == nil {
		return nil
	}

	// Check recursion limits
	if err := guard.Check(ctx, depth); err != nil {
		//TODO: consider logging at debug level
		log.Printf("CRD preparation recursion aborted at depth %d: %v", depth, err)
		return fmt.Errorf("recursion limit exceeded: %w", err)
	}

	// Detect already processed: if we've seen this schema before, skip processing
	if _, exists := visited[schema]; exists {
		//log.Printf("Already processed schema at depth %d: %v", depth, schema)
		//log.Printf("Schema info: Type=%v, Description=%q, Properties=%d", schema.Type, schema.Description, len(schema.Properties))
		//log.Printf("Skipping further processing.")
		return nil // Already processed
	}

	// Mark this schema as being processed
	visited[schema] = schema

	// Gracefully handle any panics during processing
	defer func() {
		if r := recover(); r != nil {
			//TODO: consider logging at debug level
			log.Printf("CRD preparation panic at depth %d: %v", depth, r)
		}
	}()

	// Process array items
	if getPrimaryType(schema.Type) == "array" && schema.Items != nil {
		if err := prepareSchemaForCRDWithVisited(ctx, schema.Items, guard, visited, depth+1); err != nil {
			return fmt.Errorf("failed to process array items: %w", err)
		}
	}

	// A union's members are prepared like any nested schema (a member may itself use allOf), but nothing
	// is merged into the parent: crdgen reads the members as they are (issue 563).
	for _, member := range append(append([]*Schema{}, schema.OneOf...), schema.AnyOf...) {
		if err := prepareSchemaForCRDWithVisited(ctx, member, guard, visited, depth+1); err != nil {
			return fmt.Errorf("failed to process oneOf/anyOf member: %w", err)
		}
	}

	// Process AllOf schemas and merge properties for object types
	if len(schema.AllOf) > 0 {
		// Create temporary slices to hold merged properties, required fields and enum values
		var mergedProperties []Property
		var mergedRequired []string
		var mergedEnum []interface{} // This is the case where there are only enum values and no properties

		// Read BEFORE the loop: the loop inherits a Type into schema.Type, after which "had no type of its
		// own" can no longer be told from "was typed".
		wrapperUntyped := len(schema.Type) == 0
		allMembersNullable := true
		members := 0

		for _, allOfSchema := range schema.AllOf {
			// Recursively prepare each schema within the allOf list
			if err := prepareSchemaForCRDWithVisited(ctx, allOfSchema, guard, visited, depth+1); err != nil {
				return fmt.Errorf("failed to process allOf schema: %w", err)
			}

			// Merge from the child schema
			if allOfSchema != nil {
				members++
				if !allOfSchema.Nullable {
					allMembersNullable = false
				}
				mergedProperties = append(mergedProperties, allOfSchema.Properties...)
				mergedRequired = append(mergedRequired, allOfSchema.Required...)
				if len(allOfSchema.Enum) > 0 && len(allOfSchema.Properties) == 0 {
					// If the allOf schema has enum values but no properties, we consider its enum values
					// Example reference: SubnetType in ArubaCloud Subnet schema
					mergedEnum = append(mergedEnum, allOfSchema.Enum...)
				}

				// Inherit type only if the main schema doesn't have one
				if len(schema.Type) == 0 && len(allOfSchema.Type) > 0 {
					schema.Type = allOfSchema.Type
				} else {
					// If both have types, ensure they are compatible
					// Otherwise, log a warning
					if !areTypesCompatible(schema.Type, allOfSchema.Type) {
						log.Printf("Warning: Incompatible types in allOf merge: %v vs %v", schema.Type, allOfSchema.Type)
						//log.Printf("Schema info: Type=%v, Description=%q, Properties=%d", schema.Type, schema.Description, len(schema.Properties))
					}
				}
			}
		}

		// NULLABILITY DECLARED ON THE MEMBERS (issue 1129). `{allOf: [{$ref: X}]}` with X declaring
		// `nullable: true` is the usual way a vendor wraps a $ref, and the merge used to copy a member's
		// properties, required and type but not its nullability -- so the document said null was legal and
		// the CRD refused it. A null is valid against an allOf only if EVERY branch admits it, and the
		// wrapper's own constraints must too: a wrapper with a type of its own and no `nullable` does not,
		// so it is left alone. An explicit `nullable: true` on the wrapper is untouched (#1104).
		if wrapperUntyped && members > 0 && allMembersNullable {
			schema.Nullable = true
		}

		// Append the merged properties to the original schema
		propIndex := make(map[string]int)
		// start with existing properties and map their names to indexes
		for i, p := range schema.Properties {
			propIndex[p.Name] = i
		}
		for _, p := range mergedProperties {
			if _, exists := propIndex[p.Name]; exists {
				// If property already exists, we keep the existing one (no overwrite policy)
				//log.Printf("Property '%s' already exists in schema; skipping merge from allOf", p.Name)
			} else {
				// New property, add it
				propIndex[p.Name] = len(schema.Properties) // new index (last position)
				schema.Properties = append(schema.Properties, p)
			}
		}

		// 'required' and 'enum', deduplicated IN FIRST-SEEN ORDER.
		//
		// Both used to be rebuilt by ranging the dedup map, and Go RANDOMISES map iteration -- so a
		// generated CRD was not byte-reproducible. Measured: six renders of one document gave
		// ['Advanced','Basic'] once and ['Basic','Advanced'] five times (#397).
		//
		// That matters because consumers diff generated CRDs between versions to decide whether a pin is
		// safe, and a reordering with identical membership is indistinguishable in a naive diff from a
		// real change. It also makes the CRDs drift guard a coin flip and makes `helm upgrade` write a
		// CRD that has not changed.
		//
		// FIRST-SEEN, NOT SORTED, and that is deliberate. sameEnum (spec_builder.go) compares enums as
		// ORDERED lists because that is how a document writes them -- so sorting would change meaning,
		// and it would also reorder documents that never use allOf, producing a diff carrying no
		// information. The two sites in configuration_builder.go are the opposite case: their maps are
		// keyed by parameter type and scheme name, with no document order to preserve, so those sort.
		//
		// This is #110's root cause in a second place -- "the first array-valued key while ranging
		// bodyMap, and Go randomises map iteration order" -- and the reason it was still here is that
		// the lesson was applied at the site that produced the bug and never swept for.
		schema.Required = dedupeStringsFirstSeen(schema.Required, mergedRequired)
		schema.Enum = dedupeValuesFirstSeen(schema.Enum, mergedEnum)

		// Clear AllOf field after merging
		schema.AllOf = nil
	}

	// Process object properties recursively
	for _, prop := range schema.Properties {
		if err := prepareSchemaForCRDWithVisited(ctx, prop.Schema, guard, visited, depth+1); err != nil {
			return fmt.Errorf("failed to process property '%s': %w", prop.Name, err)
		}
	}

	return nil
}

// schemaToMap converts our domain-specific Schema object into a map[string]interface{}
// suitable for JSON marshalling.
// It handles circular references to prevent stack overflow.
func schemaToMap(schema *Schema, config *GeneratorConfig) (map[string]interface{}, error) {
	if schema == nil {
		return nil, nil
	}

	guard := safety.NewRecursionGuard(config.MaxRecursionDepth, config.MaxRecursionNodes, config.RecursionTimeout)
	ctx, cancel := guard.WithContext()
	defer cancel()

	return schemaToMapWithVisited(ctx, schema, guard, make(map[*Schema]map[string]interface{}), 0)
}

// schemaToMapWithVisited is the internal implementation that tracks visited schemas
// to handle circular references by creating reference placeholders instead of preserving cycles.
func schemaToMapWithVisited(
	ctx context.Context,
	schema *Schema,
	guard *safety.RecursionGuard,
	visited map[*Schema]map[string]interface{},
	depth int,
) (map[string]interface{}, error) {
	if schema == nil {
		return nil, nil
	}

	// Check recursion limits
	if err := guard.Check(ctx, depth); err != nil {
		log.Printf("Schema to map conversion recursion aborted at depth %d: %v", depth, err)
		// Return a simple reference placeholder to break the cycle
		return map[string]interface{}{
			"type":        "object",
			"description": "Circular reference detected - processing aborted",
		}, nil
	}

	// Return existing map if we've already started processing this schema
	if _, exists := visited[schema]; exists {
		// Instead of returning the same reference (which could cause JSON marshalling issues),
		// return a reference placeholder
		return map[string]interface{}{
			"type":        "object",
			"description": "Circular reference",
		}, nil
	}

	// Create new map and register it before processing to handle circular references
	m := make(map[string]interface{})
	visited[schema] = m

	// Gracefully handle any panics during conversion
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Schema to map conversion panic at depth %d: %v", depth, r)
		}
	}()

	// Process type field
	if len(schema.Type) > 0 {
		if len(schema.Type) == 1 {
			m["type"] = schema.Type[0]
		} else {
			m["type"] = schema.Type
		}
	}

	// Process optional string fields
	if schema.Description != "" {
		m["description"] = schema.Description
	}

	// Process required fields
	if len(schema.Required) > 0 {
		m["required"] = schema.Required
	}

	// Process default value
	if schema.Default != nil {
		m["default"] = schema.Default
	}

	// Process additional properties. crdgen accepts either form on the wire (its own AdditionalProperties
	// unmarshals from a bool or a nested schema), so the object form is emitted as the value sub-schema and
	// reaches the CRD as a typed map; the boolean form is emitted as before.
	if schema.AdditionalProperties != nil {
		if schema.AdditionalProperties.IsSchema() {
			apMap, err := schemaToMapWithVisited(ctx, schema.AdditionalProperties.Schema, guard, visited, depth+1)
			if err != nil {
				return nil, fmt.Errorf("failed to convert additionalProperties schema: %w", err)
			}
			if apMap != nil {
				m["additionalProperties"] = apMap
			}
		} else if schema.AdditionalProperties.Bool {
			m["additionalProperties"] = true
		}
	}

	// Process max properties
	if schema.MaxProperties > 0 {
		m["maxProperties"] = schema.MaxProperties
	}
	if schema.MinProperties != nil {
		m["minProperties"] = *schema.MinProperties
	}

	// nullable is emitted only when true: apiextensions treats false and absent identically, so writing
	// the default would add a key to every property in every generated CRD for no gain.
	if schema.Nullable {
		m["nullable"] = true
	}

	// Process object properties
	if len(schema.Properties) > 0 {
		props := make(map[string]interface{})
		for _, p := range schema.Properties {
			propMap, err := schemaToMapWithVisited(ctx, p.Schema, guard, visited, depth+1)
			if err != nil {
				return nil, fmt.Errorf("failed to convert property '%s': %w", p.Name, err)
			}
			if propMap != nil {
				props[p.Name] = propMap
			}
		}
		if len(props) > 0 {
			m["properties"] = props
		}
	}

	// Process array items
	if schema.Items != nil {
		itemsMap, err := schemaToMapWithVisited(ctx, schema.Items, guard, visited, depth+1)
		if err != nil {
			return nil, fmt.Errorf("failed to convert items schema: %w", err)
		}
		if itemsMap != nil {
			m["items"] = itemsMap
		}
	}

	// Process AllOf
	// In theory, AllOf should have been merged already during CRD preparation (`prepareSchemaForCRD` function).
	// And the `AllOf` field should be empty after that.
	// Therefore no `AllOf` field should remain at this point.
	// Kept here for safety. TODO: consider removing this block.
	if len(schema.AllOf) > 0 {
		// consider adding a log here to indicate unexpected AllOf presence
		//log.Printf("[UNEXPTECTED] Processing allOf inside schemaToMapWithVisited at depth %d", depth)
		//log.Printf("[UNEXPTECTED] Schema info: Type=%v, Description=%q, Properties=%d", schema.Type, schema.Description, len(schema.Properties))
		allOfList := make([]interface{}, 0, len(schema.AllOf))
		for i, s := range schema.AllOf {
			allOfMap, err := schemaToMapWithVisited(ctx, s, guard, visited, depth+1)
			if err != nil {
				return nil, fmt.Errorf("failed to convert allOf item %d: %w", i, err)
			}
			if allOfMap != nil {
				allOfList = append(allOfList, allOfMap)
			}
		}
		if len(allOfList) > 0 {
			m["allOf"] = allOfList
		}
	}

	// oneOf / anyOf (issue 563), present only on a schema with no type of its own.
	for _, u := range []struct {
		key     string
		members []*Schema
	}{{"oneOf", schema.OneOf}, {"anyOf", schema.AnyOf}} {
		list := make([]interface{}, 0, len(u.members))
		for i, member := range u.members {
			memberMap, err := schemaToMapWithVisited(ctx, member, guard, visited, depth+1)
			if err != nil {
				return nil, fmt.Errorf("failed to convert %s member %d: %w", u.key, i, err)
			}
			if memberMap != nil {
				list = append(list, memberMap)
			}
		}
		if len(list) > 0 {
			m[u.key] = list
		}
	}

	// Process enum values
	if len(schema.Enum) > 0 {
		m["enum"] = schema.Enum
	}

	// Process numeric format. Emitting the format keeps the integer width
	// (notably int64) so downstream CRD generation does not silently treat the
	// field as int32 — which would make the kube-apiserver reject any value
	// above 2^31-1 (e.g. byte-sized fields such as disk size or memory). Only
	// the well-known numeric formats are emitted as a JSON Schema "format";
	// other formats remain captured in the description.
	switch schema.Format {
	case "int32", "int64", "float", "double":
		m["format"] = schema.Format
	}

	// Validation keywords (#249). Emitted under their JSON Schema names, which is what a CRD's schema
	// uses. An invalid `pattern` never reaches here -- validatePatterns clears it and warns first,
	// because a pattern the API server cannot compile makes it refuse the whole CustomResourceDefinition.
	if schema.Pattern != "" {
		m["pattern"] = schema.Pattern
	}
	if schema.MinLength != nil {
		m["minLength"] = *schema.MinLength
	}
	if schema.MaxLength != nil {
		m["maxLength"] = *schema.MaxLength
	}
	if schema.Minimum != nil {
		m["minimum"] = *schema.Minimum
	}
	if schema.Maximum != nil {
		m["maximum"] = *schema.Maximum
	}
	if schema.ExclusiveMinimum {
		m["exclusiveMinimum"] = true
	}
	if schema.ExclusiveMaximum {
		m["exclusiveMaximum"] = true
	}
	if schema.MultipleOf != nil {
		m["multipleOf"] = *schema.MultipleOf
	}
	if schema.MinItems != nil {
		m["minItems"] = *schema.MinItems
	}
	if schema.MaxItems != nil {
		m["maxItems"] = *schema.MaxItems
	}
	if schema.UniqueItems {
		m["uniqueItems"] = true
	}

	// Process extensions
	if len(schema.Extensions) > 0 {
		for k, v := range schema.Extensions {
			m[k] = v
		}
	}

	return m, nil
}

// GenerateJsonSchema converts a domain-specific Schema object into a JSON schema byte slice.
func GenerateJsonSchema(schema *Schema, config *GeneratorConfig) ([]byte, error) {
	schemaMap, err := schemaToMap(schema, config)
	if err != nil {
		return nil, fmt.Errorf("failed to convert schema to map: %w", err)
	}

	if schemaMap == nil {
		return []byte("null"), nil
	}

	return json.MarshalIndent(schemaMap, "", "  ")
}

// dedupeStringsFirstSeen concatenates the inputs and drops repeats, keeping the order of first
// appearance. The seen-set is a map, but it is only CONSULTED -- never ranged -- so nothing about the
// output order comes from it.
func dedupeStringsFirstSeen(lists ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, list := range lists {
		for _, v := range list {
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

// dedupeValuesFirstSeen is dedupeStringsFirstSeen for enum values.
//
// The key is `interface{}`, so it carries the same constraint the previous code did: a value that is not
// comparable (a slice or a map in an enum) would panic on map insert. That is pre-existing and unchanged
// -- noted rather than fixed here, because changing it is a separate decision and this change is about
// ordering only.
func dedupeValuesFirstSeen(lists ...[]interface{}) []interface{} {
	seen := make(map[interface{}]struct{})
	var out []interface{}
	for _, list := range lists {
		for _, v := range list {
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}
