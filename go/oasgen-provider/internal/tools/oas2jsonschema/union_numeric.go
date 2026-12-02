package oas2jsonschema

// collapseNumericUnion turns an untyped oneOf/anyOf whose members are ALL bare `integer` / `number` into
// the single type they mean, `number` (or `integer` when every member is one), and drops the union
// (issue 563).
//
// WHY HERE AND NOT IN crdgen. crdgen treats integer|number as a divergent union and degrades it to an
// any-value with a warning -- which would make the field accept a string and report, falsely, that
// something was lost. Every integer is a number, so the union is not divergent: `number` admits exactly
// the same values and a string is still refused.
//
// "Bare" is enforced: a member with a bound, an enum, a multipleOf, a format or a default is a
// constraint the collapse would silently discard, so such a union is left for crdgen to handle (and
// warn about).
func collapseNumericUnion(s *Schema) {
	if len(s.OneOf) > 0 && len(s.AnyOf) > 0 {
		return
	}
	members := s.OneOf
	if len(members) == 0 {
		members = s.AnyOf
	}
	if len(members) == 0 {
		return
	}
	allInteger := true
	for _, m := range members {
		if m == nil || len(m.Type) != 1 || (m.Type[0] != "integer" && m.Type[0] != "number") ||
			len(m.Enum) > 0 || m.Minimum != nil || m.Maximum != nil || m.ExclusiveMinimum || m.ExclusiveMaximum ||
			m.MultipleOf != nil || m.Format != "" || m.Default != nil || m.Nullable {
			return
		}
		if m.Type[0] == "number" {
			allInteger = false
		}
	}
	s.Type = []string{"number"}
	if allInteger {
		s.Type = []string{"integer"}
	}
	s.OneOf, s.AnyOf = nil, nil
}
