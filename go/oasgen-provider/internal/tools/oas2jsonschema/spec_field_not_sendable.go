package oas2jsonschema

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// warnSpecFieldNotSendableByUpdate names each top-level spec field the update operation has no destination
// for (issue 1213). The spec is derived from the CREATE body, the update request from the UPDATE body, and
// when the update schema omits a top-level object the create schema declares, the CR serves that object and
// the controller never sends it: rest-dynamic-controller's processFields assembles the body gated on the
// update operation's own top-level allowlist and has no else, so such a field is never assembled and the
// update-body prune (which owns only keys NESTED under an assembled one) never sees it. Nothing at runtime
// said so before the condition this is the render-time half of (RequestBodyAddressable).
//
// WHAT HAS A DESTINATION, and so is never reported. A spec field is addressable by the update when any of
// these holds, which is the set processFields consults plus the explicit routes:
//
//   - it names a top-level property of the update request body (allOf followed, as the generated spec does);
//   - it names a parameter of the update operation, of ANY location: a path parameter is filled from spec
//     by name and is legitimately not in the body, which is the commonest reason a field is absent from it;
//   - a request-direction fieldMapping on the update verb reads it (spec.<field>[...]).
//
// WHAT IS NOT REPORTED EITHER, because it is not desired state the update was meant to carry: a field that
// is an identifier, a parameter of another verb (a get or delete path parameter lives on the CR to address
// the object, not to be updated), or read by another verb's fieldMapping; and configurationRef, which is
// plumbing. A false positive in a warning about unreachable desired state teaches the reader to ignore the
// real one.
//
// A top-level field the update schema DOES declare is not reported even when a leaf inside it is dropped:
// that is the prune's, and its report already names the leaf by path.
//
// DETECTION SET. Silent unless the kind declares a create verb (otherwise the spec IS the update body and
// nothing can be missing from it), declares exactly ONE update verb (with two we cannot say which the
// runtime runs), declares no dispatch verb (it makes no update decision), and the update contributes a
// request body that names at least one property (a bodyless update has no allowlist to fall outside of).
//
// Non-fatal by decision: the definition works for every field except the ones named.
func (g *OASSchemaGenerator) warnSpecFieldNotSendableByUpdate(specSchemaJSON []byte) []error {
	rc := g.resourceConfig
	if rc == nil || len(specSchemaJSON) == 0 {
		return nil
	}

	hasCreate, updates, updateIndex := false, 0, -1
	for i, v := range rc.Verbs {
		switch {
		case strings.EqualFold(v.Action, ActionDispatch):
			return nil
		case strings.EqualFold(v.Action, ActionCreate):
			hasCreate = true
		case strings.EqualFold(v.Action, ActionUpdate):
			updates++
			updateIndex = i
		}
	}
	if !hasCreate || updates != 1 {
		return nil
	}
	update := rc.Verbs[updateIndex]

	body, err := g.requestBodySchemaFor(ActionUpdate)
	if err != nil || body == nil {
		return nil
	}
	bodyNames := bodyPropertyNames(body)
	if len(bodyNames) == 0 {
		return nil
	}

	var parsed struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(specSchemaJSON, &parsed) != nil {
		return nil // fail silent: an unreadable schema must not make this more talkative
	}

	covered := map[string]bool{"configurationRef": true}
	for n := range bodyNames {
		covered[n] = true
	}
	if op := g.operationFor(update.Action, update.Path, update.Method); op != nil {
		for _, p := range op.GetParameters() {
			covered[p.Name] = true
		}
	}
	for f := range mappingSpecRoots(update) {
		covered[f] = true
	}

	elsewhere := map[string]bool{}
	for _, id := range rc.Identifiers {
		elsewhere[id] = true
	}
	for i, v := range rc.Verbs {
		if i == updateIndex {
			continue
		}
		if op := g.operationFor(v.Action, v.Path, v.Method); op != nil {
			for _, p := range op.GetParameters() {
				elsewhere[p.Name] = true
			}
		}
		for f := range mappingSpecRoots(v) {
			elsewhere[f] = true
		}
	}

	inspected := 0
	var missing []string
	for name := range parsed.Properties {
		if name == "configurationRef" {
			continue
		}
		inspected++
		// OBJECTS ONLY: a top-level object with children is composite state the CR owns; a create-only
		// scalar is a create-time instruction and "never sent again" is correct for it.
		if !isObjectWithChildren(parsed.Properties[name]) {
			continue
		}
		if !covered[name] && !elsewhere[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)

	path := fmt.Sprintf("spec.resource.verbsDescription[%d]", updateIndex)
	declared := make([]string, 0, len(bodyNames))
	for n := range bodyNames {
		declared = append(declared, n)
	}
	sort.Strings(declared)
	quoted := make([]string, 0, len(missing))
	for _, name := range missing {
		quoted = append(quoted, fmt.Sprintf("%q", name))
	}
	noun, verb := "field", "has"
	if len(missing) > 1 {
		noun, verb = "fields", "have"
	}
	// ONE warning per update verb, naming every field, as the runtime condition does: a kind with several
	// create-only fields would otherwise carry one near-identical warning each.
	return []error{WithCodeAt(CodeSpecFieldNotSendableByUpdate, path, fmt.Errorf(
		"spec %s %s %s no destination in the update operation (%s %s): not in the update request body, "+
			"which declares only [%s], not a parameter of the update, and no fieldMapping on the update "+
			"reads %s. %s will be served on the CR and never sent by an update, so a value written there "+
			"after creation can never be reached (%d of %d top-level spec fields have no destination). "+
			"Declare the field in the update request body, give it an inBody fieldMapping, or exclude it "+
			"with excludedSpecFields if the vendor does not accept it on update",
		noun, strings.Join(quoted, ", "), verb, strings.ToUpper(update.Method), update.Path,
		strings.Join(declared, ", "), map[bool]string{true: "them", false: "it"}[len(missing) > 1],
		map[bool]string{true: "They", false: "It"}[len(missing) > 1], len(missing), inspected))}
}

// isObjectWithChildren reports whether a generated spec property is an object that declares properties.
//
// THIS TEST IS A STATEMENT ABOUT THE DEFINITION: the generated property is `type: object` with properties.
// The runtime half tests the CR's VALUE instead (a non-empty map) and differs on purpose: a CR that leaves the
// object empty gets this warning and no condition, because the kind has the defect and that instance
// withholds nothing. Do not make one side match the other.
//
// ARRAYS ARE OUT OF SCOPE, INCLUDING AN ARRAY OF OBJECTS: the same hazard exists in principle, but no
// measured instance of it exists in any corpus, so widening needs its own evidence and its own controls.
func isObjectWithChildren(raw json.RawMessage) bool {
	var p struct {
		Type       any                        `json:"type"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(raw, &p) != nil || len(p.Properties) == 0 {
		return false
	}
	t, ok := p.Type.(string)
	return ok && t == "object"
}

// mappingSpecRoots returns the top-level spec fields a verb's request-direction fieldMappings read.
func mappingSpecRoots(v Verb) map[string]bool {
	roots := map[string]bool{}
	for _, m := range v.FieldMapping {
		if m.InPath == "" && m.InQuery == "" && m.InBody == "" {
			continue
		}
		rest, ok := strings.CutPrefix(m.InCustomResource, "spec.")
		if !ok {
			continue
		}
		if i := strings.IndexAny(rest, ".["); i >= 0 {
			rest = rest[:i]
		}
		if rest != "" {
			roots[rest] = true
		}
	}
	return roots
}
