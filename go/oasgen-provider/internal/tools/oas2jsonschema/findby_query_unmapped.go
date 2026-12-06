package oas2jsonschema

import (
	"fmt"
	"strings"
)

// warnFindByQueryParametersUnmapped names each query parameter a findby verb declares that nothing supplies
// explicitly (issue 1090).
//
// A findby query parameter used to be filled from a spec or status field of the same name. It no longer is:
// a filter whose value the vendor can change on the target excludes the target, findby reports not-found,
// and the create path makes a duplicate. The generator cannot tell a safe filter from an unsafe one, so the
// author must now say so with an inQuery fieldMapping. The break is SILENT for a consumer -- the request
// goes out without the filter, nothing errors -- which is why the generator, the one place that sees the
// declaration before any request exists, says it.
//
// WHAT COUNTS AS EXPLICIT, and so is not reported, follows what the controller itself reconciles against
// (RequestConfiguration.FindByQueryNotFilled is the withheld set minus whatever is already in the
// assembled query):
//
//   - an inQuery fieldMapping on THIS verb (a conditional resolver included: the author declared the
//     destination, and the guard is theirs);
//   - a static queries entry on THIS verb, which is applied before auto-population by a path the change
//     did not touch;
//   - a configurationFields entry for the parameter, which feeds the same query map.
//
// And, separately, a parameter named in excludedSpecFields: there is no spec field of that name, so
// nothing was ever auto-filled from it and nothing changed.
//
// One warning per parameter, so each is named. Per VERB, as the sibling checks are: a mapping on another
// verb does nothing for this one.
func (g *OASSchemaGenerator) warnFindByQueryParametersUnmapped() []error {
	excluded := make(map[string]bool, len(g.resourceConfig.ExcludedSpecFields))
	for _, f := range g.resourceConfig.ExcludedSpecFields {
		excluded[f] = true
	}

	var out []error
	for verbIndex, verb := range g.resourceConfig.Verbs {
		if !strings.EqualFold(verb.Action, ActionFindBy) {
			continue
		}
		doc := g.docFor(verb.Action)
		if doc == nil {
			continue
		}
		path, ok := doc.FindPath(verb.Path)
		if !ok {
			continue
		}
		op, ok := path.GetOperations()[strings.ToLower(verb.Method)]
		if !ok {
			continue
		}

		supplied := g.valueSourcesDeclaredFor(verb)
		// An escaped binding (inQuery: '["a.b"]') names the parameter a.b; valueSourcesDeclaredFor keys
		// on the raw string, so add the normalised name too (see boundParameterName, #514).
		for _, m := range verb.FieldMapping {
			if m.InQuery != "" {
				supplied[parameterKey(boundParameterName(m.InQuery), "query")] = true
			}
		}

		seen := map[string]bool{}
		for _, param := range op.GetParameters() {
			if param.In != "query" || seen[param.Name] {
				continue
			}
			seen[param.Name] = true
			if supplied[parameterKey(param.Name, "query")] || excluded[param.Name] {
				continue
			}
			out = append(out, WithCodeAt(CodeFindByQueryParameterUnmapped,
				fmt.Sprintf("spec.resource.verbsDescription[%d].fieldMapping", verbIndex),
				fmt.Errorf(
					"findby query parameter %q has no explicit mapping. Before this version it was filled "+
						"from a spec or status field of the same name; it is no longer, so the findby request "+
						"is now sent without it and may match more than it did. If it is a safe filter, add a "+
						"fieldMapping entry with inQuery: %s on the findby verb, sourced from the parameter's "+
						"own field (inCustomResource: spec.%s): an inQuery mapping sourced from a DIFFERENT "+
						"field removes the parameter's own property from the generated spec (a separate "+
						"warning reports that), so a CR that sets it loses the value silently and a strict "+
						"client is refused. Leave it out if the vendor can change that property on the "+
						"resource, because the filter would then exclude it and a duplicate would be created",
					param.Name, param.Name, param.Name)))
		}
	}
	return out
}
