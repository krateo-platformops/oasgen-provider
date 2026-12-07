package oas2jsonschema

import (
	"encoding/json"
	"fmt"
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
//     inCustomResource is status.<field>, or the same-name auto-fill, which applies only when the generated
//     spec has NO property of that name (the runtime fills from spec first, builder.go BuildCallConfig, so a
//     spec property can supply it and we cannot show the status value is ever needed);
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
//   - a parameter whose spec property exists (spec can supply it);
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

	type route struct {
		index  int
		verb   Verb
		by     string // the status-bound parameter, for the message
		status bool
	}
	var routes []route
	for i, v := range rc.Verbs {
		isGet := strings.EqualFold(v.Action, ActionGet)
		isFind := strings.EqualFold(v.Action, ActionFindBy)
		if !isGet && !isFind {
			continue
		}
		r := route{index: i, verb: v}

		// Explicit request-direction mappings: the parameter name they bind, and where its value comes from.
		mapped := map[string]bool{}
		for _, m := range v.FieldMapping {
			name := ""
			switch {
			case m.InPath != "":
				name = boundParameterName(m.InPath)
			case m.InQuery != "" && isFind:
				name = ""
			default:
				continue
			}
			unknown := m.ResolverType != "" || m.ValueMappingType == "jq"
			src, isStatus := strings.CutPrefix(m.InCustomResource, "status.")
			root := strings.SplitN(src, ".", 2)[0]
			if name != "" {
				mapped[name] = true
			}
			if isStatus && !unknown && populated[root] && r.by == "" {
				r.by = "status." + src
				r.status = true
			}
		}

		if op := g.operationFor(v.Action, v.Path, v.Method); op != nil {
			for _, p := range op.GetParameters() {
				if p.In != "path" || mapped[p.Name] {
					continue
				}
				if exact[p.Name] && !specProps[p.Name] && r.by == "" {
					r.by = "status." + p.Name
					r.status = true
				}
			}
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

	r := routes[0]
	return []error{WithCodeAt(CodeObserveAddressedByCreatePopulatedStatus,
		fmt.Sprintf("spec.resource.verbsDescription[%d]", r.index), fmt.Errorf(
			"every observe route of this kind (%d get/findby verb(s)) is addressed by a status field that only "+
				"the create's response populates (%s). If the create reaches the vendor and the status write "+
				"then fails, the controller reports the create as requested and relies on the next observe to "+
				"repopulate status, but that observe cannot build its request without the field, so the object "+
				"is orphaned at the vendor and nothing reconciles it again. A replacement identifier must be a "+
				"field the update does not change and that uniquely addresses the object, supplied from spec "+
				"(a findby addressed by spec fields is a recovery path). If the vendor offers no such field, "+
				"this kind cannot be made recoverable by configuration",
			len(routes), r.by))}
}
