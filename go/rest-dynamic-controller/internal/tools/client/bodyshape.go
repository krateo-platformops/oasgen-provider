package restclient

import (
	"fmt"
	"sort"
	"strings"

	"github.com/pb33f/libopenapi/datamodel/high/base"
)

// bodyShapeMaxDepth bounds the schema walk so a self-referential $ref cannot loop. Past it the sub-tree is
// OPEN, which means it passes through WHOLE: a pathological schema degrades to the behaviour this package
// had before the prune existed, never to an empty body.
const bodyShapeMaxDepth = 20

// BodyShape is what an operation's request-body schema allows, reduced to what a prune needs (issue 960).
//
// It exists because RequestedBody is a FLAT set of top-level names and its second consumer
// (updateBodyFields, feeding issue 400's unmodelled-key detection) wants exactly that, so the set cannot be
// reshaped. A nested field the CREATE schema has and the UPDATE schema lacks used to be sent on every spec
// edit, because processFields assigns the whole nested value under its top-level key.
//
// THE PRUNE IS SAFE ONLY BECAUSE OF WHAT IT REFUSES TO DELETE:
//
//   - a key the schema lists in `required`, at any depth, even when it is absent from `properties`
//     (issue 410 is the prior art for protecting a required parameter from an over-eager removal)
//   - a key whose property schema declares a `default`: it is in `properties` by construction, so the
//     ordinary rule retains it -- there is no special case, and nothing here pretends otherwise
//   - anything under a FREE-FORM object (`additionalProperties` true or a schema, no `properties`, or a bare
//     `type: object`): the vendor accepts keys the document does not enumerate, and pruning against an
//     unenumerated schema would delete everything
//
// allOf is merged, oneOf/anyOf are UNIONED (a key any branch allows is kept), and $ref is resolved by
// BuildSchema before comparison.
type BodyShape struct {
	// Open means "this sub-tree is not enumerated": it passes through whole.
	Open bool
	// Properties are the keys the schema lists, each with its own shape.
	Properties map[string]*BodyShape
	// Required are keys that are kept even when absent from Properties.
	Required map[string]struct{}
	// Items is the element shape when this is an array.
	Items *BodyShape
}

// BodyShape returns the shape of the given operation's request body, or nil when it declares none.
func (u *UnstructuredClient) BodyShape(httpMethod string, path string) (*BodyShape, error) {
	if u.DocScheme == nil || u.DocScheme.Model.Paths == nil {
		return nil, fmt.Errorf("document scheme or model is nil")
	}
	pathItem, ok := u.DocScheme.Model.Paths.PathItems.Get(path)
	if !ok {
		return nil, fmt.Errorf("path not found: %s", path)
	}
	op, ok := pathItem.GetOperations().Get(strings.ToLower(httpMethod))
	if !ok {
		return nil, fmt.Errorf("operation not found: %s", httpMethod)
	}
	if op.RequestBody == nil || op.RequestBody.Content == nil {
		return nil, nil
	}
	media, _, mErr := resolveRequestBodyMedia(op.RequestBody)
	if mErr != nil {
		return nil, fmt.Errorf("resolving request body media type for %s %s: %w", httpMethod, path, mErr)
	}
	if media == nil {
		return nil, nil
	}
	schema, err := media.Schema.BuildSchema()
	if err != nil {
		return nil, fmt.Errorf("building schema for %s: %w", path, err)
	}
	return buildBodyShape(schema, 0), nil
}

func buildBodyShape(schema *base.Schema, depth int) *BodyShape {
	if schema == nil || depth > bodyShapeMaxDepth {
		return &BodyShape{Open: true}
	}
	populateFromAllOf(schema)

	shape := &BodyShape{Required: map[string]struct{}{}}
	collectRequired(schema, shape.Required, 0)

	if len(schema.Type) > 0 && schema.Type[0] == "array" {
		if schema.Items == nil || schema.Items.N != 0 {
			return &BodyShape{Open: true}
		}
		items, err := schema.Items.A.BuildSchema()
		if err != nil {
			return &BodyShape{Open: true}
		}
		shape.Items = buildBodyShape(items, depth+1)
		return shape
	}

	// A free-form object: additionalProperties true, or a schema (typed map values).
	if ap := schema.AdditionalProperties; ap != nil {
		if ap.IsA() || (ap.IsB() && ap.B) {
			return &BodyShape{Open: true}
		}
	}

	shape.Properties = map[string]*BodyShape{}
	if schema.Properties != nil {
		for prop := schema.Properties.First(); prop != nil; prop = prop.Next() {
			child, err := prop.Value().BuildSchema()
			if err != nil {
				shape.Properties[prop.Key()] = &BodyShape{Open: true}
				continue
			}
			shape.Properties[prop.Key()] = buildBodyShape(child, depth+1)
		}
	}

	// oneOf / anyOf: UNION the branches, so a key any branch allows is kept.
	for _, group := range [][]*base.SchemaProxy{schema.OneOf, schema.AnyOf} {
		for _, proxy := range group {
			branchSchema, err := proxy.BuildSchema()
			if err != nil {
				return &BodyShape{Open: true}
			}
			branch := buildBodyShape(branchSchema, depth+1)
			if branch.Open {
				// A branch that enumerates nothing accepts anything, so the union does too.
				return &BodyShape{Open: true}
			}
			mergeBodyShape(shape, branch)
		}
	}

	// No enumerated properties at all (a bare `type: object`, or no type): nothing to compare against.
	if len(shape.Properties) == 0 {
		return &BodyShape{Open: true}
	}
	return shape
}

// collectRequired gathers `required` from the schema and from every allOf member.
func collectRequired(schema *base.Schema, out map[string]struct{}, depth int) {
	if schema == nil || depth > bodyShapeMaxDepth {
		return
	}
	for _, r := range schema.Required {
		out[r] = struct{}{}
	}
	for _, proxy := range schema.AllOf {
		member, err := proxy.BuildSchema()
		if err != nil {
			continue
		}
		collectRequired(member, out, depth+1)
	}
}

// mergeBodyShape unions src into dst. Open wins, because "the vendor accepts anything here" is the
// conservative answer when two branches disagree.
func mergeBodyShape(dst, src *BodyShape) {
	if dst == nil || src == nil {
		return
	}
	for k := range src.Required {
		dst.Required[k] = struct{}{}
	}
	for k, v := range src.Properties {
		if existing, ok := dst.Properties[k]; ok {
			if existing.Open || v.Open {
				dst.Properties[k] = &BodyShape{Open: true}
				continue
			}
			mergeBodyShape(existing, v)
			continue
		}
		dst.Properties[k] = v
	}
	if dst.Items == nil {
		dst.Items = src.Items
	}
}

// Prune returns a copy of body with every nested key the shape does not allow removed. It never mutates
// its input, because the values in an assembled body ALIAS the custom resource the reconciler holds.
//
// Top-level keys the shape does not list are kept as they are: RequestedBody already decided those, and
// this prune only owns what is NESTED under a top-level key.
func (s *BodyShape) Prune(body map[string]interface{}) map[string]interface{} {
	out, _ := s.PruneWithReport(body)
	return out
}

// PruneReport says what a prune removed, in terms stable enough to fingerprint (issue 972).
//
// Paths are dotted, with every array index NORMALISED to `[]` (`items[].name`, never `items[3].name`) and
// sorted and de-duplicated, so two runs that removed the same logical set report byte-identical lists
// regardless of map iteration order or how many elements an array has. Issue 970 is the reason: a signature
// built from something that progresses (a reported path, an index) resets itself and an edge-triggered
// announcement then fires forever. Values are never recorded.
type PruneReport struct {
	// Removed is every key the prune dropped, by path. A dropped key whose value was an object is listed
	// once at its own path, not once per descendant.
	Removed []string
	// Emptied is every parent that carried at least one key in the body and had ALL of them removed. The
	// prune does not elide such a parent: it is sent as `{}`, which is a different request from an absent
	// key and which a vendor that replaces an object wholesale reads as "clear it".
	Emptied []string
	// Inspected is the DENOMINATOR (issue 972): how many keys the walk examined in the assembled body, at
	// every depth the schema enumerates. A key the prune kept and a key it removed each count once, and a
	// removed object counts as its one key (its descendants are not walked), exactly as Removed lists it.
	// A subtree under a free-form object counts as its one key, because the walk does not enter it. It
	// exists so "0 removed" is never read alone: 0 of 12 inspected and 0 of 0 inspected are different
	// statements, and only the first is a clean result.
	Inspected int
	// Ran is true when a shape was supplied and the walk was attempted, even over an empty body or an Open
	// shape. False means no update prune applies to this call at all (no body, no shape).
	Ran bool
	// Disabled is true when the prune was switched off by spec.resource.pruneUpdateBody=false. The body was
	// sent whole. Set by the builder, not by the walk.
	Disabled bool
}

// IsEmpty reports whether the prune removed nothing.
func (r PruneReport) IsEmpty() bool { return len(r.Removed) == 0 && len(r.Emptied) == 0 }

// ReconcileWith returns the report corrected against the body that was actually assembled (issue 1152).
//
// The prune reports what IT removed, but writers that run after it (explicit field mappings) can put a
// path back. A Removed path is kept only if the assembled body does not carry it; an Emptied parent is kept
// only if the assembled body still carries it as an empty object. Inspected, Ran and Disabled are untouched,
// so the "N of M" denominator is unchanged. Paths use the report's own convention: dotted, array indexes
// normalised to `[]`, where `[]` matches any element (a path is present if ANY element carries it).
func (r PruneReport) ReconcileWith(body map[string]interface{}) PruneReport {
	if r.Disabled || !r.Ran {
		return r
	}
	var removed, emptied []string
	for _, p := range r.Removed {
		if !pathPresent(body, strings.Split(p, "."), false) {
			removed = append(removed, p)
		}
	}
	for _, p := range r.Emptied {
		if pathPresent(body, strings.Split(p, "."), true) {
			emptied = append(emptied, p)
		}
	}
	r.Removed, r.Emptied = removed, emptied
	return r
}

// pathPresent reports whether some node at the path exists in v (and, when wantEmptyObject, is an empty map).
func pathPresent(v interface{}, segs []string, wantEmptyObject bool) bool {
	if len(segs) == 0 {
		if !wantEmptyObject {
			return true
		}
		m, ok := v.(map[string]interface{})
		return ok && len(m) == 0
	}
	seg := segs[0]
	// a segment may carry trailing `[]` marks (`items[]`): descend into the key, then into each element.
	depth := 0
	for strings.HasSuffix(seg, "[]") {
		seg = strings.TrimSuffix(seg, "[]")
		depth++
	}
	m, ok := v.(map[string]interface{})
	if !ok {
		return false
	}
	child, ok := m[seg]
	if !ok {
		return false
	}
	return descend(child, depth, segs[1:], wantEmptyObject)
}

func descend(v interface{}, depth int, rest []string, wantEmptyObject bool) bool {
	if depth == 0 {
		return pathPresent(v, rest, wantEmptyObject)
	}
	arr, ok := v.([]interface{})
	if !ok {
		return false
	}
	for _, el := range arr {
		if descend(el, depth-1, rest, wantEmptyObject) {
			return true
		}
	}
	return false
}

// pruneCollector gathers the report while pruneValue walks. It is the only place paths are recorded, so the
// report cannot disagree with what the walk actually did.
type pruneCollector struct {
	removed   map[string]struct{}
	emptied   map[string]struct{}
	inspected int
}

func (c *pruneCollector) report() PruneReport {
	return PruneReport{Removed: sortedKeys(c.removed), Emptied: sortedKeys(c.emptied), Inspected: c.inspected, Ran: true}
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func joinPath(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

// PruneWithReport is Prune, and also says what it removed (issue 972). It is the SAME walk, not a second
// one: the report is collected where each key is omitted, so it cannot drift from what was pruned. The
// returned body is identical to Prune's.
func (s *BodyShape) PruneWithReport(body map[string]interface{}) (map[string]interface{}, PruneReport) {
	if s == nil {
		return body, PruneReport{}
	}
	if s.Open || body == nil {
		return body, PruneReport{Ran: true}
	}
	c := &pruneCollector{removed: map[string]struct{}{}, emptied: map[string]struct{}{}}
	out := make(map[string]interface{}, len(body))
	for k, v := range body {
		c.inspected++
		if child, ok := s.Properties[k]; ok {
			out[k] = child.pruneValue(v, k, c)
			continue
		}
		out[k] = v
	}
	return out, c.report()
}

func (s *BodyShape) pruneValue(v interface{}, path string, c *pruneCollector) interface{} {
	if s == nil || s.Open {
		return v
	}
	switch val := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(val))
		for k, item := range val {
			c.inspected++
			if child, ok := s.Properties[k]; ok {
				out[k] = child.pruneValue(item, joinPath(path, k), c)
				continue
			}
			if _, req := s.Required[k]; req {
				out[k] = item
				continue
			}
			// absent from this schema and not required -- pruned.
			c.removed[joinPath(path, k)] = struct{}{}
		}
		if len(val) > 0 && len(out) == 0 {
			c.emptied[path] = struct{}{}
		}
		return out
	case []interface{}:
		if s.Items == nil {
			return v
		}
		out := make([]interface{}, len(val))
		for i, item := range val {
			out[i] = s.Items.pruneValue(item, path+"[]", c)
		}
		return out
	default:
		return v
	}
}
