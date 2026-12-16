package oas2jsonschema

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// warnObserveAddressedByUpdatedField reports a kind whose every observe route is addressed by a spec field
// the update verb also changes (issue 1183). The spec mirror of the issue 1184 detector: both ask which
// field the observe addresses the object BY, and share the binding walk (addressBindings).
//
// THE DEFECT. Editing that field changes what the observe looks for. The observe finds nothing, the
// controller takes the create path, and the update verb is unreachable for exactly the edit it exists to
// serve; a duplicate may be created at the vendor.
//
// DETECTION SET. Warn only when ALL of these hold:
//
//  1. the kind declares a create verb. The defect is the create path running; without one the kind is
//     adopt-then-update, where the spec fields are SELECTORS and editing one picks a different object;
//  2. it declares exactly ONE update verb, and that verb contributes a request body (requestBodySchemaFor
//     returns nil for none: a bodyless update changes nothing, so it cannot be unreachable). With two
//     update verbs we cannot say which the runtime would run, so we say nothing;
//  3. it declares at least one get/findby verb and observation is not delegated (observeApiRef: the
//     get/findby verbs are never run);
//  4. it declares NO dispatch verb. A dispatch kind makes no create-versus-update decision (the verb is
//     invoked, and observed through correlation), so "the update is unreachable" is not a statement about
//     it. The exclusion rests on that structure, not on the shipped example declaring only dispatch;
//  5. EVERY get/findby verb is broken by the edit. The runtime tries get and falls to findby, so a route
//     that does not read the changed field still finds the object and the update stays reachable (the
//     mirror of the 1184 "one spec-addressed route is a recovery path" rule);
//  6. a verb is broken by the edit when one of its bindings (addressBindings) reads, WITHOUT a resolver or
//     jq transform, a spec field F -- explicitly (inPath, or inQuery on a findby) or by the same-name
//     path-parameter auto-fill when the generated spec has a property F -- and F is in the update's
//     changed set. F is a FULL spec path, nested included (issue 1261): see specFieldPath;
//  7. the changed set is the properties of the update's request body AT EVERY DEPTH, as dotted paths
//     (issue 1261), with an inBody mapping replacing the body property it names by the spec field it
//     reads (a resolver or jq entry reads nothing we can name, so it contributes none), MINUS every spec
//     field the update verb is itself addressed by (its own path parameters bound to F).
//
// WHAT IS DELIBERATELY EXCLUDED, because it cannot be shown broken:
//
//   - the update's own address. A body that echoes the path parameter (PUT /x/{name} with name in the
//     body) is the commonest shape there is, and it is indistinguishable statically from a rename. The
//     update is addressed by the same field and so is sent to the NEW value, where nothing exists: it
//     cannot serve that edit either, so "the update is unreachable for the edit it serves" is not a
//     statement about it. Without this exclusion every full-replace PUT would warn;
//   - immutable or server-owned body fields. The generator's schema model carries no readOnly marker, so
//     such a field cannot be told apart from a mutable one. The own-address exclusion above is the only
//     structural evidence available that a body field is an echo; a field outside it is treated as a real
//     edit;
//   - a binding carrying a resolver or jq transform: its value is not statically a read of the field
//     (the same reasoning as issue 1184);
//   - a get's query parameter: a filter, not an address (as for issue 1184);
//   - identifier MATCHING on a findby response (identifiers / identifiersMatchPolicy): that compares
//     fields of items, not a request value, and is a separate question.
//
// Non-fatal by decision: the definition works for every edit except the one named.
func (g *OASSchemaGenerator) warnObserveAddressedByUpdatedField(specSchemaJSON []byte) []error {
	rc := g.resourceConfig
	if rc == nil || rc.ObserveDelegated {
		return nil
	}

	hasCreate, updates := false, 0
	var update Verb
	for _, v := range rc.Verbs {
		switch {
		case strings.EqualFold(v.Action, ActionDispatch):
			return nil
		case strings.EqualFold(v.Action, ActionCreate):
			hasCreate = true
		case strings.EqualFold(v.Action, ActionUpdate):
			updates++
			update = v
		}
	}
	if !hasCreate || updates != 1 {
		return nil
	}

	body, err := g.requestBodySchemaFor(ActionUpdate)
	if err != nil || body == nil {
		return nil // no body: it changes nothing, so it cannot be unreachable
	}

	specProps := map[string]bool{}
	if len(specSchemaJSON) == 0 {
		return nil
	}
	var parsed struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(specSchemaJSON, &parsed) != nil {
		return nil // fail silent: an unreadable schema must not make this more talkative
	}
	for k := range parsed.Properties {
		specProps[k] = true
	}

	// specField resolves a binding to the FULL spec path it reads, or "" when it reads none we can name.
	// Shared with the 1192 detector; specFieldPath carries why the path is kept whole (issue 1261).
	specField := func(b observeBinding) string { return specFieldPath(b, specProps) }

	// The update's own address is excluded from the changed set (item 7).
	ownAddress := map[string]bool{}
	for _, b := range g.addressBindings(update) {
		if f := specField(b); f != "" {
			ownAddress[f] = true
		}
	}

	// PATHS, not top-level names (issue 1261). A wrapped body carries volumeAttachment.volumeId at depth
	// 2 and a depth-1 walk reports only the wrapper, so the field an address reads was invisible on this
	// side even once the address side could name it.
	//
	// MEASURED by reverting each half alone against TestANestedAddressCarriedByAWrappedUpdateBodyWarns:
	// with this walk back to depth-1 names the kind goes silent although the address resolves, and with
	// specFieldPath back to top-level-only it goes silent although the body carries the leaf. The two
	// sides are independently load-bearing, so widening either one alone changes nothing -- which is why
	// this issue could not be closed by the address resolver it looked like it was about.
	changed := map[string]bool{}
	for path := range bodyPropertyPaths(body) {
		changed[path] = true
	}
	for _, m := range update.FieldMapping {
		if m.InBody == "" {
			continue
		}
		delete(changed, boundParameterName(m.InBody))
		if f, ok := strings.CutPrefix(m.InCustomResource, "spec."); ok && m.ResolverType == "" &&
			m.ValueMappingType != "jq" && f != "" && !strings.Contains(f, "[") {
			changed[f] = true
		}
	}
	for f := range ownAddress {
		delete(changed, f)
	}
	if len(changed) == 0 {
		return nil
	}

	// A route carries its ACTION, never its position (issue 1256). The position is the index in the
	// author's own list, so a message built from it changed when the author reordered verbsDescription --
	// including when they reordered it by doing what one of these warnings told them to do. The action
	// names the same verb without naming where it sits, and it is the spelling the four anchors that were
	// already order-independent use (required_default_unreachable.go, lookup_validator.go,
	// mapping_source_resolvable.go): verbsDescription[<action>].
	type route struct {
		action string
		field  string
		via    string
	}
	var routes []route
	for _, v := range rc.Verbs {
		if !strings.EqualFold(v.Action, ActionGet) && !strings.EqualFold(v.Action, ActionFindBy) {
			continue
		}
		r := route{action: v.Action}
		for _, b := range g.addressBindings(v) {
			if f := specField(b); f != "" && changed[f] {
				r.field, r.via = f, fmt.Sprintf("%s parameter %q", b.In, b.Param)
				break
			}
		}
		if r.field == "" {
			return nil // a route the edit does not break still finds the object
		}
		routes = append(routes, r)
	}
	if len(routes) == 0 {
		return nil
	}

	fields := map[string]bool{}
	for _, r := range routes {
		fields[r.field] = true
	}
	var names []string
	for f := range fields {
		names = append(names, "spec."+f)
	}
	sort.Strings(names)

	// A DETERMINISTIC pick of the route the message names as its worked example, not routes[0] (issue
	// 1256). By the time we are here every route qualifies, so which one is named is arbitrary, and
	// routes[0] means "whichever the loop saw first". Dropping the index was not enough on its own:
	// MEASURED on a kind with a get and a findby both addressed by spec.name, swapping the two verbs
	// moved the named binding between `path parameter "name"` and `query parameter "name"` while the
	// finding was unchanged. Sorting by the values the message prints makes the example a fact about the
	// kind, the way required_default_unreachable.go sorts its candidates before emitting.
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].action != routes[j].action {
			return routes[i].action < routes[j].action
		}
		return routes[i].via < routes[j].via
	})
	r := routes[0]
	// The ARRAY, with no index (issue 1256): the verdict is about every observe route of the kind, so the
	// anchor names the set rather than one member of it.
	return []error{WithCodeAt(CodeObserveAddressedByUpdatedField,
		"spec.resource.verbsDescription", fmt.Errorf(
			"every observe route of this kind (%d get/findby verb(s)) addresses the object by a field the update "+
				"verb also changes (%s, bound through the %s of verbsDescription[%s]). Editing that field changes "+
				"what the observe looks for, so the observe finds nothing and the controller takes the create "+
				"path instead of the update: the update is unreachable for exactly the edit it exists to serve, "+
				"and a duplicate may be created at the vendor. Address the object by a field the update does not "+
				"change (a vendor-assigned identifier held in status, for example), or leave that field out of "+
				"the update body; if the vendor cannot change the field after creation, this does not apply "+
				"and the field may be left as it is",
			len(routes), strings.Join(names, ", "), r.via, r.action))}
}

// bodyPropertyNames returns the TOP-LEVEL property names of a request body schema, following allOf (the
// generated spec flattens it the same way). Kept for the one question that is genuinely about the top
// level: issue 1213 asks which top-level SPEC fields the update has no destination for, and a spec field
// is top-level by construction there. The address/carriage detectors use bodyPropertyPaths instead.
func bodyPropertyNames(s *Schema) map[string]bool {
	out := map[string]bool{}
	var walk func(s *Schema, depth int)
	walk = func(s *Schema, depth int) {
		if s == nil || depth > 8 {
			return
		}
		for _, p := range s.Properties {
			out[p.Name] = true
		}
		for _, a := range s.AllOf {
			walk(a, depth+1)
		}
	}
	walk(s, 0)
	return out
}

// bodyPropertyPaths returns the DOTTED PATHS of a request body's properties at every depth reachable
// through object properties, following allOf -- "volumeAttachment" and "volumeAttachment.volumeId" both,
// so a full-path address resolved by specFieldPath can be matched against the leaf it actually reads
// rather than against the wrapper that contains it (issue 1261).
//
// allOf keeps the CURRENT prefix because the generated spec flattens it at the same level, while a
// property descends one. The depth cap matches bodyPropertyNames.
//
// Array items are deliberately NOT descended into: specFieldPath excludes an indexed path, so no address
// this is compared against can name a path through an array, and walking one could only add paths nothing
// matches.
func bodyPropertyPaths(s *Schema) map[string]bool {
	out := map[string]bool{}
	var walk func(s *Schema, prefix string, depth int)
	walk = func(s *Schema, prefix string, depth int) {
		if s == nil || depth > 8 {
			return
		}
		for _, p := range s.Properties {
			path := p.Name
			if prefix != "" {
				path = prefix + "." + p.Name
			}
			out[path] = true
			walk(p.Schema, path, depth+1)
		}
		for _, a := range s.AllOf {
			walk(a, prefix, depth+1)
		}
	}
	walk(s, "", 0)
	return out
}
