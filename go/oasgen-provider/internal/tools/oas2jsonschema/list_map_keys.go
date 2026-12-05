package oas2jsonschema

import (
	"github.com/pb33f/libopenapi/orderedmap"
	"gopkg.in/yaml.v3"
)

// The Kubernetes extensions this generator passes through from an OAS document into the generated CRD:
// the two list-semantics keys (#650) and x-kubernetes-validations (issue 847).
//
// The list keys are what lets rest-dynamic-controller compare an array of OBJECTS by KEY rather than by
// position. A vendor that stores such an array as a set returns it in an arbitrary order -- measured
// on Keycloak, where the same declared list comes back differently on a client than on a scope -- and
// a positional comparison then reports drift that no update can retire.
const (
	ExtListType    = "x-kubernetes-list-type"
	ExtListMapKeys = "x-kubernetes-list-map-keys"

	// ExtValidations is the CEL rule list. It is the one allowlisted key whose VALUE the apiserver can
	// refuse for reasons no shape check sees: a rule that does not compile, or whose static cost exceeds
	// the budget, makes the apiserver reject the WHOLE CRD. This file only normalises the SHAPE; whether a
	// rule compiles and fits the budget depends on where it sits in the finished CRD, so that is decided
	// by the render stage (render.generateCRD), which drops each failing rule and warns.
	ExtValidations = "x-kubernetes-validations"
)

// extensionRejection records a declared extension value this file refused to carry into the CRD, so the
// spec builder can report it with a schema path (issue 847). Returning nil from normalisation alone was
// silent, which is exactly how a declared CEL rule would have vanished without a trace.
type extensionRejection struct {
	Key    string
	Index  int // position in the declared list; -1 when the whole value was refused
	Reason string
}

// allowedExtensions returns the allowlisted extensions from a libopenapi schema, decoded, or nil when
// the document declares none of them. The second result lists what was refused out of
// x-kubernetes-validations; the two list keys are not reported (a separate decision).
//
// Returning nil rather than an empty map matters: `schemaToMap` guards on `len(schema.Extensions) > 0`,
// and the reflection guard in schema_reflection.go compares field-by-field, so an empty non-nil map
// would be a shape change on every schema in every document for no reason.
//
// TYPES ARE NORMALISED, not passed through as whatever YAML decoded to. `x-kubernetes-list-type` must
// reach the CRD as a string and `x-kubernetes-list-map-keys` as an array of strings, because that is
// what apiextensions validates against. A document declaring `x-kubernetes-list-map-keys: name` (a
// bare scalar rather than a sequence) is a plausible authoring mistake, and emitting it unchanged
// would make the apiserver refuse the WHOLE CRD -- so a scalar is lifted into a single-element list,
// and anything that is neither a string nor a list of strings is dropped.
func allowedExtensions(ext *orderedmap.Map[string, *yaml.Node]) (map[string]interface{}, []extensionRejection) {
	if ext == nil {
		return nil, nil
	}
	var out map[string]interface{}
	var rejected []extensionRejection
	for _, key := range []string{ExtListType, ExtListMapKeys, ExtValidations} {
		n := ext.GetOrZero(key)
		if n == nil {
			continue
		}
		value, rs := normaliseExtension(key, decodeYAMLNode(n))
		rejected = append(rejected, rs...)
		if value == nil {
			continue
		}
		if out == nil {
			out = map[string]interface{}{}
		}
		out[key] = value
	}
	return out, rejected
}

// normaliseExtension IS THE ALLOWLIST. One gate, not two.
//
// An earlier version of this file had a `passThroughExtensions` set AND a type switch, and only the
// switch was load-bearing: the set narrowed which keys were looked up, but an unknown key reaching the
// switch fell through to a nil value and was dropped anyway. So removing the set changed nothing, the
// allowlist test could not tell the two apart, and a reader would reasonably have believed the set was
// the protection. Two mechanisms where one is decorative is worse than one, because it is the
// decorative one a future edit removes.
//
// `default` is therefore explicit and returns nil. Adding a key here is a deliberate act with a
// consumer-visible consequence: `schemaToMap` copies every entry of `Schema.Extensions` verbatim into
// the emitted schema, so anything that gets past this function lands in every affected consumer's
// generated CRD -- and at least one of them fingerprints theirs and treats an unattributable diff as a
// spoiled instrument. The emit side cannot filter, because by then the provenance is gone.
//
// `x-nullable` is deliberately NOT allowed through: the adapter already consumes it into
// `Schema.Nullable`, and it has no business reaching the CRD as an extension.
func normaliseExtension(key string, decoded interface{}) (interface{}, []extensionRejection) {
	switch key {
	case ExtListType:
		// A string, and only the values apiextensions accepts. An unrecognised list type would make
		// the apiserver refuse the whole CRD, taking down every kind in it rather than this field.
		s, ok := decoded.(string)
		if !ok {
			return nil, nil
		}
		switch s {
		case "atomic", "set", "map":
			return s, nil
		}
		return nil, nil
	case ExtListMapKeys:
		if l := normaliseStringList(decoded); l != nil {
			return l, nil
		}
		return nil, nil
	case ExtValidations:
		return normaliseValidations(decoded)
	default:
		return nil, nil
	}
}

// validationStringFields are the optional string members of an x-kubernetes-validations entry.
var validationStringFields = []string{"message", "messageExpression", "reason", "fieldPath"}

// normaliseValidations lifts a decoded x-kubernetes-validations value into the exact shape crdgen
// unmarshals -- a list of objects with a string `rule`, optional string `message`, `messageExpression`,
// `reason` and `fieldPath`, and an optional bool `optionalOldSelf` -- and reports each entry it refuses.
//
// WHY ENTRY BY ENTRY. crdgen unmarshals the schema into typed Go structs, so one entry whose `message` is
// a number would fail the whole generation, not that rule. Refusing per entry keeps a single mistyped
// rule from costing the others.
//
// An entry is refused whole, never half-applied: carrying a rule with a member silently removed (say
// `fieldPath`, which changes WHERE the failure is reported) is a different rule from the one written.
// Unknown members of an entry are not carried: this is an allowlist.
//
// This checks SHAPE only. Whether `rule` compiles, and whether its cost fits the apiserver's budget, is
// not decidable here -- both depend on the schema the rule sits in -- and is decided by the render stage.
func normaliseValidations(decoded interface{}) (interface{}, []extensionRejection) {
	list, ok := decoded.([]interface{})
	if !ok {
		return nil, []extensionRejection{{Key: ExtValidations, Index: -1,
			Reason: "the value must be a list of objects, each with a string `rule`"}}
	}
	out := make([]interface{}, 0, len(list))
	var rejected []extensionRejection
	for i, e := range list {
		entry, reason := normaliseValidationEntry(e)
		if reason != "" {
			rejected = append(rejected, extensionRejection{Key: ExtValidations, Index: i, Reason: reason})
			continue
		}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil, rejected
	}
	return out, rejected
}

func normaliseValidationEntry(e interface{}) (map[string]interface{}, string) {
	m, ok := e.(map[string]interface{})
	if !ok {
		return nil, "the entry must be an object with a string `rule`"
	}
	rule, ok := m["rule"].(string)
	if !ok || rule == "" {
		return nil, "`rule` is required and must be a non-empty string"
	}
	out := map[string]interface{}{"rule": rule}
	for _, f := range validationStringFields {
		v, present := m[f]
		if !present {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return nil, "`" + f + "` must be a string"
		}
		if s != "" {
			out[f] = s
		}
	}
	if v, present := m["optionalOldSelf"]; present {
		b, ok := v.(bool)
		if !ok {
			return nil, "`optionalOldSelf` must be a boolean"
		}
		out["optionalOldSelf"] = b
	}
	return out, ""
}

// normaliseStringList accepts a string or a list of strings and returns []interface{} of strings.
// Anything else returns nil, which the caller treats as "not declared".
//
// []interface{} rather than []string because this value is JSON-marshalled straight into the CRD, and
// a []string would marshal identically while making the reflection guard's deep-compare see a
// different type from what a round-trip produces.
func normaliseStringList(v interface{}) []interface{} {
	switch t := v.(type) {
	case string:
		// A bare scalar where a sequence was meant. Lifting it is strictly better than dropping it:
		// the author's intent is unambiguous and the alternative is a CRD the apiserver refuses.
		if t == "" {
			return nil
		}
		return []interface{}{t}
	case []interface{}:
		if len(t) == 0 {
			return nil
		}
		out := make([]interface{}, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok || s == "" {
				return nil // one bad element invalidates the whole declaration
			}
			out = append(out, s)
		}
		return out
	}
	return nil
}
