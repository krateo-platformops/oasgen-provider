package oas2jsonschema

import (
	"context"
	"errors"
	"fmt"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/safety"
)

const (
	ActionGet    = "get"
	ActionFindBy = "findby"
	ActionCreate = "create"
	ActionUpdate = "update"
	// ActionDispatch is the non-CRUD verb for a fire-and-forget endpoint (#199). It is both a MUTATING
	// verb (it supplies the spec base schema, as create does) and an OBSERVABLE one (its correlation
	// collection supplies the status base schema, as findby does) -- which is why it appears in both
	// roles below rather than slotting into either existing group.
	ActionDispatch = "dispatch"
)

func ValidateSchemas(docs *DocumentSet, verbs []Verb, config *GeneratorConfig) []error {
	return ValidateSchemasFor(docs, verbs, config, nil)
}

// ValidateSchemasFor is ValidateSchemas with the declared identifiers (#1223).
func ValidateSchemasFor(docs *DocumentSet, verbs []Verb, config *GeneratorConfig, identifiers []string) []error {
	baseAction, err := determineBaseAction(verbs)
	if err != nil {
		return []error{err}
	}

	var errors []error
	for _, verb := range verbs {
		// Determine if the current verb is one we need to compare against the base.
		isComparable := verb.Action == ActionCreate || verb.Action == ActionUpdate
		if baseAction == ActionGet && verb.Action == ActionFindBy {
			isComparable = true
		}
		// There is nothing to compare against a dispatch base: the dispatch's own response is the 204-empty
		// body that made this verb necessary, and CEL forbids create/update alongside it anyway.
		if baseAction == ActionDispatch {
			isComparable = false
		}
		// Nor is there anything to compare FROM an async verb: its own response is an operation handle --
		// a 202 carrying {"operationId": ...} -- not the resource. The resource shape comes from the get
		// verb, and postGet re-reads it once the operation succeeds. Comparing anyway reported a missing
		// create schema for a definition that is entirely correct (#228), which is the same mistake as
		// reporting a missing base action for a dispatch: a warning about a shape the verb is DEFINED not
		// to have.
		if isAsyncVerb(verb) {
			isComparable = false
		}

		if isComparable {
			// Perform the comparison against the base action schema.
			errors = append(errors, compareActionResponseSchemas(docs, verbs, verb.Action, baseAction, config, identifiers)...)
		}
	}

	return errors
}

// TODO: make it configurable in the config
func determineBaseAction(verbs []Verb) (string, error) {
	hasGet := false
	hasFindBy := false
	for _, verb := range verbs {
		if verb.Action == ActionGet {
			hasGet = true
			break // 'get' takes precedence
		}
		if verb.Action == ActionFindBy {
			hasFindBy = true
		}
	}

	if hasGet {
		return ActionGet, nil
	}
	if hasFindBy {
		return ActionFindBy, nil
	}
	// A dispatch resource legitimately has neither. Its observation is the correlation collection, which
	// composeStatusSchema resolves directly, so there is nothing here to compare a mutating verb's
	// response against -- a dispatch's own response is typically 204 with no body at all. Reporting
	// CodeMissingBaseAction would make every correctly-declared dispatch resource carry a validation
	// warning for a base action it is defined not to have.
	for _, verb := range verbs {
		if verb.Action == ActionDispatch {
			return ActionDispatch, nil
		}
	}

	return "", SchemaValidationError{
		Code:    CodeMissingBaseAction,
		Message: "no 'get' or 'findby' action found to serve as a base for schema validation",
	}
}

func compareActionResponseSchemas(docs *DocumentSet, verbs []Verb, action1, action2 string, config *GeneratorConfig, identifiers []string) []error {
	// A SUCCESS RESPONSE WITH NO BODY IS NOT AN AUTHORING ERROR, so there is nothing to report and nothing
	// to compare (#484's sibling). A documented 204 is the normal case: the vendor says success carries no
	// body, the author cannot add one, and rewriting the asset to silence the warning would make the
	// document false. Measured on a consumer's 32 kinds, 7 of their 12 validation warnings were this shape
	// and every one of them was permanent and unactionable.
	//
	// errors.Is on a SENTINEL rather than a string match on the message, because the distinction is the
	// extractor's to make: it alone knows whether a success response was declared with no content or with
	// content it could not read. The second IS worth reporting -- something was returned and we could not
	// use it -- and that path still warns.
	schema2, err := ExtractSchemaForActionFor(docs, verbs, action2, config, identifiers)
	if err != nil {
		if errors.Is(err, ErrSuccessResponseHasNoBody) {
			return nil
		}
		return []error{SchemaValidationError{
			Code:    CodeActionSchemaMissing,
			Message: fmt.Sprintf("could not extract base schema for action '%s': %v", action2, err),
		}}
	}

	schema1, err := ExtractSchemaForActionFor(docs, verbs, action1, config, identifiers)
	if err != nil {
		if errors.Is(err, ErrSuccessResponseHasNoBody) {
			return nil
		}
		return []error{SchemaValidationError{
			Code:    CodeActionSchemaMissing,
			Message: fmt.Sprintf("could not extract schema for action '%s' to compare: %v", action1, err),
		}}
	}

	return compareSchemas(rootPath, schema1, schema2, action1, action2, config)
}

type schemaPair struct {
	s1 *Schema
	s2 *Schema
}

func compareSchemas(path string, schema1, schema2 *Schema, action1, action2 string, config *GeneratorConfig) []error {
	guard := safety.NewRecursionGuard(config.MaxRecursionDepth, config.MaxRecursionNodes, config.RecursionTimeout)
	ctx, cancel := guard.WithContext()
	defer cancel()

	visited := make(map[schemaPair]bool)
	return compareSchemasRec(ctx, guard, visited, 0, path, schema1, schema2, action1, action2)
}

func compareSchemasRec(ctx context.Context, guard *safety.RecursionGuard, visited map[schemaPair]bool, depth int, path string, schema1, schema2 *Schema, action1, action2 string) []error {
	if err := guard.Check(ctx, depth); err != nil {
		return []error{SchemaValidationError{
			Path:    path,
			Code:    CodeRecursionLimitExceeded,
			Message: fmt.Sprintf("recursion limit exceeded at path '%s': %v", path, err),
		}}
	}

	pair := schemaPair{s1: schema1, s2: schema2}
	if visited[pair] {
		return nil // Cycle detected, stop comparison here.
	}
	visited[pair] = true
	defer delete(visited, pair) // Clean up after recursion in order to allow validations of other branches

	var errors []error

	if schema1 == nil && schema2 == nil {
		return nil
	}
	if schema1 == nil {
		return []error{SchemaValidationError{Path: path, Message: "first schema is nil"}}
	}
	if schema2 == nil {
		return []error{SchemaValidationError{Path: path, Message: "second schema is nil"}}
	}

	schema1HasProps := len(schema1.Properties) > 0
	schema2HasProps := len(schema2.Properties) > 0

	if !schema1HasProps && !schema2HasProps {
		if !areTypesCompatible(schema1.Type, schema2.Type) {
			errors = append(errors, SchemaValidationError{
				Path:     path,
				Code:     CodeTypeMismatch,
				Message:  fmt.Sprintf("type mismatch: first schema types are '%v', second are '%v'", schema1.Type, schema2.Type),
				Got:      schema1.Type,
				Expected: schema2.Type,
			})
		}
		return errors
	}

	if schema1HasProps != schema2HasProps {
		msg := "schema mismatch: response for action '%s' has properties but response for action '%s' does not"
		if !schema1HasProps {
			msg = "schema mismatch: response for action '%s' does not have properties but response for action '%s' does"
		}
		// ONLY the root occurrence takes its own code. At the root the whole response body has no
		// properties, which for a vendor's empty-object convention (a 201 `type: object` on create beside a
		// modelled get) is a benign, permanent shape a consumer wants to accept. At a NESTED path a wholly
		// property-less object usually means a free-form map on one side and a modelled object on the
		// other, which is a real modelling difference the consumer wants to keep failing their gate. Giving
		// every path the new code would let a nested regression pass as the expected root one.
		code := CodePropertyMismatch
		if isWholeResponseBody(depth) {
			code = CodeResponseHasNoProperties
		}
		errors = append(errors, SchemaValidationError{
			Path:    path,
			Code:    code,
			Message: fmt.Sprintf(msg, action1, action2),
		})
		return errors
	}

	props2 := make(map[string]Property)
	for _, p := range schema2.Properties {
		props2[p.Name] = p
	}

	for _, prop1 := range schema1.Properties {
		prop2, ok := props2[prop1.Name]
		if !ok {
			continue
		}

		currentPath := buildPath(path, prop1.Name)

		if prop1.Schema == nil || prop2.Schema == nil {
			if prop1.Schema != prop2.Schema {
				errors = append(errors, SchemaValidationError{
					Path:    currentPath,
					Code:    CodePropertyMismatch,
					Message: fmt.Sprintf("schema for property '%s' is nil in one definition but not the other", currentPath),
				})
			}
			continue
		}

		if !areTypesCompatible(prop1.Schema.Type, prop2.Schema.Type) {
			errors = append(errors, SchemaValidationError{
				Path:     currentPath,
				Code:     CodeTypeMismatch,
				Message:  fmt.Sprintf("type mismatch for field '%s': first schema types are '%v', second are '%v'", currentPath, prop1.Schema.Type, prop2.Schema.Type),
				Got:      prop1.Schema.Type,
				Expected: prop2.Schema.Type,
			})
			continue
		}

		switch getPrimaryType(prop1.Schema.Type) {
		case "object":
			// recursively compare object schemas
			errors = append(errors, compareSchemasRec(ctx, guard, visited, depth+1, currentPath, prop1.Schema, prop2.Schema, action1, action2)...)
		case "array":
			if prop1.Schema.Items != nil && prop2.Schema.Items != nil {
				// recursively compare array item schemas
				errors = append(errors, compareSchemasRec(ctx, guard, visited, depth+1, currentPath, prop1.Schema.Items, prop2.Schema.Items, action1, action2)...)
			} else if prop1.Schema.Items != nil && prop2.Schema.Items == nil {
				errors = append(errors, SchemaValidationError{
					Path:    currentPath,
					Code:    CodeMissingArrayItems,
					Message: "second schema has no items for array",
				})
			} else if prop1.Schema.Items == nil && prop2.Schema.Items != nil {
				errors = append(errors, SchemaValidationError{
					Path:    currentPath,
					Code:    CodeMissingArrayItems,
					Message: "first schema has no items for array",
				})
			}
		}
	}

	return errors
}

// rootPath is how the comparison labels the whole response body in a finding's Path.
const rootPath = "."

// isWholeResponseBody reports whether a comparison frame is the top of the comparison, i.e. the whole
// response body rather than a property or array item within it. It is decided by recursion depth, which
// compareSchemasRec increments on every descent, and not by the path string: the path "." is only how the
// caller labels the root, and a property literally named "." would reproduce it at a nested level.
func isWholeResponseBody(depth int) bool {
	return depth == 0
}

func buildPath(base, field string) string {
	if base == rootPath {
		return field
	}
	return fmt.Sprintf("%s.%s", base, field)
}

// isAsyncVerb reports whether a verb declares an asynchronous operation, and therefore answers with an
// operation handle rather than the resource. Named rather than inlined so the exemption reads the same
// way at the call site as the dispatch one beside it, and so a test can state the rule directly.
func isAsyncVerb(v Verb) bool {
	return v.Async != nil
}
