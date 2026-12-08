package oas2jsonschema

import (
	"fmt"
	"sort"
	"strings"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/pathparsing"
)

// ErrAmbiguousCollection is returned when a findby response is an envelope with more than one array
// property and the RestDefinition did not say which one holds the collection.
//
// It is an ERROR rather than a choice, and that is the whole design decision. The runtime side used to
// take "the first value that is a list" while ranging a Go map, and Go randomises map iteration order --
// so with two arrays it searched a different one on different reconciles. Nobody would write that rule
// deliberately; it read as a sensible default and behaved as a coin flip.
//
// Failing generation is loud, happens once, at the moment the author can still fix it, and names the
// candidates. Guessing is quiet, happens forever, and when it guesses wrong the findby reports not-found
// -- which the reconciler acts on by CREATING, so the cost of a wrong guess is a duplicated external
// resource rather than an error anyone sees (#110).
type ErrAmbiguousCollection struct {
	Candidates []string
}

func (e *ErrAmbiguousCollection) Error() string {
	return fmt.Sprintf(
		"findby response is an envelope with %d array properties (%s), so which one holds the collection "+
			"cannot be determined; declare itemsPath on the findby verb to say which",
		len(e.Candidates), strings.Join(e.Candidates, ", "))
}

// unwrapFindByItems returns the schema of ONE item of the collection a findby response carries.
//
// The rule below is the generator's half of a contract the controller must implement identically: the
// generator uses it to find the item's SCHEMA, the controller to find the item DATA. If the two picked
// different properties, the generated CRD would describe a list the controller never reads -- the same
// class of silent divergence as a field that exists in only one of the two type systems.
//
//	bare array            -> its Items, as before
//	itemsPath declared    -> that property's Items
//	exactly one array, SCALAR items -> the schema unchanged: the array is a field OF the object (a list
//	                                   of tags, say), so the envelope IS the item (#1223)
//	exactly one array, OBJECT items -> decided by the DECLARED IDENTIFIERS: if the envelope itself declares
//	                                   every one of them (and there is at least one), the envelope IS the
//	                                   item and the array is a child collection; otherwise the array is
//	                                   unwrapped, as before. Partial overlap is not evidence of identity.
//	two or more arrays    -> *ErrAmbiguousCollection; never a guess
//	no array at all       -> the schema unchanged (a findby may legitimately return a single object)
//
// The rest-dynamic-controller's ExtractItemsFromResponseFor is the same switch decided on the actual body.
func unwrapFindByItems(schema *Schema, itemsPath string) (*Schema, error) {
	return unwrapFindByItemsFor(schema, itemsPath, nil)
}

// unwrapFindByItemsFor is unwrapFindByItems with the findby's declared identifiers.
func unwrapFindByItemsFor(schema *Schema, itemsPath string, identifiers []string) (*Schema, error) {
	if schema == nil {
		return nil, nil
	}

	// A bare array response. This is the case that always worked, and it needs no envelope reasoning.
	if schema.Items != nil {
		return schema.Items.deepCopy(), nil
	}

	if itemsPath != "" {
		found, err := arrayAtPath(schema, itemsPath)
		if err != nil {
			return nil, err
		}
		return found, nil
	}

	arrays := arrayPropertyNames(schema)
	switch len(arrays) {
	case 0:
		// No collection property. A findby whose 200 is a single object is legitimate -- the controller
		// treats such a body as a list of one -- so this is not an error, and the envelope IS the item.
		return schema.deepCopy(), nil
	case 1:
		if envelopeIsTheItem(schema, arrays[0], identifiers) {
			// The array is a field of the object (scalar items) or a child collection of it (the
			// object carries the identifiers itself). Unwrapping it replaced a whole resource schema
			// with the array's items, so no identifier was ever found (#1223).
			return schema.deepCopy(), nil
		}
		for _, p := range schema.Properties {
			if p.Name == arrays[0] && p.Schema != nil && p.Schema.Items != nil {
				return p.Schema.Items.deepCopy(), nil
			}
		}
		return schema.deepCopy(), nil
	default:
		return nil, &ErrAmbiguousCollection{Candidates: arrays}
	}
}

// envelopeIsTheItem answers, for an object with exactly one array property, whether the OBJECT is the item.
// Yes when the array's items are scalar, or when the object itself declares EVERY declared identifier.
//
// With no declared identifiers there is no identity evidence, so the answer is no: "every identifier is
// present" over an empty list is vacuously true and would claim the envelope for every identifier-less kind.
func envelopeIsTheItem(schema *Schema, arrayName string, identifiers []string) bool {
	if singleArrayHasScalarItems(schema, arrayName) {
		return true
	}
	return schemaDeclaresEveryIdentifier(schema, identifiers)
}

// schemaDeclaresEveryIdentifier reports whether every identifier resolves to a property of schema, using the
// same dotted-path dialect the runtime reads identifiers with. False for an empty list.
func schemaDeclaresEveryIdentifier(schema *Schema, identifiers []string) bool {
	if len(identifiers) == 0 {
		return false
	}
	for _, id := range identifiers {
		segs, err := pathparsing.ParsePath(id)
		if err != nil || len(segs) == 0 {
			return false
		}
		cur := schema
		for _, seg := range segs {
			var next *Schema
			if cur != nil {
				for _, p := range cur.Properties {
					if p.Name == seg {
						next = p.Schema
						break
					}
				}
			}
			if next == nil {
				return false
			}
			cur = next
		}
	}
	return true
}

// isScalarSchema reports whether s is a JSON scalar (string, number, integer, boolean). An untyped
// schema, an object and an array are all NOT scalar: "cannot prove scalar" is not scalar.
func isScalarSchema(s *Schema) bool {
	if s == nil || len(s.Properties) > 0 || s.Items != nil {
		return false
	}
	seen := false
	for _, t := range s.Type {
		switch t {
		case "string", "number", "integer", "boolean":
			seen = true
		case "null":
		default:
			return false
		}
	}
	return seen
}

// singleArrayHasScalarItems reports whether the named array property of schema holds scalar items.
func singleArrayHasScalarItems(schema *Schema, name string) bool {
	for _, p := range schema.Properties {
		if p.Name == name && p.Schema != nil && p.Schema.Items != nil {
			return isScalarSchema(p.Schema.Items)
		}
	}
	return false
}

// findByCanReturnMoreThanOneItem answers whether a findby response can carry MORE THAN ONE candidate.
//
// It is the counting half of unwrapFindByItems' rule: that function asks which schema ONE item has, this
// one asks how many items there can be, and both have to read the same document the same way.
// TestTheCollectionCountAgreesWithTheUnwrapRule pins the correspondence branch by branch, because the two
// drifting apart would make #444's warning fire on exactly the definitions it must stay quiet about.
//
// The answer is ASYMMETRIC on purpose: false is a proof, true may be an inability to prove.
//
//	bare array            -> true
//	itemsPath declared    -> true  (the author named a collection property)
//	exactly one array     -> true, unless the body is the item (scalar items, or the object carries every
//	                         declared identifier itself): then there is one candidate (#1223)
//	two or more arrays    -> true  (ambiguous WHICH collection, but certainly a collection)
//	nil schema            -> true  (undocumented response; not evidence of a single object)
//	no array at all       -> FALSE: the body IS the item, and the controller wraps such a body as a list
//	                         of exactly one (ExtractItemsFromResponse case 3), so there is only ever one
//	                         candidate and OR cannot adopt anything else.
func findByCanReturnMoreThanOneItem(schema *Schema, itemsPath string, identifiers []string) bool {
	if schema == nil || itemsPath != "" || schema.Items != nil {
		return true
	}
	arrays := arrayPropertyNames(schema)
	if len(arrays) == 1 && envelopeIsTheItem(schema, arrays[0], identifiers) {
		return false // the body is the item (#1223)
	}
	return len(arrays) > 0
}

// arrayPropertyNames returns the names of every top-level array-typed property, sorted so the error
// message is stable rather than dependent on document order.
func arrayPropertyNames(schema *Schema) []string {
	var out []string
	for _, p := range schema.Properties {
		if p.Schema != nil && p.Schema.Items != nil {
			out = append(out, p.Name)
		}
	}
	sort.Strings(out)
	return out
}

// arrayAtPath walks a declared itemsPath and returns the schema of ONE element of the array it names.
//
// A declared path that does not resolve, or resolves to something that is not an array, is an error and
// not a fallback to the single-array rule. The author stated where the collection is; if that statement
// is wrong, quietly searching somewhere else would hide the mistake at the one moment it is cheap to fix.
func arrayAtPath(schema *Schema, itemsPath string) (*Schema, error) {
	segs, err := pathparsing.ParsePath(itemsPath)
	if err != nil || len(segs) == 0 {
		return nil, fmt.Errorf("itemsPath %q is not a valid path: %v", itemsPath, err)
	}

	cur := schema
	for i, seg := range segs {
		if cur == nil {
			return nil, fmt.Errorf("itemsPath %q: no schema at %q", itemsPath, strings.Join(segs[:i], "."))
		}
		var next *Schema
		for _, p := range cur.Properties {
			if p.Name == seg {
				next = p.Schema
				break
			}
		}
		if next == nil {
			return nil, fmt.Errorf(
				"itemsPath %q names %q, which is not present in the findby response schema (available: %s)",
				itemsPath, seg, strings.Join(propertyNames(cur), ", "))
		}
		cur = next
	}

	if cur.Items == nil {
		return nil, fmt.Errorf("itemsPath %q resolves to a %s, not an array; it must name the collection property",
			itemsPath, typeOrObject(cur))
	}
	return cur.Items.deepCopy(), nil
}

func propertyNames(schema *Schema) []string {
	out := make([]string, 0, len(schema.Properties))
	for _, p := range schema.Properties {
		out = append(out, p.Name)
	}
	sort.Strings(out)
	return out
}

func typeOrObject(schema *Schema) string {
	if len(schema.Type) > 0 {
		return strings.Join(schema.Type, "|")
	}
	return "object"
}
