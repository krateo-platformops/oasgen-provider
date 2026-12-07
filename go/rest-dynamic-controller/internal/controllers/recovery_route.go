package restResources

import (
	"regexp"
	"strings"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pathparsing"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var pathTemplateParam = regexp.MustCompile(`\{([^{}/]+)\}`)

// hasRecoveryRoute reports whether the next observe could address the external object WITHOUT a
// create-populated status field -- i.e. whether "status will be repopulated" is true for this kind after a
// create whose status write was lost (issue 1203).
//
// It is the controller-side counterpart of the generator's issue 1184 detector
// (oas2jsonschema.warnObserveAddressedByCreatePopulatedStatus), NEGATED. The two live in separate Go modules,
// so the rule is restated here from data the controller already holds (the verbs' paths and fieldMappings,
// identifiers and additionalStatusFields) rather than shared. Keep the two in step.
//
// A kind HAS a route when ANY get/findby verb is not status-addressed. A verb is status-addressed when one
// of its bindings reads a create-populated status field:
//
//   - an explicit inPath mapping (or inQuery, on a findby only) whose inCustomResource is status.<field>
//     with <field>'s root declared as an identifier or additional status field, no resolver, no jq;
//   - a path-template parameter no inPath mapping names, whose name is itself a declared status field
//     (the same-name auto-fill).
//
// A PATH parameter whose name the CR's spec carries is excluded: spec can supply it, so status is not
// needed. This reads the CR's spec rather than the generated schema's properties (which the controller does
// not hold); at runtime the question is whether the value is there, so a present spec value is the truer
// test.
//
// A SCOPE PARAMETER IS NOT A ROUTE. `/{scopeId}/pushes/{pushId}` with scopeId from spec and pushId from
// status is still status-addressed: this looks for ANY status-bound binding in the verb, and a spec-sourced
// sibling does not cancel it.
//
// Delegated observe (observeApiRef) and a dispatch verb are routes: neither builds its request from a
// create-populated status field.
func hasRecoveryRoute(res getter.Resource, mg *unstructured.Unstructured) bool {
	if res.ObserveApiRef != nil {
		return true
	}
	roots := map[string]bool{}
	exact := map[string]bool{}
	for _, f := range append(append([]string(nil), res.Identifiers...), res.AdditionalStatusFields...) {
		exact[f] = true
		roots[strings.SplitN(f, ".", 2)[0]] = true
	}
	spec, _, _ := unstructured.NestedMap(mg.Object, "spec")

	for _, v := range res.VerbsDescription {
		if strings.EqualFold(v.Action, "dispatch") {
			return true
		}
		isFind := strings.EqualFold(v.Action, "findby")
		if !isFind && !strings.EqualFold(v.Action, "get") {
			continue
		}
		if !verbAddressedByStatus(v, isFind, roots, exact, spec) {
			return true
		}
	}
	return false
}

func verbAddressedByStatus(v getter.VerbsDescription, isFind bool, roots, exact map[string]bool, spec map[string]interface{}) bool {
	type mapping struct {
		inPath, inQuery, src string
		unknown              bool
	}
	var ms []mapping
	for _, m := range v.RequestFieldMapping {
		ms = append(ms, mapping{m.InPath, m.InQuery, m.InCustomResource, false})
	}
	for _, m := range v.FieldMapping {
		unknown := m.Resolver != nil || (m.ValueMapping != nil && strings.EqualFold(m.ValueMapping.Type, "jq"))
		ms = append(ms, mapping{m.InPath, m.InQuery, m.InCustomResource, unknown})
	}
	specHas := func(name string) bool { _, ok := spec[name]; return ok }

	mapped := map[string]bool{}
	for _, m := range ms {
		var param string
		path := false
		switch {
		case m.inPath != "":
			param, path = boundName(m.inPath), true
			mapped[param] = true
		case m.inQuery != "" && isFind:
			param = boundName(m.inQuery)
		default:
			continue
		}
		src, ok := strings.CutPrefix(m.src, "status.")
		if !ok || m.unknown || !roots[strings.SplitN(src, ".", 2)[0]] {
			continue
		}
		if path && specHas(param) {
			continue
		}
		return true
	}
	for _, mt := range pathTemplateParam.FindAllStringSubmatch(v.Path, -1) {
		p := mt[1]
		if mapped[p] || !exact[p] || specHas(p) {
			continue
		}
		return true
	}
	return false
}

func boundName(s string) string {
	segs, err := pathparsing.ParsePath(s)
	if err != nil || len(segs) != 1 {
		return s
	}
	return segs[0]
}
