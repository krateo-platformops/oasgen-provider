package oas2jsonschema

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// warnObserveAddressedWithoutRecoveryRoute reports a kind whose every observe route is addressed by a spec
// field that an update body also carries, and that has no findby addressed by a different key (issue 1192).
// The sibling of the issue 1183 detector, covering the shape 1183 deliberately excludes.
//
// THE DEFECT. Issue 1183 excludes the update's OWN address (PUT /x/{name} with name in the body), because a
// rename and a working full replace are statically identical. That exclusion is correct and stays. What is
// decidable is the other half: if the address field ever changes -- by a rename, a typo, a drifted template
// -- the observe misses, the create path runs, and nothing in the cluster references the original object any
// more, because no route leads back to it. The warning is therefore about the ABSENCE OF A RECOVERY ROUTE and
// is true whether or not the vendor's body field renames anything. It does not try to detect renames.
//
// DETECTION SET. Warn only when ALL of these hold:
//
//  1. the kind declares a create verb, at least one update verb, and at least one get/findby verb; observation
//     is not delegated (observeApiRef) and the kind declares no dispatch verb (the reasons are 1183's items 1,
//     3 and 4);
//
//  2. EVERY get/findby verb is BROKEN BY THE EDIT: one of its addressBindings reads, without a resolver or
//     jq transform, a spec field that some update body CARRIES (item 3) -- explicitly, or by the same-name
//     path-parameter auto-fill when the generated spec has that property, as a FULL spec path with nesting
//     included (issue 1261, see specFieldPath). A route that reads no carried field still finds the object
//     after that field changes, so it IS the recovery route and the kind stays silent. That covers the
//     shape the rdc-sample example uses (findby on name, every later verb binds {id} from status), and a
//     route whose only spec-resolving bindings are scope segments no update can change;
//
//     ISSUE 1286, AND WHY NOT THE FIX THAT ISSUE PROPOSED. This used to ask whether the route was addressed
//     by ANY spec field, keeping the carried test apart in `hit`. A get on
//     /{organization}/{project}/.../{id} whose {id} comes from status.id was then treated as spec-addressed
//     on the strength of {organization} alone -- a parameter carrying no identity, that no rename can
//     change -- so the status exemption this item documents did not hold for any kind whose path has a
//     scope segment that also exists as a spec property. A consumer fleet measured NINE such kinds, each
//     going from 1 warning to 0 when the scope parameters were rebound to a status source. The issue
//     proposed separating identity bindings from scope bindings; its own text calls that a guess at intent,
//     and a detector this talkative should not ship one. The sibling detector already asks the right
//     question instead: issue 1183's item 5 is "every get/findby is BROKEN BY THE EDIT", testing each
//     binding against its changed set, which is why it was never exposed to this. Two detectors deciding
//     one question two different ways is the defect one level up, so a GET now asks 1183's question.
//     A FINDBY does not: issue 1219 already decided that an uncarried findby key is a recovery route only
//     with positive evidence of identity, and asking 1183's question there would bypass that clause and
//     make every uncarried key a recovery route. The alignment is therefore partial by measurement, not by
//     preference -- see the note at the test in the body;
//
//  3. some update verb's own request body carries one of those address fields. The carried set is the
//     body's properties AT EVERY DEPTH as dotted paths (issue 1261: a wrapped body carries
//     volumeAttachment.volumeId at depth 2, and a depth-1 walk sees only the wrapper), with an inBody
//     mapping replacing the body property it names by the spec field it reads;
//
//  4. there is NO findby that is a recovery route. A findby is one only when BOTH hold (issue 1219): it is
//     addressed by a DIFFERENT key that no update body carries (below), AND it can recognise the object in
//     its response by a declared identifier no update body carries (findByRecognisesOnStableIdentity).
//     The second clause is the positive evidence: the first alone is an absence of carriage, which a pure
//     sort-order parameter satisfies. A findby key is a spec
//     field read by ANY binding of that findby, path or query, under one predicate: a path parameter bound
//     to a spec field addresses the object as much as a query parameter does. We cannot tell a path
//     parameter that merely narrows a collection (a shared scope such as an org) from a key, so a scope
//     parameter no update carries also counts, which errs toward silence. A findby whose key an update can change is
//     not a recovery route: it breaks on the same edit.
//
// Silent when the issue 1183 detector fires: that shape is already reported, once.
//
// DELIBERATE LEANINGS TOWARD SILENCE, because a false positive here costs an author's attention:
//
//   - a findby whose key is read through a resolver or jq transform counts as a possible recovery route
//     (we cannot name the key, so we cannot say it is carried);
//   - a findby addressed only by identifiers matching, with no spec binding, fails item 2 and so stays
//     silent.
//
// A false-positive rate is ACCEPTED: a definition whose address field genuinely never changes will warn.
// That is the cost of not needing vendor semantics; the message names the remedy so it is actionable.
//
// Non-fatal by decision: the definition works until the address field changes.
func (g *OASSchemaGenerator) warnObserveAddressedWithoutRecoveryRoute(specSchemaJSON []byte) []error {
	rc := g.resourceConfig
	if rc == nil || rc.ObserveDelegated || len(specSchemaJSON) == 0 {
		return nil
	}

	hasCreate := false
	var updates []Verb
	for _, v := range rc.Verbs {
		switch {
		case strings.EqualFold(v.Action, ActionDispatch):
			return nil
		case strings.EqualFold(v.Action, ActionCreate):
			hasCreate = true
		case strings.EqualFold(v.Action, ActionUpdate):
			updates = append(updates, v)
		}
	}
	if !hasCreate || len(updates) == 0 {
		return nil
	}

	var parsed struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(specSchemaJSON, &parsed) != nil {
		return nil // fail silent: an unreadable schema must not make this more talkative
	}
	specProps := map[string]bool{}
	for k := range parsed.Properties {
		specProps[k] = true
	}

	// The FULL spec path the binding reads, nested included (issue 1261); see specFieldPath.
	specField := func(b observeBinding) string { return specFieldPath(b, specProps) }

	// What the updates' own bodies carry, across every update verb.
	carried := map[string]bool{}
	for _, u := range updates {
		for name := range g.updateBodyFields(u) {
			carried[name] = true
		}
	}
	if len(carried) == 0 {
		return nil
	}

	// routeCount only: the first route's index is deliberately NOT kept (issue 1256). The verdict is
	// about every observe route of the kind, so no single route anchors it.
	routeCount := 0
	hit := map[string]bool{} // address fields an update body carries
	for _, v := range rc.Verbs {
		isFind := strings.EqualFold(v.Action, ActionFindBy)
		if !isFind && !strings.EqualFold(v.Action, ActionGet) {
			continue
		}
		bindings := g.addressBindings(v)
		addressedBySpec := false
		readsCarried := false
		for _, b := range bindings {
			if f := specField(b); f != "" {
				addressedBySpec = true
				if carried[f] {
					readsCarried = true
					hit[f] = true
				}
			}
		}
		if !addressedBySpec {
			return nil // a route not addressed by spec at all is the recovery route
		}
		if !readsCarried && !isFind {
			// ISSUE 1286. A get whose spec-resolving bindings are all UNCARRIED -- the scope segments of
			// /{organization}/{project}/.../{id}, with {id} from status.id -- still finds the object after
			// the carried field changes, exactly as a status-addressed get does. Before this, one such
			// segment existing as a spec property was enough to deny the route its documented exemption.
			//
			// NOT applied to a findby, which issue 1219 already answers and answers differently: a findby on
			// an uncarried key is a recovery route ONLY with positive evidence that it can recognise the
			// object (findByRecognisesOnStableIdentity below). Returning here for a findby made every
			// uncarried key an automatic recovery route and silently dropped five arms of
			// TestRecoveryRouteNeedsPositiveEvidenceOfIdentity -- an ordering-only findby among them, which
			// is the precise shape 1219 exists to refuse. Measured, not foreseen.
			return nil
		}
		if isFind {
			for _, b := range bindings {
				if b.Unknown {
					return nil // a key we cannot name: possibly a recovery route
				}
			}
			// POSITIVE evidence of identity (issue 1219). A findby binding a spec field no update carries is
			// not, by that alone, a route back to the object: a sort order or a filter satisfies it. The
			// route recovers the object only if the findby can RECOGNISE it in the response, which is what
			// its declared identifiers decide, and only if the identifier it recognises it by is a field no
			// update changes. This never asks what a query parameter means.
			uncarriedBinding := false
			for _, b := range bindings {
				if f := specField(b); f != "" && !carried[f] {
					uncarriedBinding = true
				}
			}
			if uncarriedBinding && g.findByRecognisesOnStableIdentity(v, carried) {
				return nil // a findby on a key no update changes, able to recognise the object, is the recovery route
			}
		}
		routeCount++
	}
	if routeCount == 0 || len(hit) == 0 {
		return nil
	}

	// One report per definition: the 1183 shape is already warned about.
	if len(g.warnObserveAddressedByUpdatedField(specSchemaJSON)) > 0 {
		return nil
	}

	var names []string
	for f := range hit {
		names = append(names, "spec."+f)
	}
	sort.Strings(names)

	// The ARRAY, with no index (issue 1256): see the note on the sibling detector in
	// observe_addressed_by_status.go. The remedy this message gives is "add a findby", which renumbers
	// verbsDescription, so an indexed anchor moved exactly when the author acted on the warning.
	return []error{WithCodeAt(CodeObserveAddressedWithoutRecoveryRoute,
		"spec.resource.verbsDescription", fmt.Errorf(
			"every observe route of this kind (%d get/findby verb(s)) addresses the object by a spec field that "+
				"an update body also carries (%s), and no findby is addressed by a different key the update does "+
				"not carry. If that field ever changes -- a rename, a typo, a drifted template -- the observe "+
				"finds nothing, the controller takes the create path, and nothing in the cluster references the "+
				"original object any more: there is no route back to it. This is true whether or not the vendor "+
				"renames anything. Add a findby on a stable key (one the update does not change), and if the "+
				"vendor owns that key, exclude it from spec (excludedSpecFields) and surface it in status "+
				"(additionalStatusFields) so later calls bind it from there. "+
				"On a kind that is already deployed this is not an edit: the findby's key must be declared in "+
				"identifiers, and adding a key to identifiers is refused at admission because identifiers are "+
				"immutable, so it requires a delete-and-recreate migration of the kind. The excludedSpecFields "+
				"and additionalStatusFields edits above are not refused -- it is specifically the identifiers "+
				"key that cannot be added. A per-verb match set that makes this reachable without touching "+
				"identifiers is tracked in issue 1201. "+
				"The findby recovers the object only "+
				"if its key identifies it UNIQUELY at the vendor: if two objects can share the key it may adopt "+
				"a different object instead of recovering yours. If the address field genuinely never changes, "+
				"this does not apply and the definition may be left as it is",
			routeCount, strings.Join(names, ", ")))}
}

// updateBodyFields returns the spec-field paths one update verb's own request body carries: its body
// properties at every depth as dotted paths (issue 1261), with an inBody mapping replacing the property it
// names by the spec field it reads (a resolver or jq entry reads nothing we can name, so it contributes
// none). An update whose operation or body cannot be read carries nothing.
func (g *OASSchemaGenerator) updateBodyFields(v Verb) map[string]bool {
	out := map[string]bool{}
	op := g.operationFor(v.Action, v.Path, v.Method)
	if op == nil {
		return out
	}
	rb := op.GetRequestBody()
	for _, mime := range g.generatorConfig.AcceptedMIMETypes {
		if s, ok := rb.Content[mime]; ok && s != nil {
			for path := range bodyPropertyPaths(s) {
				out[path] = true
			}
			break
		}
	}
	for _, m := range v.FieldMapping {
		if m.InBody == "" {
			continue
		}
		delete(out, boundParameterName(m.InBody))
		if f, ok := strings.CutPrefix(m.InCustomResource, "spec."); ok && m.ResolverType == "" &&
			m.ValueMappingType != "jq" && f != "" && !strings.Contains(f, "[") {
			out[f] = true
		}
	}
	return out
}

// findByRecognisesOnStableIdentity reports whether a findby can recognise the object in its response by an
// identifier no update body carries (issue 1219). It reuses matchability(), the one place that decides whether
// the declared identifiers can match the findby response, and adds only the carriage question:
//
//	AND  every identifier must match, so it needs matchability CanMatch with NO identifier carried
//	OR   one matching identifier suffices, so it needs one identifier that is present in the response
//	     (not Missing) and not carried
//
// Anything short of a positive answer is false: no identifiers, an unreadable response and an ambiguous
// envelope are all Indeterminate, and a recovery route is not credited on evidence we could not read. The
// policy is the findby's own; the verdict is matchability()'s, which reads the first findby's response.
func (g *OASSchemaGenerator) findByRecognisesOnStableIdentity(v Verb, carried map[string]bool) bool {
	mr := g.matchability()
	if mr.Verdict != MatchabilityCanMatch {
		return false
	}
	missing := map[string]bool{}
	for _, m := range mr.Missing {
		missing[m] = true
	}
	stable, all := 0, true
	for _, id := range g.resourceConfig.Identifiers {
		top := id
		if i := strings.IndexAny(id, ".["); i >= 0 {
			top = id[:i]
		}
		if carried[top] {
			all = false
			continue
		}
		if !missing[id] {
			stable++
		}
	}
	if strings.EqualFold(v.IdentifiersMatchPolicy, "AND") {
		return all && stable == len(g.resourceConfig.Identifiers)
	}
	return stable > 0
}
