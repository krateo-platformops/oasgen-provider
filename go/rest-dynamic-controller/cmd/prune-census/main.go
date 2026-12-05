// Command prune-census reports, per update operation of an OpenAPI document, the nested request-body
// paths the update prune (issue 960) removes: the paths the CREATE schema declares and the UPDATE schema
// does not.
//
// It does not reason about schemas. It asks the real code: it builds the real restclient.BodyShape for
// the create and the update operation, assembles a body holding every path the create shape lists, runs
// the real (*BodyShape).Prune of the update shape over it, and reports whatever is missing from the
// result. Every allOf merge, oneOf/anyOf union, free-form and required rule is therefore the one the
// controller applies, and the answer follows those rules if they change.
//
// WHICH operation is "the update" is not guessed when a RestDefinition is given (--restdefinition): the
// kind's own `update` verb names the method and path, exactly as the controller resolves it. The controller
// sends a body for POST, PUT and PATCH and prunes it whatever the method (issue 960), so a kind whose update
// verb is a POST is pruned in production and must be inspected here (issue 981). Without a RestDefinition
// the census can only ASSUME PUT/PATCH, says so in its output, and cannot see a POST update.
//
// Every kind lands in exactly one disposition (inspected, skipped-no-update-verb, skipped-no-request-body,
// skipped-no-baseline) and the summary states the denominator: a bare "0" is never printed.
//
// RUNNING ITS OWN TESTS REQUIRES A BUILD TAG, and the obvious invocation does not say so:
//
//	go test ./cmd/prune-census/              ->  "no test files"   verifies NOTHING, exit 0
//	go test -tags unit ./cmd/prune-census/   ->  ok                the actual tests
//
// Both test files here carry `//go:build unit || integration`, so the untagged form compiles no test
// and reports success. A consumer used the untagged form as the instrument control for a fleet census
// and nearly accepted "nothing to run" as "the control passed" -- which would have made every number
// that followed unattributable. The same care this command takes never to print a bare "0" applies to
// its own test run: a pass over zero tests is not a pass.
//
// Running it against a release that predates this tool (cmd/prune-census first shipped in 1.1.0; it does
// not exist at tag 1.0.1): copy THIS main.go into that release's tree and build it there, so the Prune it
// calls is that release's own.
//
// Only OpenAPI 3.x documents are accepted: that is what the controller's own loader builds.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/pb33f/libopenapi"
	v3 "github.com/pb33f/libopenapi/datamodel/high/v3"
	"sigs.k8s.io/yaml"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// Operation is one update operation's result.
type Operation struct {
	// Kind is the RestDefinition resource kind; empty when no RestDefinition was given.
	Kind   string `json:"kind,omitempty"`
	Method string `json:"method,omitempty"`
	Path   string `json:"path,omitempty"`
	// Disposition is the one bucket this kind landed in. Never empty.
	Disposition string `json:"disposition"`
	// Create is the "METHOD path" whose schema was the baseline; empty when none was found.
	Create string `json:"create,omitempty"`
	// Inspected is false when there was nothing to compare, with Skipped saying why. An uninspected
	// operation is NOT an operation with zero prunable paths.
	Inspected bool   `json:"inspected"`
	Skipped   string `json:"skipped,omitempty"`
	// Pruned lists each removed path in dotted form; "[]" marks an array element.
	Pruned []string `json:"pruned"`
	// PrunedSegments is the same list unambiguously, for keys that themselves contain a dot.
	PrunedSegments [][]string `json:"prunedSegments"`
	// Emptied is the prune's own PruneReport.Emptied: parents whose every key was pruned, so they are sent
	// as `{}`, a different request from an absent key.
	Emptied []string `json:"emptied"`
}

// Dispositions: every kind lands in exactly one.
const (
	DispInspected          = "inspected"
	DispNoUpdateVerb       = "skipped-no-update-verb"
	DispNoRequestBody      = "skipped-no-request-body"
	DispNoBaseline         = "skipped-no-baseline"
	MethodSourceDefinition = "restdefinition"
	MethodSourceAssumed    = "assumed-put-patch"
)

// Input shape labels. Every run states which one produced its numbers.
const (
	InputCRD   = "crd-spec-schema"
	InputProxy = "create-body-schema-PROXY"
)

// Report is the whole census.
type Report struct {
	// InputShape says which input produced the numbers: InputCRD is the real answer, InputProxy is
	// narrower than a real CR spec (it lacks parameters merged from every verb) and so UNDERCOUNTS.
	InputShape string `json:"inputShape"`
	// InputSource is the CRD file for InputCRD, empty for the proxy.
	InputSource string      `json:"inputSource,omitempty"`
	Operations  []Operation `json:"operations"`
	// MethodSource says where the update method came from: MethodSourceDefinition is authoritative,
	// MethodSourceAssumed is a PUT/PATCH guess that CANNOT see a POST update.
	MethodSource string `json:"methodSource"`
	// Total is the denominator: every kind (or, without a RestDefinition, every operation considered).
	// Inspected + the Skipped* counts == Total, always.
	Total int `json:"total"`
	// Inspected is how many had both schemas to compare.
	Inspected int `json:"inspected"`
	// WithPrunable is how many of those lose at least one path.
	WithPrunable         int `json:"withPrunable"`
	SkippedNoUpdateVerb  int `json:"skippedNoUpdateVerb"`
	SkippedNoRequestBody int `json:"skippedNoRequestBody"`
	SkippedNoBaseline    int `json:"skippedNoBaseline"`
	Skipped              int `json:"skipped"`
	TotalPaths           int `json:"totalPaths"`
	TotalEmptied         int `json:"totalEmptied"`
}

// assumedUpdateMethods is used ONLY when no RestDefinition is given, and is labelled as an assumption.
var assumedUpdateMethods = []string{"put", "patch"}

// bodyMethods are the methods the controller assembles a request body for (builder.go APICallBuilder).
var bodyMethods = map[string]bool{"post": true, "put": true, "patch": true}

// verbOperation resolves a kind's verb the way APICallBuilder does: the first verb whose action equals
// the given one, case-insensitively. ok is false when the kind declares none.
func verbOperation(r getter.Resource, action string) (method, path string, ok bool) {
	for _, v := range r.VerbsDescription {
		if strings.EqualFold(v.Action, action) {
			return strings.ToLower(v.Method), v.Path, true
		}
	}
	return "", "", false
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("prune-census", flag.ContinueOnError)
	fs.SetOutput(stderr)
	oas := fs.String("oas", "", "path to an OpenAPI 3.x document (required)")
	method := fs.String("method", "", "restrict to one update method (without --restdefinition: put or patch)")
	rdFile := fs.String("restdefinition", "", "path to a RestDefinition (YAML or JSON); spec.resource's update verb names the method and path inspected. Without it the update verb is ASSUMED put/patch and a POST update is not seen")
	kind := fs.String("kind", "", "with --restdefinition: must equal spec.resource.kind, else an error")
	path := fs.String("path", "", "restrict to one path")
	input := fs.String("input", "", "path to the generated CRD (YAML or JSON); its spec schema is the input shape (primary mode)")
	crdVersion := fs.String("crd-version", "", "CRD version to read (default: the storage version)")
	asJSON := fs.Bool("json", false, "print JSON instead of text")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *oas == "" {
		fmt.Fprintln(stderr, "prune-census: --oas is required")
		return 2
	}
	raw, err := os.ReadFile(*oas)
	if err != nil {
		fmt.Fprintf(stderr, "prune-census: %v\n", err)
		return 1
	}
	var crd []byte
	if *input != "" {
		if crd, err = os.ReadFile(*input); err != nil {
			fmt.Fprintf(stderr, "prune-census: %v\n", err)
			return 1
		}
	}
	var rep *Report
	if *rdFile != "" {
		rd, rerr := os.ReadFile(*rdFile)
		if rerr != nil {
			fmt.Fprintf(stderr, "prune-census: %v\n", rerr)
			return 1
		}
		rep, err = CensusDefinition(raw, crd, rd, *crdVersion, *method, *path, *kind)
	} else {
		rep, err = Census(raw, crd, *crdVersion, *method, *path)
	}
	if err != nil {
		fmt.Fprintf(stderr, "prune-census: %v\n", err)
		return 1
	}
	if *input != "" {
		rep.InputSource = *input
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(stderr, "prune-census: %v\n", err)
			return 1
		}
		return 0
	}
	WriteText(stdout, rep)
	return 0
}

// Census runs the census over an OpenAPI 3.x document with NO RestDefinition: the update verb is assumed
// to be PUT or PATCH and the report says so. method and path, when non-empty, restrict it. crd, when
// non-nil, is a generated CRD whose spec schema is the input shape; otherwise the create body schema is
// used as a labelled PROXY.
func Census(raw, crd []byte, crdVersion, method, path string) (*Report, error) {
	rep, cli, inputShape, model, err := setup(raw, crd, crdVersion)
	if err != nil {
		return nil, err
	}
	rep.MethodSource = MethodSourceAssumed
	method = strings.ToLower(method)
	if method != "" && method != "put" && method != "patch" {
		return nil, fmt.Errorf("--method %q is not an assumed update verb (put or patch); to inspect a POST update pass --restdefinition", method)
	}
	if model.Model.Paths == nil || model.Model.Paths.PathItems == nil {
		return rep, nil
	}
	var paths []string
	for p := model.Model.Paths.PathItems.First(); p != nil; p = p.Next() {
		if path == "" || p.Key() == path {
			paths = append(paths, p.Key())
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		item, _ := model.Model.Paths.PathItems.Get(p)
		ops := item.GetOperations()
		for _, m := range assumedUpdateMethods {
			if method != "" && m != method {
				continue
			}
			if _, ok := ops.Get(m); !ok {
				continue
			}
			rep.Operations = append(rep.Operations, inspect(cli, inputShape, "", m, p, "", ""))
		}
	}
	tally(rep)
	return rep, nil
}

// CensusDefinition runs the census with the update method and path taken from the RestDefinition's
// spec.resource `update` verb. The resource lands in exactly one disposition; it is never dropped.
// method and path, when non-empty, restrict which operation is reported (a restricted-out one is not part
// of the denominator, and the restriction is the caller's own). kind, when non-empty, must equal the
// declared spec.resource.kind; a mismatch is an error, never an empty census.
func CensusDefinition(raw, crd, rd []byte, crdVersion, method, path, kind string) (*Report, error) {
	rep, cli, inputShape, _, err := setup(raw, crd, crdVersion)
	if err != nil {
		return nil, err
	}
	rep.MethodSource = MethodSourceDefinition
	r, err := parseDefinition(rd)
	if err != nil {
		return nil, err
	}
	if kind != "" && r.Kind != kind {
		return nil, fmt.Errorf("--kind %q does not match the RestDefinition's spec.resource.kind %q (a RestDefinition declares exactly one resource)", kind, r.Kind)
	}
	method = strings.ToLower(method)
	m, p, ok := verbOperation(r, "update")
	if !ok {
		rep.Operations = append(rep.Operations, Operation{Kind: r.Kind, Disposition: DispNoUpdateVerb,
			Skipped: "kind declares no update verb", Pruned: []string{}, PrunedSegments: [][]string{}, Emptied: []string{}})
	} else if (method == "" || m == method) && (path == "" || p == path) {
		cm, cp, _ := verbOperation(r, "create")
		rep.Operations = append(rep.Operations, inspect(cli, inputShape, r.Kind, m, p, cm, cp))
	}
	tally(rep)
	return rep, nil
}

// parseDefinition decodes a RestDefinition's spec.resource: ONE object, as the API declares it
// (RestDefinitionSpec.Resource, `json:"resource"`). It decodes into getter.Resource, the type the
// rest-dynamic-controller itself reads that object into. The old list shape (spec.resources) is refused
// by name, so the invented shape cannot come back.
func parseDefinition(rd []byte) (getter.Resource, error) {
	var def struct {
		Spec struct {
			Resource  json.RawMessage `json:"resource"`
			Resources json.RawMessage `json:"resources"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(rd, &def); err != nil {
		return getter.Resource{}, fmt.Errorf("parsing RestDefinition: %w", err)
	}
	if len(def.Spec.Resources) > 0 {
		return getter.Resource{}, fmt.Errorf("RestDefinition has spec.resources, which the API does not have: a RestDefinition declares one resource as the object spec.resource")
	}
	if len(def.Spec.Resource) == 0 || string(def.Spec.Resource) == "null" {
		return getter.Resource{}, fmt.Errorf("RestDefinition declares no spec.resource")
	}
	var r getter.Resource
	if err := json.Unmarshal(def.Spec.Resource, &r); err != nil {
		return getter.Resource{}, fmt.Errorf("RestDefinition spec.resource must be a single object: %w", err)
	}
	if r.Kind == "" {
		return getter.Resource{}, fmt.Errorf("RestDefinition spec.resource has no kind")
	}
	return r, nil
}

func setup(raw, crd []byte, crdVersion string) (*Report, *restclient.UnstructuredClient, *restclient.BodyShape, *libopenapi.DocumentModel[v3.Document], error) {
	var inputShape *restclient.BodyShape
	if crd != nil {
		var err error
		if inputShape, err = shapeFromCRD(crd, crdVersion); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	doc, err := libopenapi.NewDocument(raw)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("parsing document: %w", err)
	}
	model, errs := doc.BuildV3Model()
	if model == nil {
		return nil, nil, nil, nil, fmt.Errorf("document is not a buildable OpenAPI 3.x document: %v", errs)
	}
	rep := &Report{Operations: []Operation{}, InputShape: InputProxy}
	if inputShape != nil {
		rep.InputShape = InputCRD
	}
	return rep, &restclient.UnstructuredClient{DocScheme: model}, inputShape, model, nil
}

// tally derives every count from the dispositions, so the denominator cannot disagree with them.
func tally(rep *Report) {
	for _, o := range rep.Operations {
		rep.Total++
		switch o.Disposition {
		case DispInspected:
			rep.Inspected++
			if len(o.Pruned) > 0 || len(o.Emptied) > 0 {
				rep.WithPrunable++
			}
			rep.TotalPaths += len(o.Pruned)
			rep.TotalEmptied += len(o.Emptied)
		case DispNoUpdateVerb:
			rep.SkippedNoUpdateVerb++
		case DispNoRequestBody:
			rep.SkippedNoRequestBody++
		default:
			rep.SkippedNoBaseline++
		}
	}
	rep.Skipped = rep.SkippedNoUpdateVerb + rep.SkippedNoRequestBody + rep.SkippedNoBaseline
}

// shapeFromCRD builds the input shape from a generated CRD's spec schema. It does not interpret the
// schema: the spec schema is placed as the request body of a one-operation OpenAPI document and handed to
// the real BodyShape, so the same merge, union, free-form and required rules apply to it as to the
// update operation's own schema.
func shapeFromCRD(crd []byte, version string) (*restclient.BodyShape, error) {
	var c struct {
		Spec struct {
			Versions []struct {
				Name    string `json:"name"`
				Storage bool   `json:"storage"`
				Schema  struct {
					OpenAPIV3Schema struct {
						Properties map[string]interface{} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(crd, &c); err != nil {
		return nil, fmt.Errorf("parsing CRD: %w", err)
	}
	if len(c.Spec.Versions) == 0 {
		return nil, fmt.Errorf("CRD has no spec.versions")
	}
	pick := -1
	for i, v := range c.Spec.Versions {
		if (version != "" && v.Name == version) || (version == "" && v.Storage) {
			pick = i
			break
		}
	}
	if pick < 0 {
		return nil, fmt.Errorf("CRD has no version %q (or no storage version when none was named)", version)
	}
	specSchema, ok := c.Spec.Versions[pick].Schema.OpenAPIV3Schema.Properties["spec"]
	if !ok {
		return nil, fmt.Errorf("CRD version %q has no spec schema", c.Spec.Versions[pick].Name)
	}
	doc := map[string]interface{}{
		"openapi": "3.0.3",
		"info":    map[string]interface{}{"title": "crd-input", "version": "1"},
		"paths": map[string]interface{}{"/input": map[string]interface{}{"post": map[string]interface{}{
			"requestBody": map[string]interface{}{"content": map[string]interface{}{
				"application/json": map[string]interface{}{"schema": specSchema}}},
			"responses": map[string]interface{}{"200": map[string]interface{}{"description": "ok"}},
		}}},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	d, err := libopenapi.NewDocument(raw)
	if err != nil {
		return nil, fmt.Errorf("wrapping CRD spec schema: %w", err)
	}
	m, errs := d.BuildV3Model()
	if m == nil {
		return nil, fmt.Errorf("wrapping CRD spec schema: %v", errs)
	}
	shape, err := (&restclient.UnstructuredClient{DocScheme: m}).BodyShape("post", "/input")
	if err != nil {
		return nil, err
	}
	if shape == nil {
		return nil, fmt.Errorf("CRD spec schema produced no shape")
	}
	return shape, nil
}

// createCandidates lists where the create schema may live: POST on the same path, else POST on the
// collection path (the update path with a trailing {param} segment dropped).
func createCandidates(path string) []string {
	out := []string{path}
	if i := strings.LastIndex(path, "/"); i > 0 {
		if last := path[i+1:]; strings.HasPrefix(last, "{") && strings.HasSuffix(last, "}") {
			out = append(out, path[:i])
		}
	}
	return out
}

// inspect compares one update operation with its create baseline. createMethod/createPath, when set (a
// RestDefinition's own create verb), are the baseline; otherwise POST on the path or its collection path.
func inspect(cli *restclient.UnstructuredClient, inputShape *restclient.BodyShape, kind, method, path, createMethod, createPath string) Operation {
	op := Operation{Kind: kind, Method: strings.ToUpper(method), Path: path, Pruned: []string{}, PrunedSegments: [][]string{}, Emptied: []string{}}

	// The controller builds a body only for these methods; a GET or DELETE update verb sends none.
	if !bodyMethods[method] {
		op.Disposition = DispNoRequestBody
		op.Skipped = "update verb method " + op.Method + " carries no request body"
		return op
	}
	updShape, err := cli.BodyShape(method, path)
	if err != nil {
		op.Disposition = DispNoBaseline
		op.Skipped = "update schema: " + err.Error()
		return op
	}
	if updShape == nil {
		op.Disposition = DispNoRequestBody
		op.Skipped = "update operation declares no request body"
		return op
	}
	createShape := inputShape
	if inputShape != nil {
		op.Create = "CRD spec schema"
	}
	cands := []string{}
	if createMethod != "" && createPath != "" {
		// An update that IS the create operation has no distinct baseline: comparing it with itself would
		// report a believable zero.
		if createMethod != method || createPath != path {
			cands = append(cands, createMethod+" "+createPath)
		}
	} else {
		for _, cp := range createCandidates(path) {
			if method == "post" && cp == path {
				continue // the same operation again
			}
			cands = append(cands, "post "+cp)
		}
	}
	for _, c := range cands {
		if inputShape != nil {
			break
		}
		mp := strings.SplitN(c, " ", 2)
		s, err := cli.BodyShape(mp[0], mp[1])
		if err != nil || s == nil {
			continue
		}
		createShape, op.Create = s, strings.ToUpper(mp[0])+" "+mp[1]
		break
	}
	if createShape == nil {
		op.Disposition = DispNoBaseline
		op.Skipped = "no distinct create operation with a request body for this path or its collection path"
		return op
	}

	// The body holds every path the CREATE shape lists; the real prune of the UPDATE shape then decides,
	// and its own report supplies the emptied parents.
	body, _ := fillFromShape(createShape).(map[string]interface{})
	if body == nil {
		body = map[string]interface{}{}
	}
	out, report := updShape.PruneWithReport(body)
	op.Disposition = DispInspected
	op.Inspected = true
	op.Emptied = append(op.Emptied, report.Emptied...)
	op.PrunedSegments = missing(body, out, nil)
	sort.Slice(op.PrunedSegments, func(i, j int) bool {
		return strings.Join(op.PrunedSegments[i], "\x00") < strings.Join(op.PrunedSegments[j], "\x00")
	})
	if op.PrunedSegments == nil {
		op.PrunedSegments = [][]string{}
	}
	for _, segs := range op.PrunedSegments {
		op.Pruned = append(op.Pruned, strings.Join(segs, "."))
	}
	return op
}

// fillFromShape assembles a value holding every key the shape lists. It reads the shape's own fields; it
// does not interpret any schema. An open (unenumerated) sub-tree is a leaf, since nothing in it is listed.
func fillFromShape(s *restclient.BodyShape) interface{} {
	if s == nil || s.Open {
		return "x"
	}
	if s.Items != nil {
		return []interface{}{fillFromShape(s.Items)}
	}
	if s.Properties == nil {
		return "x"
	}
	m := make(map[string]interface{}, len(s.Properties))
	for k, child := range s.Properties {
		m[k] = fillFromShape(child)
	}
	return m
}

// missing returns the paths present in in but absent from out.
func missing(in, out interface{}, prefix []string) [][]string {
	var res [][]string
	switch iv := in.(type) {
	case map[string]interface{}:
		ov, _ := out.(map[string]interface{})
		for k, v := range iv {
			p := append(append([]string{}, prefix...), k)
			o, ok := ov[k]
			if !ok {
				res = append(res, p)
				continue
			}
			res = append(res, missing(v, o, p)...)
		}
	case []interface{}:
		ov, _ := out.([]interface{})
		p := append(append([]string{}, prefix...), "[]")
		for i, v := range iv {
			if i >= len(ov) {
				break
			}
			res = append(res, missing(v, ov[i], p)...)
		}
	}
	return res
}

// WriteText prints the stable text form: one header per kind, one path per line beneath it, then the
// denominator. The summary line is printed even when every count is zero, and states what was NOT inspected.
func WriteText(w io.Writer, r *Report) {
	switch r.InputShape {
	case InputCRD:
		fmt.Fprintf(w, "input shape: generated CRD spec schema (%s)\n", r.InputSource)
	default:
		fmt.Fprintln(w, "input shape: create body schema (PROXY -- narrower than a real CR spec, so this UNDERCOUNTS)")
	}
	if r.MethodSource == MethodSourceAssumed {
		fmt.Fprintln(w, "update method: ASSUMED put/patch (no --restdefinition); a kind whose update verb is a POST is NOT seen")
	} else {
		fmt.Fprintln(w, "update method: taken from each kind's update verb in the RestDefinition")
	}
	for _, o := range r.Operations {
		name := strings.TrimSpace(o.Kind + " " + strings.TrimSpace(o.Method+" "+o.Path))
		if o.Disposition != DispInspected {
			fmt.Fprintf(w, "operation %s %s: %s\n", name, o.Disposition, o.Skipped)
			continue
		}
		fmt.Fprintf(w, "operation %s (create: %s) prunable=%d emptied=%d\n", name, o.Create, len(o.Pruned), len(o.Emptied))
		for _, p := range o.Pruned {
			fmt.Fprintf(w, "  %s\n", p)
		}
		for _, p := range o.Emptied {
			fmt.Fprintf(w, "  emptied (sent as {}): %s\n", p)
		}
	}
	fmt.Fprintf(w, "%d of %d operations had prunable paths (%d paths, %d emptied parents); %d inspected of %d total; skipped: %d no update verb, %d no request body, %d no create baseline\n",
		r.WithPrunable, r.Inspected, r.TotalPaths, r.TotalEmptied, r.Inspected, r.Total,
		r.SkippedNoUpdateVerb, r.SkippedNoRequestBody, r.SkippedNoBaseline)
}
