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
//     jq transform, a TOP-LEVEL spec field F -- explicitly (inPath, or inQuery on a findby) or by the
//     same-name path-parameter auto-fill when the generated spec has a property F -- and F is in the
//     update's changed set;
//  7. the changed set is the top-level properties of the update's request body, with an inBody mapping
//     replacing the body property it names by the spec field it reads (a resolver or jq entry reads
//     nothing we can name, so it contributes none), MINUS every spec field the update verb is itself
//     addressed by (its own path parameters bound to F).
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
//   - a NESTED source (spec.a.b): whether an edit to a.b is an edit the update body carries is not shown;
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

	// specField resolves a binding to the top-level spec field it reads, or "" when it reads none we can
	// name: not a spec source, a resolver or jq entry, a nested path, or a field the spec does not have.
	specField := func(b observeBinding) string {
		if b.Auto {
			if specProps[b.Param] {
				return b.Param
			}
			return ""
		}
		f, ok := strings.CutPrefix(b.Source, "spec.")
		if !ok || b.Unknown || f == "" || strings.ContainsAny(f, ".[") || !specProps[f] {
			return ""
		}
		return f
	}

	// The update's own address is excluded from the changed set (item 7).
	ownAddress := map[string]bool{}
	for _, b := range g.addressBindings(update) {
		if f := specField(b); f != "" {
			ownAddress[f] = true
		}
	}

	changed := map[string]bool{}
	for name := range bodyPropertyNames(body) {
		changed[name] = true
	}
	for _, m := range update.FieldMapping {
		if m.InBody == "" {
			continue
		}
		delete(changed, boundParameterName(m.InBody))
		if f, ok := strings.CutPrefix(m.InCustomResource, "spec."); ok && m.ResolverType == "" &&
			m.ValueMappingType != "jq" && f != "" && !strings.ContainsAny(f, ".[") {
			changed[f] = true
		}
	}
	for f := range ownAddress {
		delete(changed, f)
	}
	if len(changed) == 0 {
		return nil
	}

	type route struct {
		index int
		field string
		via   string
	}
	var routes []route
	for i, v := range rc.Verbs {
		if !strings.EqualFold(v.Action, ActionGet) && !strings.EqualFold(v.Action, ActionFindBy) {
			continue
		}
		r := route{index: i}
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

	r := routes[0]
	// The ARRAY, with no index (issue 1256): the verdict is about every observe route of the kind. The
	// message body still names ONE route as a worked example of the binding, and that example's index
	// does move when verbsDescription is reordered -- removing it would reword the body, which is a
	// separate decision from the anchor and is not made here.
	return []error{WithCodeAt(CodeObserveAddressedByUpdatedField,
		"spec.resource.verbsDescription", fmt.Errorf(
			"every observe route of this kind (%d get/findby verb(s)) addresses the object by a field the update "+
				"verb also changes (%s, bound through the %s of verbsDescription[%d]). Editing that field changes "+
				"what the observe looks for, so the observe finds nothing and the controller takes the create "+
				"path instead of the update: the update is unreachable for exactly the edit it exists to serve, "+
				"and a duplicate may be created at the vendor. Address the object by a field the update does not "+
				"change (a vendor-assigned identifier held in status, for example), or leave that field out of "+
				"the update body; if the vendor cannot change the field after creation, this does not apply "+
				"and the field may be left as it is",
			len(routes), strings.Join(names, ", "), r.via, r.index))}
}

// bodyPropertyNames returns the top-level property names of a request body schema, following allOf (the
// generated spec flattens it the same way).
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
