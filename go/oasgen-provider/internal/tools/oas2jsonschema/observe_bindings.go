package oas2jsonschema

import "strings"

// observeBinding is one place a verb's request takes a value FROM the custom resource: the shared fact
// behind issue 1184 (the value is a create-populated status field) and issue 1183 (the value is a spec
// field the update also changes). Both detectors ask "which field does this verb address the object BY",
// so the walk that answers it lives here once; each detector then decides which sources it cares about.
type observeBinding struct {
	// Param is the bound parameter's name: the path parameter for an inPath mapping or an auto-fill, the
	// query parameter for a findby inQuery mapping.
	Param string
	// In is "path" or "query".
	In string
	// Source is the mapping's inCustomResource ("spec.x", "status.y"); empty for an auto-fill.
	Source string
	// Unknown is true when the entry carries a resolver or a jq transform: its value is not statically a
	// read of Source.
	Unknown bool
	// Auto marks a path parameter no mapping binds. The runtime fills it from a same-name spec field, else
	// a same-name status field; which one is the caller's question (it needs the generated spec), so the
	// binding carries only the name.
	Auto bool
}

// addressBindings enumerates the bindings of ONE verb, explicit mappings first in declaration order, then
// the auto-filled path parameters in operation order. The order is part of the contract: issue 1184 names
// the FIRST qualifying binding in its message.
//
// Explicit entries counted: inPath on any verb; inQuery on a findby only (a get's query parameter is a
// filter, not an address). Auto-fill is path parameters only, and only those no inPath mapping names
// (a mapping with a resolver or jq still names it: the author declared the binding).
func (g *OASSchemaGenerator) addressBindings(v Verb) []observeBinding {
	isFind := strings.EqualFold(v.Action, ActionFindBy)
	var out []observeBinding
	mapped := map[string]bool{}
	for _, m := range v.FieldMapping {
		b := observeBinding{
			Source:  m.InCustomResource,
			Unknown: m.ResolverType != "" || m.ValueMappingType == "jq",
		}
		switch {
		case m.InPath != "":
			b.Param, b.In = boundParameterName(m.InPath), "path"
			mapped[b.Param] = true
		case m.InQuery != "" && isFind:
			b.Param, b.In = boundParameterName(m.InQuery), "query"
		default:
			continue
		}
		out = append(out, b)
	}
	if op := g.operationFor(v.Action, v.Path, v.Method); op != nil {
		for _, p := range op.GetParameters() {
			if p.In != "path" || mapped[p.Name] {
				continue
			}
			out = append(out, observeBinding{Param: p.Name, In: "path", Auto: true})
		}
	}
	return out
}
