package render

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
)

// toDomainFieldMapping converts a RestDefinition verb's field mappings into the library-agnostic
// oas2jsonschema representation used by the generator. It maps every unified FieldMapping entry
// (carrying the value-transform kind) and also translates the deprecated request-only RequestFieldMapping
// entries into equivalent request-direction entries, so the generator sees a single, complete model.
func toDomainFieldMapping(v definitionv1alpha1.VerbsDescription) []oas2jsonschema.FieldMappingEntry {
	if len(v.FieldMapping) == 0 && len(v.RequestFieldMapping) == 0 {
		return nil
	}
	out := make([]oas2jsonschema.FieldMappingEntry, 0, len(v.FieldMapping)+len(v.RequestFieldMapping))
	for _, m := range v.FieldMapping {
		var vmType string
		if m.ValueMapping != nil {
			vmType = m.ValueMapping.Type
		}
		var lookupName, resolverType string
		var resolverHasWhen bool
		if m.Resolver != nil {
			resolverType = m.Resolver.Type
			resolverHasWhen = m.Resolver.When != nil
			if m.Resolver.Type == "dependentLookup" && m.Resolver.DependentLookup != nil {
				lookupName = m.Resolver.DependentLookup.Name
			}
		}
		out = append(out, oas2jsonschema.FieldMappingEntry{
			InPath:             m.InPath,
			InQuery:            m.InQuery,
			InBody:             m.InBody,
			InResponse:         m.InResponse,
			InCustomResource:   m.InCustomResource,
			ValueMappingType:   vmType,
			ResolverLookupName: lookupName,
			ResolverType:       resolverType,
			ResolverHasWhen:    resolverHasWhen,
		})
	}
	// Legacy requestFieldMapping: request-direction only, no value transform.
	for _, m := range v.RequestFieldMapping {
		out = append(out, oas2jsonschema.FieldMappingEntry{
			InPath:           m.InPath,
			InQuery:          m.InQuery,
			InBody:           m.InBody,
			InCustomResource: m.InCustomResource,
		})
	}
	return out
}

// toDomainVerbs shims VerbsDescription into the generator's library-agnostic Verb, decoupling generation
// from the RestDefinition CRD types.
//
// It is the ONLY place a Verb is built from a CR, and that is the point rather than an accident. A field
// present on both types but copied in only some of the sites that construct one is invisible: the code
// compiles, the generator reads a zero value, and the feature is simply absent for whichever path was
// missed -- the shape behind a release that shipped a converter-reached feature while every hand-built
// path skipped it. TestEveryVerbFieldIsCarriedByTheShim asserts by reflection that this function leaves
// no exported field of Verb zero, so adding one to the domain type and forgetting it here fails loudly
// instead of degrading quietly.
// toDomainStaticQueries and toDomainStaticHeaders carry the verb's static injections. Separate
// functions despite identical bodies, because the SOURCE types differ (QueryParam vs HeaderItem) and
// collapsing them would need a type parameter for no gain.
func toDomainStaticQueries(in []definitionv1alpha1.QueryParam) []oas2jsonschema.StaticValue {
	if len(in) == 0 {
		return nil
	}
	out := make([]oas2jsonschema.StaticValue, len(in))
	for i, q := range in {
		out[i] = oas2jsonschema.StaticValue{Name: q.Name, Value: q.Value}
	}
	return out
}

func toDomainStaticHeaders(in []definitionv1alpha1.HeaderItem) []oas2jsonschema.StaticValue {
	if len(in) == 0 {
		return nil
	}
	out := make([]oas2jsonschema.StaticValue, len(in))
	for i, h := range in {
		out[i] = oas2jsonschema.StaticValue{Name: h.Name, Value: h.Value}
	}
	return out
}

func toDomainVerbs(verbs []definitionv1alpha1.VerbsDescription) []oas2jsonschema.Verb {
	out := make([]oas2jsonschema.Verb, len(verbs))
	for i, v := range verbs {
		out[i] = oas2jsonschema.Verb{
			Action:    v.Action,
			Method:    v.Method,
			Path:      v.Path,
			ItemsPath: v.ItemsPath,
			// Only the findby verb's value is ever read -- rest-dynamic-controller copies it onto the
			// client for findby alone -- but converting it for every verb keeps this a faithful copy
			// rather than a filter whose rule has to be kept in step with the consumer's (#444).
			IdentifiersMatchPolicy: v.IdentifiersMatchPolicy,
			// Presence only; see oas2jsonschema.Verb.HasPagination.
			HasPagination:                    v.Pagination != nil,
			PageNumberWithoutEndSignal:       pageNumberWithoutEndSignal(v.Pagination),
			OffsetLimitWithoutStopRule:       offsetLimitWithoutStopRule(v.Pagination),
			ContinuationTokenWithoutMaxPages: continuationTokenWithoutMaxPages(v.Pagination),
			// Copied for EVERY verb, not just create: the extractor merges them per verb, and a filter
			// here would be a second rule to keep in step with the consumer's -- the same reasoning the
			// comment above gives for IdentifiersMatchPolicy.
			SuccessCodes:  v.SuccessCodes,
			StaticQueries: toDomainStaticQueries(v.Queries),
			StaticHeaders: toDomainStaticHeaders(v.Headers),
			FieldMapping:  toDomainFieldMapping(v),
			Correlation:   toDomainCorrelation(v.Correlation),
			Async:         toDomainAsync(v.Async),
		}
	}
	return out
}

// toDomainResourceConfig shims the RestDefinition's resource block into the generator's ResourceConfig.
//
// Extracted for the same reason as toDomainVerbs: it is the only place a ResourceConfig is built from a
// CR, so a field the generator reads and this function does not set is silently zero rather than a
// compile error. TestEveryResourceConfigFieldIsCarriedByTheShim asserts that by reflection.
//
// ObserveDelegated is the field that made the guard worth having. The #444 warning SUPPRESSES itself when
// observation is delegated, because the findby is then declared but never executed -- so a dropped
// assignment here does not lose a feature quietly, it makes the warning fire on resources it was
// specifically taught to stay silent about, which is the exact failure the warning exists to avoid.
func toDomainResourceConfig(cr *definitionv1alpha1.RestDefinition, verbs []oas2jsonschema.Verb) (*oas2jsonschema.ResourceConfig, error) {
	configurationFields := make([]oas2jsonschema.ConfigurationField, 0, len(cr.Spec.Resource.ConfigurationFields))
	for i, v := range cr.Spec.Resource.ConfigurationFields {
		actions, aerr := expandWildcardActions(v.FromRestDefinition.Actions, cr.Spec.Resource.VerbsDescription)
		if aerr != nil {
			return nil, &FieldError{
				Field: fmt.Sprintf("spec.resource.configurationFields[%d].fromRestDefinition.actions", i),
				Err:   fmt.Errorf("expanding wildcard for actions in configurationFields: %w", aerr),
			}
		}
		configurationFields = append(configurationFields, oas2jsonschema.ConfigurationField{
			FromOpenAPI:        oas2jsonschema.FromOpenAPI{Name: v.FromOpenAPI.Name, In: v.FromOpenAPI.In},
			FromRestDefinition: oas2jsonschema.FromRestDefinition{Actions: actions},
		})
	}

	return &oas2jsonschema.ResourceConfig{
		Verbs:                  verbs,
		Identifiers:            cr.Spec.Resource.Identifiers,
		AdditionalStatusFields: cr.Spec.Resource.AdditionalStatusFields,
		ConfigurationFields:    configurationFields,
		ExcludedSpecFields:     cr.Spec.Resource.ExcludedSpecFields,
		IncludedSpecFields:     cr.Spec.Resource.IncludedSpecFields,
		DependentLookups:       toDomainDependentLookups(cr.Spec.Resource.DependentLookups),
		ObserveDelegated:       cr.Spec.Resource.ObserveApiRef != nil,
		// BESIDE ObserveDelegated, and from the same nil check, because the two answer adjacent questions
		// about the same field: whether observation is delegated, and what the delegate returns.
		ObserveStatusSchema: observeStatusSchema(cr.Spec.Resource.ObserveApiRef),
		CreateDelegated:     cr.Spec.Resource.CreateApiRef != nil,
		// Presence only: the checks it gates live in ValidateAbsenceIsAuthoritative (issue 987).
		AbsenceIsAuthoritative: cr.Spec.Resource.AbsenceIsAuthoritative != nil,
		LookupIsComplete: cr.Spec.Resource.AbsenceIsAuthoritative != nil &&
			cr.Spec.Resource.AbsenceIsAuthoritative.LookupIsComplete,
	}, nil
}

// expandWildcardActions expands "*" wildcard to all available verb actions
func expandWildcardActions(actions []string, verbsDescription []definitionv1alpha1.VerbsDescription) ([]string, error) {
	// Check for mixed wildcard usage first
	hasWildcard := false
	hasOthers := false
	for _, action := range actions {
		if action == "*" {
			hasWildcard = true
		} else {
			hasOthers = true
		}
	}

	if hasWildcard && hasOthers {
		return nil, fmt.Errorf("invalid configuration: '*' wildcard cannot be mixed with specific actions in the list")
	}

	if hasWildcard {
		expandedActions := make([]string, 0, len(verbsDescription))
		for _, verb := range verbsDescription {
			expandedActions = append(expandedActions, verb.Action)
		}
		return expandedActions, nil
	}

	return actions, nil
}

// defaultHandleParam is the path-parameter name rest-dynamic-controller binds the extracted async
// operation handle to when poll.handleParam is not declared. It mirrors RDC's own default; the two must
// agree or this validation would accept paths RDC then fails to resolve.
const defaultHandleParam = "operationId"

// validateAsyncPollPaths checks every verb's async.poll.path against rest-dynamic-controller's runtime
// contract, so a violation is reported when the RestDefinition is processed instead of on the first poll
// after a create has already fired.
//
// Two things must hold simultaneously, and neither was checked anywhere before:
//
//  1. The poll path must be an EXACT key of the OAS paths object. The poll call goes through the same
//     client as every other call, which resolves the path by exact string lookup — so a path differing from
//     the OAS key by even a parameter NAME is "path not found" on every poll.
//  2. The path must contain the {handleParam} token, because that is the parameter the extracted operation
//     handle is bound to. handleParam defaults to "operationId".
//
// Both used to fail only at poll time, after a create had already fired. The pair is also why handleParam
// exists: when the name was hardcoded, an author writing the OAS's own path (.../monitor/{id}) got an
// unresolved required parameter, and one writing .../{operationId} got a lookup miss — both spellings
// broken, both accepted. Declaring handleParam: id makes the vendor document work as written, and this
// check then confirms the declared name actually appears in the path.
// The poll path is resolved against the VERB's own document (#108): an async verb that overrode
// spec.oasPath declares a poll endpoint from the document it named, and checking it against the default
// would reject a path that is present exactly where the verb said it was.
func validateAsyncPollPaths(cr *definitionv1alpha1.RestDefinition, docs *oas2jsonschema.DocumentSet) error {
	if cr == nil || docs.Default() == nil {
		return nil
	}
	for i, v := range cr.Spec.Resource.VerbsDescription {
		if v.Async == nil {
			continue
		}
		pollPath := v.Async.Poll.Path
		if pollPath == "" {
			continue // required by the CRD; nothing useful to add here
		}
		handleParam := v.Async.Poll.HandleParam
		if handleParam == "" {
			handleParam = defaultHandleParam
		}
		token := "{" + handleParam + "}"
		field := fmt.Sprintf("spec.resource.verbsDescription[%d].async.poll.path", i)
		if !strings.Contains(pollPath, token) {
			return fieldErrorf(field,
				"verb %q: async.poll.path %q does not contain the %s token, so the extracted operation handle "+
					"has nothing to bind to and every poll would fail; either use the parameter name the OAS "+
					"document declares for the poll endpoint, or set async.poll.handleParam to it",
				v.Action, pollPath, token)
		}
		if _, ok := docs.For(v.Action).FindPath(pollPath); !ok {
			return fieldErrorf(field,
				"verb %q: async.poll.path %q is not a path declared in the OAS document (paths are matched by "+
					"exact string, so a differing parameter name is a miss); write the path exactly as the "+
					"document declares it and set async.poll.handleParam to its handle parameter's name",
				v.Action, pollPath)
		}
	}
	return nil
}

// toDomainCorrelation shims a dispatch verb's correlation block into the generator's domain type. nil in,
// nil out: every non-dispatch verb takes this path, and CEL already guarantees the two agree.
func toDomainCorrelation(c *definitionv1alpha1.Correlation) *oas2jsonschema.Correlation {
	if c == nil {
		return nil
	}
	return &oas2jsonschema.Correlation{
		FromSpec:         c.FromSpec,
		ObserveMethod:    c.Observe.Method,
		ObservePath:      c.Observe.Path,
		ObserveItemsPath: c.Observe.ItemsPath,
		ObserveQueries:   toDomainStaticQueries(c.Observe.Queries),
		EchoedAt:         c.EchoedAt,
	}
}

// toDomainAsync mirrors a verb's async block into the generator's library-agnostic type. Nil when the
// verb is synchronous, which is what the schema comparison keys on: an async verb's own response is an
// operation handle rather than the resource, so there is nothing to compare it against (#228).
func toDomainAsync(a *definitionv1alpha1.AsyncConfig) *oas2jsonschema.Async {
	if a == nil {
		return nil
	}
	return &oas2jsonschema.Async{
		Mode:       a.Mode,
		PollMethod: a.Poll.Method,
		PollPath:   a.Poll.Path,
		PostGet:    a.PostGet,
	}
}

// validateDispatchCorrelation refuses a dispatch verb whose correlation cannot possibly close the loop,
// here rather than at reconcile time.
//
// This is the mandatory-correlation rule from #199 made mechanical. An uncorrelated or mis-correlated
// dispatch is not a degraded resource but an actively harmful one: it reports Ready and re-fires its POST
// on every reconcile, which for a dispatch means a duplicate run every resync. That is the failure class
// behind this repo's worst regressions -- pagination duplicates, apiLookup's items[0], envelope
// inference, #194's wrong default -- every one of which passed a static suite and surfaced on a real
// install. Refusing is cheap; an undetectable duplicate-dispatch loop is not.
//
// The echoed path is NOT checked against the item schema here, deliberately. The collections these
// endpoints return are routinely free-form at exactly the point the token lives (GitHub's workflow_run
// `inputs` is an open object), so requiring the leaf to be a declared property would refuse the
// motivating example. What IS checkable -- and is checked -- is that the collection endpoint exists and
// that the token names a spec field the CR can actually carry.
func validateDispatchCorrelation(cr *definitionv1alpha1.RestDefinition, docs *oas2jsonschema.DocumentSet) error {
	if cr == nil || docs == nil || docs.Default() == nil {
		return nil
	}
	for i, v := range cr.Spec.Resource.VerbsDescription {
		if !strings.EqualFold(v.Action, oas2jsonschema.ActionDispatch) || v.Correlation == nil {
			continue
		}
		field := fmt.Sprintf("spec.resource.verbsDescription[%d].correlation", i)
		doc := docs.For(v.Action)
		if doc == nil {
			continue
		}

		path, ok := doc.FindPath(v.Correlation.Observe.Path)
		if !ok {
			return fieldErrorf(field+".observe.path",
				"correlation.observe.path %q is not a path declared in the OAS document (paths are matched by "+
					"exact string, so a differing parameter name is a miss); without a collection to look the "+
					"token up in, the dispatch would fire again on every reconcile",
				v.Correlation.Observe.Path)
		}
		// A document adapter may report a path without handing back an inspectable item. Skip the method
		// check rather than dereference: the path check above has already done the load-bearing work, and
		// panicking inside a validator would take down a reconcile over a diagnostic.
		if path == nil {
			continue
		}
		if _, ok := path.GetOperations()[strings.ToLower(v.Correlation.Observe.Method)]; !ok {
			return fieldErrorf(field+".observe.method",
				"correlation.observe: method %q is not declared for path %q in the OAS document",
				v.Correlation.Observe.Method, v.Correlation.Observe.Path)
		}
	}
	return nil
}

// validateConflictNotCreatedBody enforces, at generation, the two rules every other JQProgram carries as CEL:
// exactly one of inline or ref, and entrypoint only together with ref. conflictNotCreatedBody is declared
// as a ConflictNotCreatedProgram without them because the CEL measured the CRD 1.001x over the apiserver's
// total cost budget for the schema -- the apiserver would have refused the whole CRD. Without this check a
// RestDefinition setting neither inline nor ref would be accepted, and the controller would read a program
// with nothing to run.
func validateConflictNotCreatedBody(cr *definitionv1alpha1.RestDefinition) error {
	if cr == nil {
		return nil
	}
	for i, v := range cr.Spec.Resource.VerbsDescription {
		p := v.ConflictNotCreatedBody
		if p == nil {
			continue
		}
		field := fmt.Sprintf("spec.resource.verbsDescription[%d].conflictNotCreatedBody", i)
		if (p.Inline != "") == (p.Ref != "") {
			return fieldErrorf(field, "exactly one of inline or ref must be set")
		}
		if p.Entrypoint != "" && p.Ref == "" {
			return fieldErrorf(field+".entrypoint", "entrypoint is only valid together with ref")
		}
	}
	return nil
}

// validateCorrelationTokenInSpec refuses a dispatch whose correlation token names nothing in the
// generated spec.
//
// Only the token's ROOT segment is required to exist, and that is the whole subtlety. These endpoints
// routinely carry the token inside a free-form object -- GitHub's workflow_dispatch body is
// {ref, inputs} where `inputs` is an open object -- so "inputs.correlationId" is a perfectly good token
// that is not, and cannot be, a declared property. Requiring the full path would refuse the motivating
// case of #199. Requiring nothing would accept "nosuchfield.token", which can never match and therefore
// re-fires forever. The root is exactly the part the document does promise.
func validateCorrelationTokenInSpec(cr *definitionv1alpha1.RestDefinition, specSchema []byte) error {
	if cr == nil || len(specSchema) == 0 {
		return nil
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(specSchema, &schema); err != nil {
		// Fail open: an unparsable spec schema is a different and larger problem, and crdgen is about to
		// report it properly. Refusing here would attribute it to the correlation field.
		return nil
	}

	for i, v := range cr.Spec.Resource.VerbsDescription {
		if !strings.EqualFold(v.Action, oas2jsonschema.ActionDispatch) || v.Correlation == nil {
			continue
		}
		token := v.Correlation.FromSpec
		if token == "" {
			continue // required by the CRD; nothing useful to add here
		}
		root := strings.SplitN(token, ".", 2)[0]
		if _, ok := schema.Properties[root]; ok {
			continue
		}
		available := make([]string, 0, len(schema.Properties))
		for name := range schema.Properties {
			available = append(available, name)
		}
		sort.Strings(available)
		return fieldErrorf(fmt.Sprintf("spec.resource.verbsDescription[%d].correlation.fromSpec", i),
			"correlation.fromSpec %q names %q, which is not a field of the generated spec, so no instance "+
				"could ever supply the token and the dispatch would fire on every reconcile; the spec's "+
				"top-level fields are: %s",
			token, root, strings.Join(available, ", "))
	}
	return nil
}

// toDomainDependentLookups converts the resource's declared lookups into the library-agnostic domain type.
func toDomainDependentLookups(lookups []definitionv1alpha1.DependentLookup) []oas2jsonschema.DependentLookup {
	if len(lookups) == 0 {
		return nil
	}
	out := make([]oas2jsonschema.DependentLookup, 0, len(lookups))
	for _, l := range lookups {
		dl := oas2jsonschema.DependentLookup{
			Name:    l.Name,
			Method:  l.Method,
			Path:    l.Path,
			OASPath: l.OASPath,
			Select:  l.Select,
		}
		for _, prm := range l.Parameters {
			var vmType string
			if prm.ValueMapping != nil {
				vmType = prm.ValueMapping.Type
			}
			dl.Parameters = append(dl.Parameters, oas2jsonschema.LookupParameter{
				InPath:           prm.InPath,
				InQuery:          prm.InQuery,
				InCustomResource: prm.InCustomResource,
				FromLookup:       prm.FromLookup,
				ValueMappingType: vmType,
			})
		}
		if l.Match != nil {
			dl.Match = &oas2jsonschema.LookupMatch{
				ItemsAt:                  l.Match.ItemsAt,
				WhereField:               l.Match.WhereField,
				EqualsFromCustomResource: l.Match.EqualsFromCustomResource,
				SelectField:              l.Match.SelectField,
				OnMissing:                l.Match.OnMissing,
			}
		}
		out = append(out, dl)
	}
	return out
}

// observeStatusSchema flattens observeApiRef.statusSchema into the generator's own map (issue 889).
//
// A CONVERSION RATHER THAN A SHARED TYPE, deliberately: oas2jsonschema must not import the API package
// -- it is a schema library, and a dependency on the CRD types would make it unusable for anything else
// and would invert the layering this package already keeps. StatusFieldType is a string underneath, so
// the conversion is total and cannot fail.
//
// Returns nil for a nil ApiRef or an absent map, which getBaseSchemaForStatus reads as "not declared"
// and falls through on.
func observeStatusSchema(ref *definitionv1alpha1.ApiRef) map[string]string {
	if ref == nil || len(ref.StatusSchema) == 0 {
		return nil
	}
	out := make(map[string]string, len(ref.StatusSchema))
	for name, t := range ref.StatusSchema {
		out[name] = string(t)
	}
	return out
}

// continuationTokenWithoutMaxPages reports a continuationToken block with no maxPages.
//
// Not a defect by itself: the bound is optional for this strategy on purpose, because token absence ends
// the walk on its own and four live findby kinds rely on exactly that. The CALLER decides whether it
// matters, and today only a collecting get does -- it has no early exit on a match, so it reads and
// accumulates every page (issue 1379).
func continuationTokenWithoutMaxPages(p *definitionv1alpha1.Pagination) bool {
	if p == nil || p.Type != "continuationToken" {
		return false
	}
	if p.ContinuationToken == nil {
		return true // the block itself is missing, so there is no bound either
	}
	return p.ContinuationToken.MaxPages == 0
}

// offsetLimitWithoutStopRule reports whether an offsetLimit block declares no usable stop rule, counting
// BOTH failures the controller refuses: none declared, and both declared. See
// oas2jsonschema.Verb.OffsetLimitWithoutStopRule for why this is not a CEL rule.
func offsetLimitWithoutStopRule(p *definitionv1alpha1.Pagination) bool {
	if p == nil || p.Type != "offsetLimit" {
		return false
	}
	if p.OffsetLimit == nil {
		return true // the block itself is missing, so there is no stop rule either
	}
	r := p.OffsetLimit.Response
	if r == nil {
		return true
	}
	hasBody := r.Body != nil
	endsEmpty := r.EndsOnEmptyPage
	// Neither is undecidable; both can contradict each other on one response. Exactly one is walkable.
	return hasBody == endsEmpty
}

// pageNumberWithoutEndSignal reports a pageNumber block that declares no response header or body signal.
// The runtime refuses to walk it (a page shorter than the requested size is not an end signal), so
// generation carries the fact to warn about it. Other strategies, and an absent block, are never flagged.
func pageNumberWithoutEndSignal(p *definitionv1alpha1.Pagination) bool {
	if p == nil || p.Type != "pageNumber" {
		return false
	}
	if p.PageNumber == nil {
		return true // the block itself is missing, so there is no signal either
	}
	r := p.PageNumber.Response
	return r == nil || (r.Header == nil && r.Body == nil)
}
