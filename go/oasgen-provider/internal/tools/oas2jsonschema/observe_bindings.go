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

// specFieldPath resolves ONE binding to the FULL spec path it reads ("name", "volumeAttachment.volumeId"),
// or "" when it reads none we can name: not a spec source, a resolver or jq entry, an indexed path, or a
// path whose first segment the generated spec does not have. The shared answer to "which spec field does
// this verb address the object BY" for the two detectors that ask it (issues 1183 and 1192).
//
// FULL PATH, and the two resolutions it is not were each measured against the kind that motivated issue
// 1261 -- PUT /servers/{server_id}/os-volume_attachments/{volume_id}, inCustomResource
// spec.volumeAttachment.volumeId, a body carrying volumeAttachment.volumeId at depth 2:
//
//   - TOP-LEVEL ONLY is what both detectors used to do, through a strings.ContainsAny(f, ".[") in their
//     own copy of this resolver. It returns "" for that binding, so the kind was excluded before any
//     other condition was reached. The exclusion was justified by "whether an edit to a.b is an edit the
//     update body carries is not shown" -- true while the body side recorded depth-1 names only, and NOT
//     true now that bodyPropertyPaths records paths. MEASURED, with the wrapper held constant and only
//     the address moved to the top level: silent nested, warns top-level. The justification is
//     discharged, so the exclusion goes rather than staying on a reason that stopped holding.
//   - FIRST SEGMENT is what the status sibling does (observe_addressed_by_status.go splits to
//     SplitN(src, ".", 2)[0]). That is right for ITS question, which is set membership: is the bound
//     value one of the top-level status fields only create populates? It is wrong for this one, which is
//     field IDENTITY. Resolved to its first segment the binding above reads "volumeAttachment", which the
//     body also carries, so every kind that wraps its body and changes ANY leaf inside the wrapper would
//     match -- and a leaf that is not the address does not relocate the address. Both sides have the
//     structure; discarding it buys nothing and costs false positives on the commonest body shape there
//     is. Neither helper is wrong in place: each is wrong for the other's question.
//
// The FIRST SEGMENT is still what is tested for membership against the generated spec's properties,
// because specProps is parsed from the spec schema's top level only; the whole path is what is returned.
// An indexed path ([) stays excluded: whether an edit to one element is an edit the body carries is a
// separate question that nothing here answers.
func specFieldPath(b observeBinding, specProps map[string]bool) string {
	if b.Auto {
		if specProps[b.Param] {
			return b.Param
		}
		return ""
	}
	f, ok := strings.CutPrefix(b.Source, "spec.")
	if !ok || b.Unknown || f == "" || strings.Contains(f, "[") {
		return ""
	}
	if !specProps[strings.SplitN(f, ".", 2)[0]] {
		return ""
	}
	return f
}
