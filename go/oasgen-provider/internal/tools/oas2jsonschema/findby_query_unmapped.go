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
//
// A SECOND SOURCE (issue 1178): a dispatch verb's correlation.observe. It is verb-like but is NOT a
// declared verb, so a loop over Verbs alone never saw it, yet the runtime builds its call with Action
// FindBy (rest-dynamic-controller dispatch.go) and so withholds the same way. The two other runtime
// callers carrying that action (restResources.go, delete_identifier_recovery.go) resolve the DECLARED
// findby verb's operation and are covered by the first branch. The observe differs in what can supply a
// parameter: its call has no fieldMapping channel (the dispatch verb's fieldMapping belongs to the
// dispatch POST), so only observe.queries, configurationFields and excludedSpecFields count, and the
// warning carries its own path and remedy. Both sources share unmappedQueryParams so the exclusions
// cannot drift apart.
func (g *OASSchemaGenerator) warnFindByQueryParametersUnmapped() []error {
	excluded := make(map[string]bool, len(g.resourceConfig.ExcludedSpecFields))
	for _, f := range g.resourceConfig.ExcludedSpecFields {
		excluded[f] = true
	}

	var out []error
	for verbIndex, verb := range g.resourceConfig.Verbs {
		if strings.EqualFold(verb.Action, ActionFindBy) {
			if op := g.operationFor(verb.Action, verb.Path, verb.Method); op != nil {
				supplied := g.valueSourcesDeclaredFor(verb)
				// An escaped binding (inQuery: '["a.b"]') names the parameter a.b; valueSourcesDeclaredFor keys
				// on the raw string, so add the normalised name too (see boundParameterName, #514).
				for _, m := range verb.FieldMapping {
					if m.InQuery != "" {
						supplied[parameterKey(boundParameterName(m.InQuery), "query")] = true
					}
				}
				path := fmt.Sprintf("spec.resource.verbsDescription[%d].fieldMapping", verbIndex)
				for _, name := range unmappedQueryParams(op, supplied, excluded) {
					out = append(out, WithCodeAt(CodeFindByQueryParameterUnmapped, path, fmt.Errorf(
						"findby query parameter %q has no explicit mapping. Before this version it was filled "+
							"from a spec or status field of the same name; it is no longer, so the findby request "+
							"is now sent without it and may match more than it did. If it is a safe filter, add a "+
							"fieldMapping entry with inQuery: %s on the findby verb, sourced from the parameter's "+
							"own field (inCustomResource: spec.%s): an inQuery mapping sourced from a DIFFERENT "+
							"field removes the parameter's own property from the generated spec (a separate "+
							"warning reports that), so a CR that sets it loses the value silently and a strict "+
							"client is refused. Leave it out if the vendor can change that property on the "+
							"resource, because the filter would then exclude it and a duplicate would be created",
						name, name, name)))
				}
			}
		}

		// The correlation.observe of a dispatch verb (issue 1178).
		if c := verb.Correlation; c != nil && strings.EqualFold(verb.Action, ActionDispatch) {
			op := g.operationFor(verb.Action, c.ObservePath, c.ObserveMethod)
			if op == nil {
				continue
			}
			supplied := map[string]bool{}
			for _, q := range c.ObserveQueries {
				supplied[parameterKey(q.Name, "query")] = true
			}
			for _, f := range g.resourceConfig.ConfigurationFields {
				supplied[parameterKey(f.FromOpenAPI.Name, f.FromOpenAPI.In)] = true
			}
			path := fmt.Sprintf("spec.resource.verbsDescription[%d].correlation.observe.queries", verbIndex)
			for _, name := range unmappedQueryParams(op, supplied, excluded) {
				out = append(out, WithCodeAt(CodeFindByQueryParameterUnmapped, path, fmt.Errorf(
					"correlation.observe query parameter %q has no explicit source. Before this version it was "+
						"filled from a spec or status field of the same name; it is no longer, so the "+
						"correlation read is now sent without it and may match more than it did. The observe "+
						"call has no fieldMapping (the dispatch verb's fieldMapping applies to the dispatch "+
						"request only), so a safe filter can be supplied by a static entry in "+
						"correlation.observe.queries or by a configurationFields entry. Leave it out if the "+
						"vendor can change that property on the resource, because the filter would then "+
						"exclude it and the invocation would be reported absent and dispatched again",
					name)))
			}
		}
	}
	return out
}

// operationFor resolves the OAS operation a call names, or nil when the document, path or method is not
// there (which other checks report; this one has nothing to inspect).
func (g *OASSchemaGenerator) operationFor(action, path, method string) Operation {
	doc := g.docFor(action)
	if doc == nil {
		return nil
	}
	item, ok := doc.FindPath(path)
	if !ok {
		return nil
	}
	op, ok := item.GetOperations()[strings.ToLower(method)]
	if !ok {
		return nil
	}
	return op
}

// unmappedQueryParams is the ONE place the exclusions are applied, for both sources: the operation's query
// parameters, once each in declaration order, minus those a source in `supplied` provides and those named
// in excludedSpecFields.
func unmappedQueryParams(op Operation, supplied, excluded map[string]bool) []string {
	var names []string
	seen := map[string]bool{}
	for _, param := range op.GetParameters() {
		if param.In != "query" || seen[param.Name] {
			continue
		}
		seen[param.Name] = true
		if supplied[parameterKey(param.Name, "query")] || excluded[param.Name] {
			continue
		}
		names = append(names, param.Name)
	}
	return names
}
