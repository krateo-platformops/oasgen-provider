package oas2jsonschema

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// warnObserveAddressedByCreatePopulatedStatus reports a kind whose every observe route is addressed by a
// status field that only the create's own response populates (issue 1184).
//
// THE DEFECT. The create reaches the vendor, the status write that would record the identifier then fails,
// and the controller reports the create as requested (deliberately: retrying produced 409 storms, issue
// 676), promising "status will be repopulated by the next observe". The observe builds its URL from the
// very field that was never written, so UnresolvedPathError refuses before anything is sent. Nothing
// references the object at the vendor, and nothing reconciles it again.
//
// THE SURFACE IS THE DECLARED get AND findby VERBS, not correlation.observe: correlation.observe takes its
// token from SPEC (fromSpec) and has no field that accepts a status path.
//
// DETECTION SET. Warn only when ALL of these hold:
//
//  1. the kind declares a create verb (otherwise nothing populates status from a create);
//  2. it declares at least one get or findby verb;
//  3. EVERY get/findby verb is status-addressed. One spec-addressed route is a recovery path -- the
//     runtime tries get and falls to findby, so the object stays findable -- and the kind is not orphan-prone;
//  4. a verb is status-addressed when a path parameter of its operation is bound to a create-populated
//     status field. Bound means either an explicit request-direction fieldMapping (inPath) whose
//     inCustomResource is status.<field>, or the same-name auto-fill. EITHER WAY the path parameter counts only
//     when the generated spec has NO property of that name: an explicit mapping is skipped at runtime when
//     its status source is absent, and the parameter then takes the ordinary spec-first fill (builder.go
//     BuildCallConfig), exactly as the auto-fill does, so a spec property can supply it and we cannot show
//     the status value is ever needed;
//  5. create-populated means the root of the field is in statusFieldsFor (identifiers plus
//     additionalStatusFields) -- the same source the status schema is built from.
//
// WHAT IS DELIBERATELY EXCLUDED, because it cannot be shown orphan-prone:
//
//   - a QUERY parameter of a get (an inQuery mapping from status). A query is a filter and a vendor may
//     return the object anyway, so absence of the value does not imply unrecoverable. For a findby, an
//     explicit inQuery from status does make that findby NOT a recovery path (it can only be sent once
//     status is written), which can only keep this warning firing, never widen what counts as a status
//     path parameter;
//   - a path parameter whose spec property exists (spec can supply it), whether it is auto-filled or
//     explicitly mapped from status;
//   - an entry carrying a resolver or a jq transform: its value is not statically a status read;
//   - dispatch kinds: no create response populates their status.
//
// Non-fatal by decision: the definition works until a status write fails, and a refusal would break kinds
// that reconcile today.
func (g *OASSchemaGenerator) warnObserveAddressedByCreatePopulatedStatus(specSchemaJSON []byte) []error {
	rc := g.resourceConfig
	if rc == nil {
		return nil
	}
	statusFields, err := statusFieldsFor(rc)
	if err != nil || len(statusFields) == 0 {
		return nil // a reserved identifier is refused by Generate; nothing is populated
	}
	populated := make(map[string]bool, len(statusFields))
	for _, f := range statusFields {
		populated[strings.SplitN(f, ".", 2)[0]] = true
	}
	exact := make(map[string]bool, len(statusFields))
	for _, f := range statusFields {
		exact[f] = true
	}

	hasCreate := false
	for _, v := range rc.Verbs {
		if strings.EqualFold(v.Action, ActionCreate) {
			hasCreate = true
		}
	}
	if !hasCreate {
		return nil
	}

	specProps := map[string]bool{}
	if len(specSchemaJSON) > 0 {
		var parsed struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		// An unreadable schema yields no spec properties, which would make this MORE talkative. For a
		// check whose stated priority is not to warn on working definitions, fail silent instead.
		if json.Unmarshal(specSchemaJSON, &parsed) != nil {
			return nil
		}
		for k := range parsed.Properties {
			specProps[k] = true
		}
	}

	// NO verb index is kept on a route (issue 1256). The verdict below is about the SET of observe
	// routes -- it is reached only when every one of them qualifies -- so there is no member of the set
	// that carries the finding more than its siblings, and the one the loop happened to see first is not
	// a fact about the kind. Keeping an index here is what let an arbitrary one reach the warning's path.
	type route struct {
		by     string // the status-bound parameter, for the message
		status bool
	}
	var routes []route
	for _, v := range rc.Verbs {
		isGet := strings.EqualFold(v.Action, ActionGet)
		isFind := strings.EqualFold(v.Action, ActionFindBy)
		if !isGet && !isFind {
			continue
		}
		r := route{}

		// The binding walk is shared with issue 1183 (addressBindings); this detector keeps only the
		// bindings whose value is a create-populated status field, and names the first.
		for _, b := range g.addressBindings(v) {
			if r.by != "" {
				break
			}
			// ONE predicate for both branches: the value the binding reads, if it is a create-populated
			// status field, and then the spec-exists exclusion applied to the bound PATH parameter whichever
			// way it was bound. An explicit inPath mapping is skipped at runtime when its source is absent
			// (builder.go BuildCallConfig), after which the parameter takes the ordinary spec-first fill.
			field, fromStatus := "", false
			if b.Auto {
				field, fromStatus = b.Param, exact[b.Param]
			} else if src, ok := strings.CutPrefix(b.Source, "status."); ok && !b.Unknown && populated[strings.SplitN(src, ".", 2)[0]] {
				field, fromStatus = src, true
			}
			if !fromStatus || (b.In == "path" && specProps[b.Param]) {
				continue
			}
			r.by = "status." + field
			r.status = true
		}
		routes = append(routes, r)
	}
	if len(routes) == 0 {
		return nil
	}
	for _, r := range routes {
		if !r.status {
			return nil // a spec-addressed route is the recovery path
		}
	}

	// A DETERMINISTIC pick of the status field the message names, not routes[0] (issue 1256). This
	// message prints no index at all, so it looked unaffected by the anchor defect; it is not. Every
	// route is status-addressed by the time we are here, and routes[0] is "whichever the loop saw
	// first", so on a kind whose two observe routes are addressed by DIFFERENT status fields the named
	// field followed the declaration order. MEASURED: swapping two gets moved the message between
	// (status.id) and (status.ref) with the finding unchanged. Sorting by the value the message prints
	// makes it a fact about the kind.
	sort.Slice(routes, func(i, j int) bool { return routes[i].by < routes[j].by })
	r := routes[0]
	// The ARRAY, with no index (issue 1256): the subject of the sentence is every observe route of the
	// kind, so the anchor names the set. An index named one member, chosen by iteration order, which moved
	// when the author reordered verbsDescription -- or, worse, when they added the findby this very
	// warning tells them to add -- while the finding was unchanged.
	return []error{WithCodeAt(CodeObserveAddressedByCreatePopulatedStatus,
		"spec.resource.verbsDescription", fmt.Errorf(
			"every observe route of this kind (%d get/findby verb(s)) is addressed by a status field that only "+
				"the create's response populates (%s). If the create reaches the vendor and the status write "+
				"then fails, the controller reports the create as requested and relies on the next observe to "+
				"repopulate status, but that observe cannot build its request without the field, so the object "+
				"is orphaned at the vendor and nothing reconciles it again. A replacement identifier must be a "+
				"field the update does not change and that uniquely addresses the object, supplied from spec "+
				"(a findby addressed by spec fields is a recovery path). "+
				"On a kind that is already deployed this is not an edit: adding a key to identifiers is "+
				"refused at admission because identifiers are immutable, so it requires a "+
				"delete-and-recreate migration of the kind. A per-verb match set that makes this "+
				"reachable without touching identifiers is tracked in issue 1201. "+
				"That recovery holds only if the "+
				"findby key identifies the object UNIQUELY at the vendor: check that it does, because if the "+
				"vendor permits two objects with the same key the findby may match a different object and "+
				"adopt it instead of recovering yours. If the vendor offers no such field, "+
				"this kind cannot be made recoverable by configuration",
			len(routes), r.by))}
}
