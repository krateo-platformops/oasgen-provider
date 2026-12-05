package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/krateo-platformops/plumbing/crdgen"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
)

// extValidations is the CEL rule list key. It is spelled out here, not imported, because the walk below
// is over generic JSON and the render package has no business depending on the allowlist's constant.
const extValidations = "x-kubernetes-validations"

// generateCRD is crdgen.GenerateWithWarnings with PER-RULE pre-validation of the CEL the OAS document
// declared (issue 847).
//
// WHY THIS EXISTS. One x-kubernetes-validations rule the apiserver refuses -- it does not compile, or
// its static cost is over budget -- makes the apiserver reject the WHOLE CRD, so every Kind a
// RestDefinition generates stops being served. A typo in a vendor document must not do that. crdgen runs
// the apiserver's own validation (ValidateCustomResourceDefinition plus a compile at the target version)
// before it emits, so it already REFUSES such a CRD -- but it refuses the whole generation, with no way
// to say "all but this rule". This function turns that all-or-nothing refusal into a per-rule one.
//
// WHY THROUGH crdgen RATHER THAN THE CEL COMPILER DIRECTLY. Whether a rule compiles and fits the budget
// is not a property of the rule: `self` is typed by the schema the rule sits in, and the cost estimator
// multiplies by the bounds of every ENCLOSING array and map. Validating a rule against a schema
// rebuilt on the side would price it against the wrong ancestors (an unbounded array alone cannot trip
// the estimator, but it multiplies every rule at or below it). The only place the real context exists is
// the CRD crdgen builds, so that is where each rule is checked, by the same code the apiserver runs.
//
// THE ALGORITHM. The first attempt is the whole document as written; if it generates, nothing else
// happens (the common case costs nothing extra, and a document with no rules never reaches this code's
// rewriting at all). If it is refused and rules were declared:
//
//  1. Generate with every rule removed. If THAT is refused, the cause is not a rule, and the error is
//     returned as is: the baseline separates "a rule is bad" from "the document is bad".
//  2. Add the rules back one at a time, in document order, each time generating the CRD with the rules
//     accepted so far plus the candidate. A refusal means the candidate does not fit THIS CRD -- it is
//     dropped and warned about; an acceptance keeps it.
//
// Adding rules to an accepted set, rather than testing each alone, is what makes the result sound
// against the one limit that is not per rule: the apiserver also caps the TOTAL estimated cost of a
// CRD. Each rule can be within its own budget and the set still not be, and only an accumulating check
// sees it.
//
// WHAT IT DOES NOT DO. It does not repair a rule, and it does not look at rules crdgen itself emits
// (those are crdgen's to keep valid). A rule the apiserver accepts at generation time but a cluster
// older than crdgen's MinKubernetesVersion floor would refuse is outside what this can know.
func generateCRD(opts crdgen.Options) ([]byte, []string, []error, error) {
	res, warnings, err := crdgen.GenerateWithWarnings(opts)
	if err == nil {
		return res, warnings, nil, nil
	}

	docs, ok := parseCELDocs(&opts)
	if !ok || docs.ruleCount() == 0 {
		return nil, nil, nil, err
	}

	// The baseline: the same inputs with no rule at all.
	docs.keep(nil)
	if !docs.apply(&opts) {
		return nil, nil, nil, err
	}
	res, warnings, berr := crdgen.GenerateWithWarnings(opts)
	if berr != nil {
		// Not caused by a rule. Report THIS error, not the first one: the first mixes the cause with noise
		// from rules that would not have mattered.
		return nil, nil, nil, berr
	}

	accepted := map[*celRule]bool{}
	var dropped []error
	for _, r := range docs.rules {
		accepted[r] = true
		docs.keep(accepted)
		if !docs.apply(&opts) {
			return nil, nil, nil, err
		}
		cres, cwarnings, cerr := crdgen.GenerateWithWarnings(opts)
		if cerr != nil {
			delete(accepted, r)
			dropped = append(dropped, r.droppedWarning(cerr))
			continue
		}
		res, warnings = cres, cwarnings
	}
	return res, warnings, dropped, nil
}

// celRule is one entry of one x-kubernetes-validations list, located in a parsed schema document.
type celRule struct {
	site  *celSite
	index int // position in the list AS DECLARED, which is what a warning must name
	raw   any
	text  string
}

// celSite is one schema node carrying a rule list. rules are in declaration order.
type celSite struct {
	node  map[string]any
	path  string
	rules []*celRule
}

// celDocs are the parsed schemas of one crdgen call, mutable so a variant can be rendered by keeping a
// subset of their rules.
type celDocs struct {
	spec, status map[string]any
	sites        []*celSite
	rules        []*celRule
}

func (d *celDocs) ruleCount() int { return len(d.rules) }

// parseCELDocs parses the spec and status schemas and locates every rule. ok is false when a schema
// cannot be parsed, in which case the caller keeps crdgen's own error.
func parseCELDocs(opts *crdgen.Options) (*celDocs, bool) {
	d := &celDocs{}
	var ok bool
	if d.spec, ok = d.parse(opts.SpecSchema, "spec"); !ok {
		return nil, false
	}
	if d.status, ok = d.parse(opts.StatusSchema, "status"); !ok {
		return nil, false
	}
	return d, true
}

func (d *celDocs) parse(raw []byte, root string) (map[string]any, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // a rule's neighbours (maximum, default) must round-trip without float rounding
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, false
	}
	d.walk(m, root)
	return m, true
}

// walk locates rule lists. It follows only the places a SCHEMA can appear -- never a property's own
// name -- so a property literally called "x-kubernetes-validations" is not mistaken for a rule list.
// The path notation is validatePatterns', so a warning reads the same wherever it came from.
func (d *celDocs) walk(node map[string]any, path string) {
	if list, ok := node[extValidations].([]any); ok && len(list) > 0 {
		site := &celSite{node: node, path: path}
		for i, raw := range list {
			text := ""
			if m, ok := raw.(map[string]any); ok {
				text, _ = m["rule"].(string)
			}
			r := &celRule{site: site, index: i, raw: raw, text: text}
			site.rules = append(site.rules, r)
			d.rules = append(d.rules, r)
		}
		d.sites = append(d.sites, site)
	}
	if props, ok := node["properties"].(map[string]any); ok {
		names := make([]string, 0, len(props))
		for n := range props {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if child, ok := props[n].(map[string]any); ok {
				d.walk(child, path+"."+n)
			}
		}
	}
	if child, ok := node["items"].(map[string]any); ok {
		d.walk(child, path+"[]")
	}
	if child, ok := node["additionalProperties"].(map[string]any); ok {
		d.walk(child, path+".additionalProperties")
	}
	for _, kw := range []string{"allOf", "oneOf", "anyOf"} {
		if list, ok := node[kw].([]any); ok {
			for i, e := range list {
				if child, ok := e.(map[string]any); ok {
					d.walk(child, fmt.Sprintf("%s.%s[%d]", path, kw, i))
				}
			}
		}
	}
	if child, ok := node["not"].(map[string]any); ok {
		d.walk(child, path+".not")
	}
}

// keep rewrites every rule list to hold exactly the rules in kept (nil keeps none), in declared order.
// An emptied list is removed rather than left as `[]`, so the baseline is byte-for-byte the schema a
// document with no rules would have produced.
func (d *celDocs) keep(kept map[*celRule]bool) {
	for _, s := range d.sites {
		var list []any
		for _, r := range s.rules {
			if kept[r] {
				list = append(list, r.raw)
			}
		}
		if len(list) == 0 {
			delete(s.node, extValidations)
		} else {
			s.node[extValidations] = list
		}
	}
}

// apply writes the current state of the parsed schemas back into opts. It reports false if marshalling
// fails, which cannot happen for a tree that was just decoded from JSON but is not assumed.
func (d *celDocs) apply(opts *crdgen.Options) bool {
	for _, p := range []struct {
		tree map[string]any
		dst  *[]byte
	}{{d.spec, &opts.SpecSchema}, {d.status, &opts.StatusSchema}} {
		if p.tree == nil {
			continue
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false) // `>` and `&` are ordinary in CEL; keep the document readable
		if err := enc.Encode(p.tree); err != nil {
			return false
		}
		*p.dst = buf.Bytes()
	}
	return true
}

// droppedWarning is the warning for a rule the CRD could not accept. It names the schema path and the
// index the rule has in the DOCUMENT, and quotes the rule so the author does not have to count.
//
// The embedded error is crdgen's, verbatim, because it is the apiserver's own wording (compile error
// with a caret, or the cost figure against the budget) and anything reworded here would be a guess. Its
// own `x-kubernetes-validations[N]` counts only the rules accepted so far, which is why the index is
// stated separately.
func (r *celRule) droppedWarning(cause error) error {
	return oas2jsonschema.WithCodeAt(oas2jsonschema.CodeCELRuleDropped, r.site.path,
		fmt.Errorf("the generated CRD: %s[%d] at %s was dropped and is not in the CRD, because the apiserver would refuse "+
			"the whole CRD with it (rule %q). The index is the rule's position in the document; the "+
			"apiserver's message below counts only the rules kept so far: %w",
			extValidations, r.index, r.site.path, r.text, cause))
}
