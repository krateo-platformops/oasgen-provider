package oas2jsonschema

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	pathparsing "github.com/krateo-platformops/oasgen-provider/internal/tools/pathparsing"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/safety"
)

// BuildSpecSchema generates the complete spec schema for a given resource.
// It returns the schema as a byte slice with a list of warnings (non-fatal errors as a slice of errors).
// It returns a fatal error if the schema generation fails.
func (g *OASSchemaGenerator) BuildSpecSchema() ([]byte, []error, error) {
	var warnings []error

	// Create the base schema for the spec
	// which is the request body of the 'create' action.
	baseSchema, err := g.getBaseSchemaForSpec()
	if err != nil {
		return nil, nil, fmt.Errorf("could not determine base schema for spec: %w", err)
	}

	// A body field a RESOLVER supplies must not be required of the user (#246).
	//
	// The controller substitutes it -- from a Secret, or from a dependent lookup -- so requiring it forces
	// the author to write a value that is then overwritten. For secretRef that is worse than pointless:
	// the obvious thing to put in a required field called `token` is the credential, in cleartext, in the
	// CR spec, which is the exact outcome secretRef exists to avoid. For a dependentLookup it makes the
	// feature inert, because a `when` guard keyed on the field's absence can never fire.
	//
	// Done HERE, before parameters are added, and that ordering is load-bearing. The names come off the
	// request body's own `required`; a required PARAMETER that happens to share a name with a
	// resolver-supplied body field is a different thing, and addParametersToSpec re-adds it below. Pruning
	// afterwards would silently unrequire that parameter instead.
	dropResolverSuppliedRequired(baseSchema, g.resourceConfig.Verbs)

	// Add parameters to the spec schema. A cross-document parameter conflict is fatal, not a warning:
	// the merged field would otherwise be chosen by verb order (#108).
	requiredParameters, paramWarnings, err := g.addParametersToSpec(baseSchema)
	warnings = append(warnings, paramWarnings...)
	if err != nil {
		return nil, warnings, err
	}

	// Add identifiers to the spec schema, if configured.
	// Kept for legacy reasons, disabled by default.
	if g.generatorConfig.IncludeIdentifiersInSpec {
		addIdentifiersToSpec(baseSchema, g.resourceConfig.Identifiers)
	}

	// A resource with no create verb still needs its identifiers to be expressible.
	//
	// Since #236 the spec of such a resource is NOT necessarily empty: when an update verb is declared,
	// getBaseSchemaForSpec derives the base from the update body, so the resource is adopt-then-update
	// rather than read-only. The identifiers may therefore already be present, which
	// addIdentifierSelectorsToSpec skips ("already expressible") -- this pass adds only the ones the
	// body does not define.
	//
	// The original reasoning still holds for a genuinely read-only resource (no body-carrying write
	// verb), which is the case the next paragraph describes:
	//
	// A READ-ONLY resource has no request body to derive its spec from, so the spec
	// would otherwise contain nothing but path/query parameters and configurationRef. Its declared
	// identifiers would then name fields that exist nowhere: findby compares each listed item against the
	// CR and never matches, while get binds its {id} from a status field that only that findby could have
	// populated. The two block each other, and the resource is generated, statically valid, admitted by
	// the API server, and non-functional (#75).
	//
	// The generator's implicit assumption is that an identifier is always a spec field, which holds only
	// because a create body normally defines it. Where there is no create body, materialise the
	// identifiers into the spec explicitly: they are SELECTORS, values the user supplies to choose which
	// existing object this CR refers to.
	identifierSelectors := map[string]bool{}
	if !g.hasCreateVerb() {
		warnings = append(warnings, g.addIdentifierSelectorsToSpec(baseSchema)...)
		for _, id := range g.resourceConfig.Identifiers {
			identifierSelectors[id] = true
		}
	}

	// Schema preparation for CRD compatibility.
	if err := prepareSchemaForCRD(baseSchema, g.generatorConfig); err != nil {
		return nil, warnings, fmt.Errorf("could not prepare spec schema for CRD: %w", err)
	}

	// If the resource has configuration fields, add a reference to the configuration schema.
	// This is done only if there are configuration fields or security schemes defined.
	hasConfigurationRef := len(g.resourceConfig.ConfigurationFields) > 0 || len(g.doc().SecuritySchemes()) > 0
	if hasConfigurationRef {
		addConfigurationRefToSpec(baseSchema)
	}

	// Remove configured fields from the spec schema.
	warnings = append(warnings, g.removeConfiguredFields(baseSchema)...)

	// Remove excluded fields from the spec schema.
	warnings = append(warnings, g.removeExcludedSpecFields(baseSchema, requiredParameters)...)

	// Narrow the spec to the allowlist, if one is declared. Mutually exclusive with excludedSpecFields at
	// admission, so the two never both apply; it runs here, last, because an allowlist has to see the
	// finished spec -- parameters merged, configurationRef added, configuration fields already pulled out --
	// or it would be deciding about fields that are not yet there. FATAL on an entry that matches nothing.
	if ierr := g.retainIncludedSpecFields(baseSchema, alwaysKeptFields{
		requiredParameters:  requiredParameters,
		identifierSelectors: identifierSelectors,
		configurationRef:    hasConfigurationRef,
	}); ierr != nil {
		return nil, warnings, ierr
	}

	// A pattern the API server cannot compile makes it refuse the whole CustomResourceDefinition, so
	// every pattern is compiled here and dropped with a warning if it fails (#249).
	warnings = append(warnings, validatePatterns(baseSchema, "spec")...)

	// A CEL rule whose shape cannot be carried is refused by the allowlist; say so with a path (issue 847).
	// Whether a well-formed rule COMPILES and fits the cost budget is decided later, in the finished CRD.
	warnings = append(warnings, warnRefusedExtensions(baseSchema, "spec")...)

	// Convert the schema to JSON schema format.
	byteSchema, err := GenerateJsonSchema(baseSchema, g.generatorConfig)
	if err != nil {
		return nil, warnings, fmt.Errorf("could not generate final JSON schema: %w", err)
	}

	//log.Printf("Generated spec schema: %s", string(byteSchema))

	return byteSchema, warnings, nil
}

// paramOrigin records which verb contributed a merged parameter, and from which document, so a later
// verb declaring the same name can be checked against it (#108).
type paramOrigin struct {
	action string
	doc    OASDocument
	schema *Schema
	// inherited is true when the contributing verb got the parameter from its path item rather than
	// declaring it on the operation itself, so a message can say where the author should look.
	inherited bool
}

// pendingDuplicate accumulates every same-document disagreement for ONE parameter name, so the warning
// is emitted once per name after the loop rather than once per disagreeing verb.
type pendingDuplicate struct {
	name    string
	winner  paramOrigin
	ignored []ignoredDefinition
}

type ignoredDefinition struct {
	action    string
	inherited bool
	schema    *Schema
	diffs     []error
}

// quotedList renders verb names as `"a"`, `"a" and "b"` or `"a", "b" and "c"`, in the order given.
func quotedList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("%q", n)
	}
	if len(q) == 1 {
		return q[0]
	}
	return strings.Join(q[:len(q)-1], ", ") + " and " + q[len(q)-1]
}

// winnerDeclaration says which declaration is in effect and where it comes from.
func winnerDeclaration(action string, inherited bool) string {
	if inherited {
		return fmt.Sprintf("the path item's declaration, which %q inherits", action)
	}
	return fmt.Sprintf("verb %q's own declaration", action)
}

// ignoredDeclarations describes the declarations that lost, as DECLARATIONS rather than per verb: every
// verb-level loser is its own declaration, but all verbs that inherit from the path item share the ONE
// path-item declaration, so it is described once with those verbs grouped. Order is deterministic: a
// declaration appears where its first verb appears in verbsDescription, and its verbs keep that order
// (pd.ignored is a slice appended in verb order; no map is iterated).
func ignoredDeclarations(ignored []ignoredDefinition) string {
	var parts []string
	pathItemAt := -1
	var inheriting []string
	for _, ig := range ignored {
		if !ig.inherited {
			parts = append(parts, fmt.Sprintf("verb %q's own declaration", ig.action))
			continue
		}
		if pathItemAt < 0 {
			pathItemAt = len(parts)
			parts = append(parts, "")
		}
		inheriting = append(inheriting, ig.action)
	}
	if pathItemAt >= 0 {
		parts[pathItemAt] = "the path item's declaration, inherited by " + quotedList(inheriting)
	}
	return strings.Join(parts, "; ")
}

// addParametersToSpec adds the parameters from all verbs to the schema.
// Assumption: it adds parameters at the root level of the spec schema and does not support nested parameters.
// Nested parameters do not make sense in the context of path/query/header/cookie parameters.
//
// Returns a FATAL error when two verbs resolving to different OAS documents declare the same parameter
// name with different schemas. This is the one place in generation where two documents demonstrably feed
// the same CRD field, and the merge below resolves it by VERB ORDER -- so the alternative to refusing is
// a CRD whose shape depends on how the author happened to order verbsDescription, with the losing verb
// sending a value shaped for the other document's contract. Nothing downstream could report it.
// Returns the names of spec fields derived from REQUIRED parameters, which includedSpecFields may never
// drop: a kind that cannot bind its own URL is the breakage #197 fixed, and an allowlist could otherwise
// reintroduce it by configuration. Returned rather than stashed on the generator because a second field
// that must agree with the schema is the shape generator.go already regrets once.
func (g *OASSchemaGenerator) addParametersToSpec(schema *Schema) (map[string]bool, []error, error) {
	var warnings []error

	// Track unique parameter names to avoid duplicates (E.g. path parameters may be repeated across verbs),
	// along with where each came from so a cross-document disagreement can be caught.
	// Here we track path, query, header, and cookie parameters.
	uniqueParams := make(map[string]paramOrigin)

	// Internal helper function to check if property already exists in schema
	propertyExists := func(name string) bool {
		for _, prop := range schema.Properties {
			if prop.Name == name {
				return true
			}
		}
		return false
	}

	// propertyNamed returns the existing property's schema, so a colliding parameter's validation
	// keywords can be reconciled with it rather than discarded (#257).
	propertyNamed := func(name string) *Schema {
		for i := range schema.Properties {
			if schema.Properties[i].Name == name {
				return schema.Properties[i].Schema
			}
		}
		return nil
	}

	// Internal helper function to check if property is already required in schema
	requiredParameters := map[string]bool{}
	// Parameters a request-direction fieldMapping supplies. See mappingSuppliedParams: these are omitted
	// from the spec entirely rather than merely un-required, because an optional field that nothing reads
	// is its own trap -- an author who sets it is silently ignored, since the request takes the mapped
	// value. They are also kept OUT of requiredParameters, which exists to protect a field from
	// excludedSpecFields pruning on the grounds that "dropping one leaves a kind that cannot build its own
	// URL" -- false once a mapping supplies it, so the protection would be guarding nothing.
	//
	// Safe to omit the property: addIdentifiersToSpec runs AFTER this and re-adds any identifier it does
	// not find, so a parameter that is also a declared identifier still gets its spec field (as an
	// optional string) when includeIdentifiersInSpec is on.
	mappingSupplied := mappingSuppliedParams(g.resourceConfig.Verbs)

	// Mapping-removal warnings are decided after the loop; see the deferral comment at the emission site.
	type pendingRemoval struct {
		name string
		src  mappingSource
	}
	var pendingRemovalWarnings []pendingRemoval

	// Same-document duplicate-parameter findings, keyed by parameter name and emitted after the loop (issue
	// 1249). Emitting inside the loop compared every verb against the FIRST one recorded, so one real
	// disagreement against N verbs that agree with each other produced N warnings for one defect.
	var pendingDuplicates []*pendingDuplicate
	pendingDuplicateByName := map[string]*pendingDuplicate{}

	// Names the author has explicitly declared are not theirs to set. Used only to suppress the
	// mapping-removal warning (#409): the declaration IS the acknowledgement, and the field is immutable
	// so the author could not withdraw it even if the warning convinced them to.
	excludedSpecField := make(map[string]bool, len(g.resourceConfig.ExcludedSpecFields))
	for _, f := range g.resourceConfig.ExcludedSpecFields {
		excludedSpecField[f] = true
	}

	propertyAlreadyRequired := func(name string) bool {
		for _, req := range schema.Required {
			if req == name {
				return true
			}
		}
		return false
	}

	for verbIndex, verb := range g.resourceConfig.Verbs {
		// 1. Path lookup, in the verb's OWN document -- parameters are merged across every verb, so a verb
		// that overrode spec.oasPath contributes its parameters from the document it named.
		verbDoc := g.docFor(verb.Action)
		path, ok := verbDoc.FindPath(verb.Path)
		if !ok {
			warnings = append(warnings, SchemaGenerationError{Path: fmt.Sprintf("spec.resource.verbsDescription[%d].path", verbIndex), Code: CodePathNotFound, Message: fmt.Sprintf("path '%s' set in RestDefinition not found in OAS", verb.Path)})
			continue
		}

		// 2. Operation lookup
		ops := path.GetOperations()
		op, ok := ops[strings.ToLower(verb.Method)]
		if !ok {
			continue
		}

		// 3. Parameters lookup
		for _, param := range op.GetParameters() {
			// if is authorization header, skip it as it is managed by the Configuration CR within the authentication section.
			if isAuthorizationHeader(param) {
				continue
			}

			// A name already merged from a DIFFERENT document must agree with what is there (#108).
			//
			// The FATAL check is scoped to cross-document deliberately: two verbs sharing one document that
			// declare the same parameter differently is pre-existing, long-standing, and resolved by
			// first-wins, so refusing it here would refuse RestDefinitions that work today. A disagreement
			// is only reachable at all once a verb overrides spec.oasPath, which is exactly the new surface
			// this guards. The same-document case is reported as a WARNING instead (issue 1249): it refuses
			// nothing, and tells the author which verb first-wins chose.
			if prior, exists := uniqueParams[param.Name]; exists && prior.doc == verbDoc {
				// Identical declarations (an `id` path parameter on get, update and delete) produce no
				// diffs and therefore no finding; only a real disagreement is reported.
				if diffs := compareSchemas("spec."+param.Name, prior.schema, param.Schema, prior.action, verb.Action, g.generatorConfig); len(diffs) > 0 {
					pd := pendingDuplicateByName[param.Name]
					if pd == nil {
						pd = &pendingDuplicate{name: param.Name, winner: prior}
						pendingDuplicateByName[param.Name] = pd
						pendingDuplicates = append(pendingDuplicates, pd)
					}
					pd.ignored = append(pd.ignored, ignoredDefinition{action: verb.Action, inherited: param.InheritedFromPath, schema: param.Schema, diffs: diffs})
				}
			}
			if prior, exists := uniqueParams[param.Name]; exists && prior.doc != verbDoc {
				if diffs := compareSchemas("spec."+param.Name, prior.schema, param.Schema, prior.action, verb.Action, g.generatorConfig); len(diffs) > 0 {
					return nil, warnings, SchemaGenerationError{
						Path: "spec." + param.Name,
						Code: CodeCrossDocumentParameterConflict,
						Message: fmt.Sprintf(
							"parameter %q is declared by verb %q and verb %q, which resolve to different OAS documents, "+
								"with schemas that disagree (%v); the two definitions are merged into one spec field and the "+
								"winner would be decided by the order of verbsDescription, so set the verbs' oasPath to "+
								"documents that agree on %q, or exclude it via spec.resource.excludedSpecFields",
							param.Name, prior.action, verb.Action, errors.Join(diffs...), param.Name),
						Got:      param.Schema,
						Expected: prior.schema,
					}
				}
			}

			// PER-VERB, not resource-wide (#457). The exemption may only ask whether THIS verb supplies
			// the parameter. A parameter supplied by some OTHER verb is still this verb's to take from
			// spec, and omitting it left that verb with nothing to build its request URL from.
			//
			// The rule "omit only if every declaring verb supplies it" is not implemented as a pre-pass
			// over the verbs, because the spec is ACCUMULATED here and that makes it emerge: a verb that
			// supplies the parameter skips it, a verb that does not adds it, and the field therefore
			// exists if and only if some declaring verb needs it. Order-independent in both directions,
			// which a pre-pass computing the same answer separately would only be by construction --
			// and would be a second place to keep in step with this loop's own parameter resolution.
			if src, mapped := mappingSupplied.suppliesFor(verb.Action, param.Name); mapped {
				// Supplied by a fieldMapping for THIS verb: not the author's to provide for it, so neither
				// required, nor added to spec by this verb, nor protected from excludedSpecFields pruning.
				//
				// uniqueParams IS still recorded. The cross-document conflict check above reads it, and a
				// mapped parameter is still SENT -- only its source changes -- so two verbs declaring it
				// from documents whose schemas disagree is just as much an authoring error as before.
				// Skipping the bookkeeping would have silently disabled that check for exactly the
				// parameters this change touches.
				if _, exists := uniqueParams[param.Name]; !exists {
					uniqueParams[param.Name] = paramOrigin{action: verb.Action, doc: verbDoc, schema: param.Schema, inherited: param.InheritedFromPath}

					// SAY SO. This removal has been silent since 0.43.0, and the asymmetry was backwards:
					// excludedSpecFields WARNS when it matches nothing -- a stanza doing no work is loud --
					// while a mapping removing a property an author may have been setting emitted nothing.
					// The generated spec sets neither additionalProperties:false nor
					// x-kubernetes-preserve-unknown-fields, so the API server PRUNES rather than rejects:
					// an existing CR keeps working with the value dropped, `kubectl apply` succeeds, and
					// `get -o yaml` simply stops showing it. The case that changes what a CR MEANS was the
					// quiet one (#409).
					//
					// A WARNING, not an error: by #327's rationale no request changes, because the request
					// already took the mapped value. Nothing here is broken -- it is a property leaving the
					// schema, which an author must be able to find out about.
					//
					// Named BY THE MAPPING, so a reader of this message and of the excludedSpecFields
					// not-found warning can tell which one is now doing the work. Below 0.43.0 the
					// exclusion was load-bearing and silent; at or above it the exclusion is inert and
					// loud, and neither message mentions the version boundary.
					// TWO SUPPRESSIONS, and the first is a BUG FIX for a false positive that told users to
					// break their CRs.
					//
					// (1) THE PROPERTY MAY NOT BE OMITTED AT ALL. A name can be both a path parameter and
					// a create-BODY property, and the body contributes it before this function runs
					// (getBaseSchemaForSpec, then dropResolverSuppliedRequired, then here). Suppressing the
					// parameter does not remove the body's property, so the field stays in the spec --
					// often REQUIRED. A consumer measured it: their Repository CRD has
					// spec.required=[configurationRef, name, org] while `name` is also a get/update path
					// parameter mapped from status.name, and the warning told them "remove it from the CR",
					// which would have produced a CR rejected for a missing required field.
					//
					// propertyExists is the right test and it is the authority rather than a
					// reimplementation of one: it reads the schema being built. Residual risk is in the
					// safe direction -- a body property present now could still be pruned later by
					// configurationFields or excludedSpecFields, which would suppress a warning that should
					// fire, and both of those paths emit their own.
					//
					// (2) AN excludedSpecFields ENTRY IS THE AUTHOR'S ACKNOWLEDGEMENT, so pruning is the
					// declared intent and there is nothing to tell them. The consumer's argument, which
					// inverts what I had proposed: the case worth warning about is a mapped parameter the
					// author NEVER declared, where a CR plausibly set it before. And it is not merely
					// noise. (This argument used to carry a second half -- that excludedSpecFields was
					// `self == oldSelf`, so an author could not remove the entry and the message was
					// permanent. #666 unfroze the field in 0.72.0 and that half is now false. The first
					// half stands alone: an entry IS the acknowledgement, so there is nothing to tell
					// them, and that holds however mutable the field is.)
					// DEFERRED TO AFTER THE LOOP (#457), because propertyExists reads the schema BEING
					// BUILT and is therefore only final once building has finished.
					//
					// Testing it here was already acknowledged as residual risk in the safe direction --
					// a body property present now could be pruned later. Per-verb supply makes the risk
					// run the OTHER way too, and that direction is not safe: if the supplying verb is
					// processed before a verb that needs the parameter from spec, the property does not
					// exist yet, the warning fires, and the later verb then adds the field. The author
					// would be told a property was removed that is sitting in the CRD.
					//
					// Order-dependent output is its own defect, so the decision moves to where the answer
					// cannot still change.
					pendingRemovalWarnings = append(pendingRemovalWarnings, pendingRemoval{name: param.Name, src: src})
				}
				continue
			}

			if param.Required {
				requiredParameters[param.Name] = true
			}

			// Add the parameter to spec unless the schema ALREADY has the property -- propertyExists is the
			// authority, because it reads the schema being built: a property appended by an earlier verb,
			// and a property contributed by the request body, both count.
			//
			// THE uniqueParams TERM WAS REMOVED HERE (#457), and that is load-bearing rather than tidying.
			// There are two writers of uniqueParams and only one of them adds to the schema: the exemption
			// above records a mapping-supplied parameter WITHOUT adding it, because the cross-document
			// conflict check needs the origin. While the exemption was resource-wide that double duty was
			// harmless -- nobody was going to add the property anyway. Per-verb it is not: a verb that does
			// NOT supply the parameter must add it, and `!exists` blocked exactly that, so the field went
			// missing whenever the supplying verb happened to be processed first.
			//
			// Found by the order-independence arm, which failed on "supplier first" while passing on
			// "needer first" -- the accumulation argument for order independence is only sound once the
			// two meanings of uniqueParams are separated.
			if !propertyExists(param.Name) {
				// Deep copy the schema to avoid modifying the original object, which might be shared.
				schemaCopy := param.Schema.deepCopy()

				if param.Description == "" {
					schemaCopy.Description = fmt.Sprintf("PARAMETER: %s", param.In)
				} else {
					schemaCopy.Description = fmt.Sprintf("PARAMETER: %s - %s", param.In, param.Description)
				}
				schema.Properties = append(schema.Properties, Property{Name: param.Name, Schema: schemaCopy})
				if param.Required {
					schema.Required = append(schema.Required, param.Name)
				}

				uniqueParams[param.Name] = paramOrigin{action: verb.Action, doc: verbDoc, schema: param.Schema, inherited: param.InheritedFromPath}
			}

			// If the parameter is already present but optional in the base schema (e.g., in the request body schema) and it is required in a parameter definition (e.g., path parameter),
			// ensure it is marked as required in the final schema.
			if propertyExists(param.Name) && param.Required && !propertyAlreadyRequired(param.Name) {
				//log.Printf("Marking existing property '%s' as required based on parameter definition", param.Name)
				schema.Required = append(schema.Required, param.Name)
			}

			// A colliding parameter's VALIDATION KEYWORDS used to be discarded entirely -- only
			// `required` above survived -- so a `pattern` or `maxLength` declared on the parameter was
			// read, dropped here, and enforced by nothing (#257). Measured on a live cluster: a field
			// that is both a create-body property and a path parameter kept the body's `pattern`, while
			// one declared ONLY as a path parameter lost it.
			//
			// Worse than not supporting the keyword, because the document reads as though the constraint
			// applies. Same shape as #249, one layer up: that one dropped keywords at the conversion
			// boundary, this one drops them at the merge.
			if existing := propertyNamed(param.Name); existing != nil && param.Schema != nil {
				warnings = append(warnings, reconcileParameterValidation(existing, param.Schema, param.Name, verb.Action)...)
			}
		}
	}

	// The mapping-removal warnings, now that the schema is final (#409, deferred by #457).
	//
	// A property that survived -- because another verb declares the parameter and does not supply it, or
	// because a request body contributes it -- was not removed, so there is nothing to tell the author.
	// An excludedSpecFields entry is the author's own acknowledgement and is immutable, so warning about
	// it would be a permanent message they have no action for.
	for _, pending := range pendingRemovalWarnings {
		if propertyExists(pending.name) || excludedSpecField[pending.name] {
			continue
		}
		warnings = append(warnings, SchemaGenerationError{
			Path:    "spec." + pending.name,
			Code:    CodeParameterOmittedByMapping,
			Message: mappingRemovalMessage(pending.name, pending.src),
		})
	}

	// The duplicate-parameter warnings, one per name (issue 1249). Deferred for the same reason as the
	// removal warnings above: the full set of disagreeing verbs is only known once the loop has finished.
	for _, pd := range pendingDuplicates {
		warnings = append(warnings, duplicateParameterWarning(pd))
	}

	return requiredParameters, warnings, nil
}

// duplicateParameterWarning renders ONE finding for a parameter name: the definition in effect, named once,
// and every verb whose definition is ignored.
func duplicateParameterWarning(pd *pendingDuplicate) SchemaGenerationError {
	var diffs []error
	seenDiff := map[string]bool{}
	for _, ig := range pd.ignored {
		// Verbs that agree with each other disagree with the winner in the same way; say it once.
		for _, d := range ig.diffs {
			if !seenDiff[d.Error()] {
				seenDiff[d.Error()] = true
				diffs = append(diffs, d)
			}
		}
	}
	return SchemaGenerationError{
		Path: "spec." + pd.name,
		Code: CodeDuplicateParameter,
		Message: fmt.Sprintf(
			"parameter %q is declared more than once in the same OAS document with schemas that disagree (%v); "+
				"the declarations are merged into one spec field and the winner is decided by the order of "+
				"verbsDescription. In effect: %s. Ignored: %s.",
			pd.name, errors.Join(diffs...), winnerDeclaration(pd.winner.action, pd.winner.inherited),
			ignoredDeclarations(pd.ignored)),
		Got:      pd.ignored[0].schema,
		Expected: pd.winner.schema,
	}
}

// reconcileParameterValidation merges a parameter's validation keywords into a body property of the same
// name, and returns a warning for each keyword the two declare DIFFERENTLY.
//
// Three cases, and only one of them is a judgement call:
//
//	the property does not declare it  -> MERGE. The document declares the constraint for this field and
//	                                     nothing is being guessed.
//	both declare it, same value       -> nothing to do.
//	both declare it, DIFFERENT values -> WARN and keep the property's. The same name means two things in
//	                                     one request, which only the author can reconcile.
//
// Silently merging a conflict would be the same defect as silently dropping it, in the other direction:
// it would tighten a constraint the author never asked for, on a field whose body declaration they may
// have chosen deliberately. So the ambiguous case gets a diagnostic rather than a decision.
//
// Bools (ExclusiveMinimum, ExclusiveMaximum, UniqueItems) have no conflict case: false is both the zero
// value and OAS's default, so only a true can be a declaration, and merging true over false loses nothing.
func reconcileParameterValidation(existing, param *Schema, name, action string) []error {
	var warnings []error

	conflict := func(keyword string, have, want any) {
		warnings = append(warnings, WithCodeAt(CodeParameterValidationConflict, "spec."+name, fmt.Errorf(
			"parameter %q on the %s verb declares %s=%v while the request body declares %s=%v for the same "+
				"field; keeping the body's value. Reconcile them in the document -- the generated CRD can "+
				"enforce only one, and the parameter's is the one that addresses the URL",
			name, action, keyword, want, keyword, have)))
	}

	if param.Pattern != "" {
		if existing.Pattern == "" {
			existing.Pattern = param.Pattern
		} else if existing.Pattern != param.Pattern {
			conflict("pattern", existing.Pattern, param.Pattern)
		}
	}
	if param.MinLength != nil {
		if existing.MinLength == nil {
			existing.MinLength = param.MinLength
		} else if *existing.MinLength != *param.MinLength {
			conflict("minLength", *existing.MinLength, *param.MinLength)
		}
	}
	if param.MaxLength != nil {
		if existing.MaxLength == nil {
			existing.MaxLength = param.MaxLength
		} else if *existing.MaxLength != *param.MaxLength {
			conflict("maxLength", *existing.MaxLength, *param.MaxLength)
		}
	}
	if param.Minimum != nil {
		if existing.Minimum == nil {
			existing.Minimum = param.Minimum
		} else if *existing.Minimum != *param.Minimum {
			conflict("minimum", *existing.Minimum, *param.Minimum)
		}
	}
	if param.Maximum != nil {
		if existing.Maximum == nil {
			existing.Maximum = param.Maximum
		} else if *existing.Maximum != *param.Maximum {
			conflict("maximum", *existing.Maximum, *param.Maximum)
		}
	}
	if param.MultipleOf != nil {
		if existing.MultipleOf == nil {
			existing.MultipleOf = param.MultipleOf
		} else if *existing.MultipleOf != *param.MultipleOf {
			conflict("multipleOf", *existing.MultipleOf, *param.MultipleOf)
		}
	}
	if param.MinItems != nil {
		if existing.MinItems == nil {
			existing.MinItems = param.MinItems
		} else if *existing.MinItems != *param.MinItems {
			conflict("minItems", *existing.MinItems, *param.MinItems)
		}
	}
	if param.MaxItems != nil {
		if existing.MaxItems == nil {
			existing.MaxItems = param.MaxItems
		} else if *existing.MaxItems != *param.MaxItems {
			conflict("maxItems", *existing.MaxItems, *param.MaxItems)
		}
	}
	if param.ExclusiveMinimum && !existing.ExclusiveMinimum {
		existing.ExclusiveMinimum = true
	}
	if param.ExclusiveMaximum && !existing.ExclusiveMaximum {
		existing.ExclusiveMaximum = true
	}
	if param.UniqueItems && !existing.UniqueItems {
		existing.UniqueItems = true
	}

	// Enum is deliberately NOT merged. Two enums are not a constraint to combine -- an intersection may be
	// empty and a union weakens both -- so a difference here is reported and left to the author.
	if len(param.Enum) > 0 && len(existing.Enum) > 0 && !sameEnum(existing.Enum, param.Enum) {
		conflict("enum", existing.Enum, param.Enum)
	} else if len(param.Enum) > 0 && len(existing.Enum) == 0 {
		existing.Enum = param.Enum
	}

	return warnings
}

// sameEnum compares two enums as ordered lists, which is how a document writes them. Treating them as sets
// would call [a,b] and [b,a] identical -- true for validation, and a difference worth nobody's warning --
// but it would also need a deep compare of interface{} values, and a false "same" here silently discards a
// real difference. Ordered comparison errs toward reporting.
func sameEnum(a, b []interface{}) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if fmt.Sprintf("%v", a[i]) != fmt.Sprintf("%v", b[i]) {
			return false
		}
	}
	return true
}

// addConfigurationRefToSpec adds the `configurationRef` property to the schema (at the root level of spec).
func addConfigurationRefToSpec(schema *Schema) {
	configRefSchema := &Schema{
		Type:        []string{"object"},
		Description: "A reference to the Configuration CR that holds all the needed configuration for this resource. OASGen Provider added this field automatically.",
		Properties: []Property{
			{Name: "name", Schema: &Schema{Type: []string{"string"}}},
			{Name: "namespace", Schema: &Schema{Type: []string{"string"}, Description: "Namespace of the referenced Configuration CR. If not provided, the same namespace will be used."}},
		},
		Required: []string{"name"}, // Namespace not required, if namespace is not provided, it is Rest Dynamic Controller's duty to use the same namespace as the resource.
	}
	schema.Properties = append(schema.Properties, Property{Name: "configurationRef", Schema: configRefSchema})
	schema.Required = append(schema.Required, "configurationRef")
}

// addIdentifiersToSpec adds the identifiers to the schema.
// Kept for legacy reasons, disabled by default.
// TODO: this will be removed in future versions.
func addIdentifiersToSpec(schema *Schema, identifiers []string) {
	for _, identifier := range identifiers {
		found := false
		for i, p := range schema.Properties {
			if p.Name == identifier {
				// Field already exists, append to its description
				if p.Schema.Description != "" {
					schema.Properties[i].Schema.Description += " "
				}
				schema.Properties[i].Schema.Description += fmt.Sprintf("(IDENTIFIER: %s)", identifier)
				found = true
				break
			}
		}
		// If the identifier is not found, add it to the schema.
		if !found {
			schema.Properties = append(schema.Properties, Property{
				Name: identifier,
				Schema: &Schema{
					Description: fmt.Sprintf("IDENTIFIER: %s", identifier),
					Type:        []string{"string"},
				},
			})
		}
	}
}

// hasCreateVerb reports whether the resource declares a create action. Its request body is what the spec
// schema is normally derived from, so its absence is what makes a resource read-only.
func (g *OASSchemaGenerator) hasCreateVerb() bool {
	for _, verb := range g.resourceConfig.Verbs {
		if strings.EqualFold(verb.Action, ActionCreate) {
			return true
		}
	}
	return false
}

// addIdentifierSelectorsToSpec materialises the declared identifiers of a read-only resource into the spec
// as user-supplied selectors, so the user can express WHICH existing object the CR refers to.
//
// The type is taken from the get/findby response schema when the identifier appears there, so a numeric id
// stays numeric rather than being forced to string; identifiers absent from that schema fall back to
// string. An identifier that is present in neither the spec nor the response schema names a field the
// controller can never read, so it is reported as a warning rather than silently added — the resource would
// otherwise reach Ready while being unable to resolve.
func (g *OASSchemaGenerator) addIdentifierSelectorsToSpec(schema *Schema) []error {
	var warnings []error

	statusSchema, err := g.getBaseSchemaForStatus()
	if err != nil {
		// Not fatal: fall back to untyped selectors rather than failing generation outright.
		statusSchema = nil
	}

	for _, identifier := range g.resourceConfig.Identifiers {
		if slices.ContainsFunc(schema.Properties, func(p Property) bool { return p.Name == identifier }) {
			continue // already expressible (e.g. it is also a path/query parameter)
		}

		// A DOTTED identifier is a nested path, not a key containing dots. RDC reads it that way --
		// isInResource splits on "." and walks spec -> metadata -> name via NestedFieldNoCopy -- so
		// emitting a flat property literally named "metadata.name" produces a spec the controller can
		// never read: findby compares against a field that does not exist and matches nothing, silently,
		// on a resource that reports Ready (#106).
		//
		// composeStatusSchema already handles this class of value correctly with the same two helpers.
		// Diverging from it here is what created the bug, so the selector path now uses them too.
		pathSegments, perr := pathparsing.ParsePath(identifier)
		if perr != nil {
			warnings = append(warnings, SchemaGenerationError{
				Path:    fmt.Sprintf("identifiers.%s", identifier),
				Code:    CodeFieldNotFound,
				Message: fmt.Sprintf("invalid path format for identifier '%s': %v", identifier, perr),
				Got:     identifier,
			})
			continue
		}
		leaf := pathSegments[len(pathSegments)-1]

		// The wording distinguishes the two reasons a resource has no create verb, because they mean
		// different things to whoever reads the generated CRD. With no body-carrying write verb at all
		// the resource really is read-only. With an update verb, the spec is derived from ITS body
		// (#236) and the resource is adopt-then-update: the identifier still selects which object is
		// meant, but calling the resource read-only would be wrong.
		description := "SELECTOR: identifies which existing object this resource refers to. This resource declares no create verb, so this field selects an object rather than defining one."
		if g.declaresAnyAction(ActionUpdate) {
			description = "SELECTOR: identifies which existing object this resource refers to. This resource has no create verb, so it adopts an existing object and updates it; this field selects which one."
		}

		selector := &Schema{
			Type:        []string{"string"},
			Description: description,
		}

		// Resolve the declared type by walking the SAME path through the observe response, so a nested
		// identifier keeps its type instead of silently becoming a string.
		if found, typ := lookupTypeByPath(statusSchema, pathSegments); found {
			if len(typ) > 0 {
				selector.Type = typ
			}
		} else {
			warnings = append(warnings, SchemaGenerationError{
				Path: fmt.Sprintf("identifiers.%s", identifier),
				Code: CodeIdentifierNotResolvable,
				Message: fmt.Sprintf("identifier %q is not present in the get/findby response schema, so findby can never match on it; "+
					"it is exposed in the spec as a string selector, but verify it names a real field of the listed items", identifier),
				Got: identifier,
			})
		}

		g.addPropertyByPath(schema, pathSegments, Property{Name: leaf, Schema: selector})
	}

	return warnings
}

// lookupTypeByPath walks a parsed path through a schema and reports the leaf's declared type.
//
// It exists because an identifier may be nested ("metadata.name"), so checking only the top-level
// properties -- as this file did before #106 -- both misses the type and misreports the field as
// absent, firing CodeIdentifierNotResolvable for an identifier that is perfectly valid.
func lookupTypeByPath(schema *Schema, path []string) (bool, []string) {
	cur := schema
	for i, seg := range path {
		if cur == nil {
			return false, nil
		}
		var next *Schema
		for _, p := range cur.Properties {
			if p.Name == seg {
				next = p.Schema
				break
			}
		}
		if next == nil {
			return false, nil
		}
		if i == len(path)-1 {
			return true, next.Type
		}
		cur = next
	}
	return false, nil
}

// isAuthorizationHeader checks if the given parameter is an authorization header (case-insensitive).
func isAuthorizationHeader(param ParameterInfo) bool {
	return strings.EqualFold(param.In, "header") && strings.Contains(strings.ToLower(param.Name), "authorization")
}

// removeConfiguredFields removes the fields from the schema that are defined in the configurationFields list.
func (g *OASSchemaGenerator) removeConfiguredFields(schema *Schema) []error {
	if len(g.resourceConfig.ConfigurationFields) == 0 {
		return nil
	}

	var warnings []error
	for _, field := range g.resourceConfig.ConfigurationFields {
		pathSegments, err := pathparsing.ParsePath(field.FromOpenAPI.Name)
		//log.Printf("Removing configured field '%s' with path segments: %v", field.FromOpenAPI.Name, pathSegments)
		if err != nil {
			warnings = append(warnings, SchemaGenerationError{Path: "configurationFields." + field.FromOpenAPI.Name, Code: CodeFieldNotFound, Message: fmt.Sprintf("invalid path format for configured field '%s': %v", field.FromOpenAPI.Name, err)})
			continue
		}

		if !g.removeFieldAtPath(schema, pathSegments) {
			warnings = append(warnings, SchemaGenerationError{Path: "configurationFields." + field.FromOpenAPI.Name, Code: CodeFieldNotFound, Message: fmt.Sprintf("field '%s' set in configurationFields not found in schema", field.FromOpenAPI.Name)})
		}
	}
	return warnings
}

// removeExcludedSpecFields removes the fields from the schema that are defined in the `excludedSpecFields` list.
//
// requiredParameters is the set of parameters some verb REQUIRES, and an exclusion naming one is refused
// rather than honoured (#410). The reasoning is the one addParametersToSpec already states: dropping a
// required parameter leaves a kind that cannot build its own URL. The result would be generated,
// statically valid, admitted by the API server, and non-functional -- the #75 shape, arrived at from the
// author's own configuration instead of from a missing create body.
//
// THIS GUARD WAS DOCUMENTED AND NOT WIRED. The comment in addParametersToSpec said requiredParameters
// "exists to protect a field from excludedSpecFields pruning", and nothing passed it here: the set was
// produced at the top of the caller and consumed only by retainIncludedSpecFields, the includedSpecFields
// ALLOWLIST path -- which the two stanzas being mutually exclusive at admission means an excludedSpecFields
// definition never reaches. So the set did real work for the allowlist and none for the exclusion, while
// its own documentation named the exclusion.
//
// Refused rather than warned-and-skipped: a kind that cannot build its own URL cannot work at all, so a
// warning would be a note attached to something already broken. Generation failing loudly is what gives
// the author a chance to fix the definition.
func (g *OASSchemaGenerator) removeExcludedSpecFields(schema *Schema, requiredParameters map[string]bool) []error {
	// A required parameter the STATUS schema carries is satisfiable without a spec field, so excluding it
	// does not leave a kind that cannot build its URL -- and the guard below must not refuse it.
	//
	// This is the same exemption, for the same reason, that mappingSuppliedParams already gets: the guard's
	// premise is "dropping a required parameter leaves a kind that cannot build its own request URL", and
	// that premise is FALSE once something else supplies the value. addParametersToSpec states it for the
	// mapping case -- "false once a mapping supplies it, so the protection would be guarding nothing" --
	// and the argument was not carried across to status.
	//
	// It holds because rest-dynamic-controller fills request parameters from BOTH, spec first then status
	// (builder.go:170-174, "Apply values from the main resource's status"). So a vendor-assigned id placed
	// in status by additionalStatusFields reaches the URL after create or findby populates it.
	//
	// Asked of statusFieldsFor rather than re-derived: it is the function that decides what the status
	// schema is built from, so this cannot drift from the thing it is reasoning about.
	statusSatisfiable := make(map[string]bool)
	statusFields, serr := statusFieldsFor(g.resourceConfig)
	if serr != nil {
		// Generate refuses a reserved identifier before this runs; a direct caller still gets the
		// refusal rather than an empty satisfiable set (issue 1154).
		return []error{serr}
	}
	for _, f := range statusFields {
		statusSatisfiable[f] = true
	}

	if len(g.resourceConfig.ExcludedSpecFields) == 0 {
		return nil
	}

	var warnings []error
	for _, excludedField := range g.resourceConfig.ExcludedSpecFields {
		pathSegments, err := pathparsing.ParsePath(excludedField)
		//log.Printf("Removing excluded field '%s' with path segments: %v", excludedField, pathSegments)
		if err != nil {
			warnings = append(warnings, SchemaGenerationError{Path: "spec." + excludedField, Code: CodeFieldNotFound, Message: fmt.Sprintf("invalid path format for excluded field '%s': %v", excludedField, err)})
			continue
		}

		// Checked on the TOP-LEVEL name only, and deliberately: requiredParameters is keyed by parameter
		// name, and a parameter is always a top-level spec property. An exclusion of `a.b.c` cannot be
		// naming a parameter, so consulting the set for it would be comparing values from two different
		// namespaces -- and a false match there would refuse a legitimate nested exclusion.
		if len(pathSegments) == 1 && requiredParameters[pathSegments[0]] && !statusSatisfiable[pathSegments[0]] {
			warnings = append(warnings, SchemaGenerationError{
				Path: "spec." + excludedField,
				Code: CodeFieldNotFound,
				Message: fmt.Sprintf("field '%s' set in excludedSpecFields is a REQUIRED parameter of this "+
					"resource's verbs: excluding it would leave a kind that cannot build its own request "+
					"URL. Remove it from excludedSpecFields, or supply it with a request-direction "+
					"fieldMapping, which omits it from the spec without breaking the URL", excludedField),
			})
			continue
		}

		if !g.removeFieldAtPath(schema, pathSegments) {
			// NOT FOUND BECAUSE A MAPPING ALREADY REMOVED IT IS NOT AN AUTHORING ERROR (#484).
			//
			// A request-direction fieldMapping omits its parameter from the spec entirely. So an author who
			// both maps a server-assigned identifier AND excludes it -- which is the documented way to keep
			// one out of the spec, and the two declarations are meant to coexist -- gets this warning for a
			// correct configuration. The exclusion IS inert; it is inert because the mapping did the job.
			//
			// THE SUPPRESSION DOES NOT DEPEND ON IMMUTABILITY, and this paragraph used to say it did.
			// It read: "AND THE AUTHOR CANNOT ACT ON IT. ExcludedSpecFields carries `self == oldSelf`, so
			// the entry is immutable once the CRD exists" -- a permanent message with no action behind it.
			// #666 unfroze excludedSpecFields in 0.72.0, so an author CAN now remove the entry, and that
			// sentence is false.
			//
			// THAT IS NOT A REASON TO RE-ENABLE THE WARNING. The reason above is sufficient on its own:
			// the configuration is CORRECT, the two declarations are meant to coexist, and the exclusion is
			// inert because the mapping already did the job. Warning about a correct configuration is the
			// defect #484 fixed, whether or not the author could act on the message.
			//
			// THE SUPPRESSION ALREADY EXISTED IN THE OTHER DIRECTION, which is what makes this a defect
			// rather than a trade-off: the mapping-removal warning is suppressed when excludedSpecFields
			// names the field, on the reasoning that the entry is the author's acknowledgement. The overlap
			// was treated as acknowledgement when deciding whether to warn about the MAPPING and as an
			// error when deciding whether to warn about the EXCLUSION.
			//
			// anySupplier, not suppliesFor: excludedSpecFields is a RESOURCE-level list, so the question is
			// whether any verb supplies the field, not whether a particular one does.
			//
			// A SECOND CALL TO mappingSuppliedParams IS SAFE HERE. It is a pure function of
			// g.resourceConfig.Verbs, the same input addParametersToSpec passes it, so the two cannot
			// disagree -- unlike two implementations of the same rule, which is the drift this repo guards
			// against elsewhere.
			if _, supplied := mappingSuppliedParams(g.resourceConfig.Verbs).anySupplier(pathSegments[len(pathSegments)-1]); supplied && len(pathSegments) == 1 {
				continue
			}
			warnings = append(warnings, SchemaGenerationError{Path: "spec." + excludedField, Code: CodeFieldNotFound, Message: fmt.Sprintf("field '%s' set in excludedSpecFields not found in schema", excludedField)})
		}
	}
	return warnings
}

// removeFieldAtPath is the entry point for removing a nested field from a schema.
// It sets up a recursion guard and calls the recursive implementation.
func (g *OASSchemaGenerator) removeFieldAtPath(schema *Schema, fields []string) bool {
	guard := safety.NewRecursionGuard(g.generatorConfig.MaxRecursionDepth, g.generatorConfig.MaxRecursionNodes, g.generatorConfig.RecursionTimeout)
	ctx, cancel := guard.WithContext()
	defer cancel()

	return g.removeFieldAtPathRec(ctx, schema, fields, guard, 0)
}

// removeFieldAtPathRec recursively traverses the schema and removes the specified nested field represented by the fields slice.
func (g *OASSchemaGenerator) removeFieldAtPathRec(ctx context.Context, schema *Schema, fields []string, guard *safety.RecursionGuard, depth int) bool {
	if schema == nil || len(fields) == 0 {
		return false
	}

	if err := guard.Check(ctx, depth); err != nil {
		return false
	}

	fieldName := fields[0]
	//log.Printf("At depth %d, looking for field '%s' in schema", depth, fieldName)
	remainingFields := fields[1:]
	//log.Printf("Remaining fields to process: %v", remainingFields)

	propIndex := -1
	for i, prop := range schema.Properties {
		if prop.Name == fieldName {
			propIndex = i
			break
		}
	}

	if propIndex == -1 {
		return false // Property not found at this level
	}

	// If there are more segments, recurse into the child schema.
	if len(remainingFields) > 0 {
		return g.removeFieldAtPathRec(ctx, schema.Properties[propIndex].Schema, remainingFields, guard, depth+1)
	}

	// --- Field found at the current level, and it's the target to remove ---

	// Remove the property from the Properties slice.
	//log.Printf("Removing field '%s' from schema at depth %d", fieldName, depth)
	schema.Properties = append(schema.Properties[:propIndex], schema.Properties[propIndex+1:]...)
	if len(schema.Properties) == 0 {
		schema.Properties = []Property{} // Ensure it's an empty slice, not nil
	}

	// Remove the field name from the Required slice, if it exists.
	reqIndex := -1
	for i, req := range schema.Required {
		if req == fieldName {
			reqIndex = i
			break
		}
	}
	if reqIndex != -1 {
		//log.Printf("Removing field '%s' from required fields at depth %d", fieldName, depth)
		schema.Required = append(schema.Required[:reqIndex], schema.Required[reqIndex+1:]...)
		if len(schema.Required) == 0 {
			schema.Required = []string{} // Ensure it's an empty slice, not nil
		}
	}

	//log.Printf("Field '%s' successfully removed", fieldName)

	return true // Field was found and removed.
}

// dropResolverSuppliedRequired removes, from the schema's required list, every name that a
// request-direction fieldMapping resolver supplies.
//
// Only `inBody` entries are considered. A resolver on inPath/inQuery addresses a URL rather than a spec
// property, so there is nothing in `required` that legitimately corresponds to it, and matching such an
// entry by name could unrequire an unrelated field that merely shares it.
//
// The property itself stays in the schema: the API still accepts the field, a CR may still set it (an
// explicitly supplied value is what a dependentLookup's `when` guard exists to honour), and removing the
// property would also remove the thing the mapping is anchored on.
// mappingSuppliedParams returns the PARAMETER names whose value a request-direction fieldMapping supplies,
// so they are not demanded of the author.
//
// This is #246's rule for parameters. That fix established the principle for resolver-supplied BODY fields:
//
//	"A body field a RESOLVER supplies must not be required of the user [...] requiring it forces the author
//	 to write a value that is then overwritten."
//
// It was never extended to parameters, so every path parameter stayed a required top-level spec field named
// after the PARAMETER, regardless of what the mapping said. For a parameter mapped from status.* that is not
// merely redundant, it is IMPOSSIBLE to satisfy: the vendor assigns the id at create and the controller
// reads it back, so the author cannot supply a value that does not exist yet, and the kind is uncreatable.
// Measured on five generated CRDs, five for five (#325).
//
// A mapping from spec.* -- e.g. inCustomResource: spec.keypair.name for path parameter {name} -- is the
// milder case: the value IS author-supplied, just at another path, and the flat duplicate is redundant
// rather than unsatisfiable. Both are suppressed; only one was fatal.
//
// EXCEPT when "another path" is the SAME path. `inCustomResource: spec.node_id` for path parameter
// {node_id} names the very property suppressing the parameter would delete, so the rule removes its own
// source and the kind cannot execute that verb at all: the mapping then reads a property that is not in
// the CRD, finds nothing, and skips silently, leaving the literal {node_id} to be refused downstream with
// "unresolved path parameter(s)". Measured on a consumer's NodeProvision and NodePower (#419).
//
// So a self-referential source is NOT suppressed. That is narrower than it looks and deliberately so:
// `spec.keypair.name` for {name} is still suppressed, because the author does supply a different property.
// Only the exact top-level `spec.<parameter name>` is exempt.
//
// Narrowing here rather than adding a containment check elsewhere is the point. A check written over ALL
// mappings would also reach a dependentLookup's `parameters`, where reading `spec.owner` for {owner} is
// the designed behaviour -- a consumer has exactly that, with `owner` and `repo` required, working today.
// Broadening the matching would delete those and reproduce this bug in a kind that is currently correct.
//
// InPath and InQuery are the request-direction destinations that address a parameter. InBody is #246's
// territory and is left to dropResolverSuppliedRequired, which runs before this and prunes the request
// body's own `required` -- the two must not overlap, because that function's doc comment is explicit that
// pruning a PARAMETER afterwards would silently unrequire one that merely shares a name with a
// resolver-supplied body field.
// suppliedParams answers two different questions that were previously conflated into one map keyed by
// parameter name: WHETHER a parameter is mapping-supplied at all, and BY WHICH VERBS (#457).
//
// The old shape could only answer the first, so a fieldMapping on `update` exempted the parameter for
// `get` as well -- and `get`, which has no mapping and now no spec field either, had nothing to build its
// URL from. The map knew the declaring verb all along; it was used for the message and never for scoping.
type suppliedParams struct {
	// firstBy keeps the FIRST declaration per name, which is what the warning message names. Stable across
	// renders by uniqueParams' own first-seen rule, so the message does not depend on verbsDescription order.
	firstBy map[string]mappingSource
	// byAction records every verb that supplies each name. This is what scoping reads.
	byAction map[string]map[string]bool
}

// suppliesFor reports whether THIS verb supplies this parameter, which is the only question the exemption
// may ask. A parameter supplied by some other verb is still this verb's to take from spec.
func (sp suppliedParams) suppliesFor(action, name string) (mappingSource, bool) {
	if sp.byAction[name] == nil || !sp.byAction[name][action] {
		return mappingSource{}, false
	}
	return sp.firstBy[name], true
}

// anySupplier reports whether any verb supplies this parameter, regardless of which.
func (sp suppliedParams) anySupplier(name string) (mappingSource, bool) {
	src, ok := sp.firstBy[name]
	return src, ok
}

func mappingSuppliedParams(verbs []Verb) suppliedParams {
	supplied := map[string]mappingSource{}
	byAction := map[string]map[string]bool{}
	note := func(name, action string) {
		if byAction[name] == nil {
			byAction[name] = map[string]bool{}
		}
		byAction[name][action] = true
	}
	for _, verb := range verbs {
		for _, m := range verb.FieldMapping {
			// A request-direction entry supplies its parameter either from a CR path or from a RESOLVER.
			//
			// The original enumeration here named two cases and believed them exhaustive -- "a
			// response-direction mapping (inResponse -> inCustomResource) or malformed" -- and a third
			// exists: an entry whose value comes from a `dependentLookup` names no CR field at all. It
			// does supply the parameter; it just does not read it from the resource. So the parameter
			// stayed a REQUIRED top-level spec field that the author cannot meaningfully set, and the
			// only escape was excludedSpecFields, which is immutable once the CRD exists and warns only
			// when it matches nothing (#555).
			//
			// CONDITIONAL RESOLVERS ARE DELIBERATELY NOT INCLUDED. A `when` guard means the mapping is
			// skipped when the guard does not hold -- the API contract is explicit that then "no Secret
			// is read and nothing is written to the request" -- so in that case the AUTHOR is the
			// supplier. Omitting the property would leave the guard-false case with no way to provide
			// the value, turning a merely-redundant required field into an unsatisfiable kind. That is
			// the #419 shape (a rule removing its own source) arriving from a different direction, and
			// the guard's path is a separate read that may name any property, so "the guard does not
			// point at this parameter" does not make omission safe either.
			//
			// A conditional resolver's parameter therefore keeps today's behaviour: present and
			// required. That is wrong in the milder way -- the author CAN satisfy it -- and un-requiring
			// it without omitting it is a separate change with its own predicate.
			resolverSupplies := m.ResolverType != "" && !m.ResolverHasWhen
			if m.InCustomResource == "" && !resolverSupplies {
				continue
			}
			// FIRST declaration wins the attribution, matching uniqueParams' own first-seen rule, so the
			// warning names a stable verb across renders rather than whichever one verbsDescription
			// happens to list last.
			// THE SELF-REFERENTIAL EXEMPTION DOES NOT APPLY TO A RESOLVER, and that is its own reasoning
			// rather than a convenience. #419 exempts `inCustomResource: spec.node_id` for {node_id}
			// because suppressing the parameter would delete the very property the mapping READS, leaving
			// the mapping to find nothing. A resolver does not read that property -- measured in the
			// controller: a secretRef reads NameFromCustomResource/KeyFromCustomResource and a
			// dependentLookup reads lookupValues[name], and m.InCustomResource appears there only inside
			// error-message labels. So there is no source to destroy, and the exemption's premise is
			// absent.
			exempt := func(param string) bool {
				return m.ResolverType == "" && selfReferentialSpecSource(m.InCustomResource, param)
			}
			src := func(in string) mappingSource {
				if resolverSupplies && m.InCustomResource == "" {
					return mappingSource{action: verb.Action, in: in, resolver: m.ResolverType}
				}
				return mappingSource{action: verb.Action, in: in, from: m.InCustomResource}
			}
			if m.InPath != "" && !exempt(m.InPath) {
				k := boundParameterName(m.InPath)
				if _, seen := supplied[k]; !seen {
					supplied[k] = src("path")
				}
				note(k, verb.Action)
			}
			if m.InQuery != "" && !exempt(m.InQuery) {
				k := boundParameterName(m.InQuery)
				if _, seen := supplied[k]; !seen {
					supplied[k] = src("query")
				}
				note(k, verb.Action)
			}
		}
	}
	return suppliedParams{firstBy: supplied, byAction: byAction}
}

// boundParameterName returns the PARAMETER NAME a mapping value binds, which is not always the string the
// author wrote (#514).
//
// A parameter whose name contains a dot has to be bracket-escaped, because an unescaped dot would be read
// as a path separator:
//
//	inQuery: '["searchCriteria.sourceRefName"]'
//
// The supplied map was keyed on that raw string while suppliesFor looks it up by the OAS parameter's name,
// so the two could never match: the exemption never fired, and the parameter appeared as a spec field
// alongside the one the author meant to expose. Both the firstBy map and the byAction map have to carry the
// normalised key, because suppliesFor consults BOTH -- normalising one of them would leave the lookup
// failing in exactly the same way for a different reason.
//
// THE COMPARISON IS ASYMMETRIC, deliberately. A parameter name is ATOMIC; a mapping value is a PATH. So a
// mapping value is treated as a name only when it parses to exactly one segment:
//
//	["searchCriteria.sourceRefName"]   -> one segment -> the name is searchCriteria.sourceRefName
//	pullRequestId                      -> one segment -> unchanged
//	searchCriteria.sourceRefName       -> TWO segments -> raw string, as before
//
// The third case is the one worth being careful about. A dotted name written WITHOUT brackets is ambiguous
// -- it could be a nested path or an escaped-badly parameter name -- and guessing would make the fix
// change behaviour for definitions that work today. The raw string is what those have always used.
//
// An unparseable value also falls back to the raw string, so this can only ever turn a non-match into a
// match, never the reverse.
func boundParameterName(mappingValue string) string {
	segs, err := pathparsing.ParsePath(mappingValue)
	if err != nil || len(segs) != 1 {
		return mappingValue
	}
	return segs[0]
}

// selfReferentialSpecSource reports whether a request-direction mapping reads from the exact top-level
// spec property that suppressing its parameter would delete.
//
// Exact match only, and the two near misses are the reason. `spec.keypair.name` for parameter {name} is a
// DIFFERENT property the author really does supply, so suppressing {name} is correct and this must return
// false. `status.node_id` for {node_id} is the case the suppression exists for -- the vendor assigns the
// value and the author cannot supply it -- so this must return false there too, and does, because the
// prefix is not "spec.".
//
// Returning false for an empty parameter name is not a guard against a caller mistake but a statement
// that "" names no property: `spec.` alone cannot be self-referential.
func selfReferentialSpecSource(inCustomResource, param string) bool {
	if param == "" {
		return false
	}
	return inCustomResource == "spec."+param
}

// mappingRemovalMessage is the text for a parameter omitted from the spec because a request-direction
// fieldMapping supplies it (#409).
//
// EXTRACTED rather than built inline, so a test asserts the shipped string instead of a reimplementation
// of it: a test that rebuilds the message passes whatever the real one says, which is the failure where a
// rule and the artifact it produces are each verified alone and never against each other.
func mappingRemovalMessage(param string, src mappingSource) string {
	supplier := fmt.Sprintf("from %q", src.from)
	if src.resolver != "" {
		supplier = fmt.Sprintf("supplied by its %s resolver", src.resolver)
	}
	return fmt.Sprintf("parameter %q is omitted from the generated spec because verb %q supplies it with a "+
		"request-direction fieldMapping (in%s, %s), so it is not the author's to set. If a CR "+
		"previously set %q, that value is now pruned by the API server rather than rejected. Remove it "+
		"from the CR, or remove the fieldMapping if the author should supply it",
		param, src.action, strings.ToUpper(src.in[:1])+src.in[1:], supplier, param)
}

// mappingSource records WHICH mapping suppressed a parameter, so the warning can name the verb and the CR
// path rather than only the property. A warning that says a field was removed and not by what sends the
// author to read every verb's fieldMapping to find out (#409).
type mappingSource struct {
	action string
	in     string // "path" or "query"
	from   string // the inCustomResource path the value is taken from; "" when resolver != ""
	// resolver is the resolver KIND that supplies the value ("dependentLookup"), or "" when the value
	// comes from a CR path. Exactly one of from/resolver is set.
	//
	// It exists because the warning has to say where the value comes from, and a resolver-supplied entry
	// has NO CR path to name -- `from ""` would read as a mapping with an empty source, which is a
	// different and worse thing to tell an author than "a resolver supplies it" (#555).
	resolver string
}

func dropResolverSuppliedRequired(schema *Schema, verbs []Verb) {
	if schema == nil || len(schema.Required) == 0 {
		return
	}

	supplied := map[string]bool{}
	for _, verb := range verbs {
		for _, m := range verb.FieldMapping {
			if m.ResolverType == "" || m.InBody == "" {
				continue
			}
			supplied[m.InBody] = true
		}
	}
	if len(supplied) == 0 {
		return
	}

	kept := make([]string, 0, len(schema.Required))
	for _, name := range schema.Required {
		if supplied[name] {
			continue
		}
		kept = append(kept, name)
	}
	schema.Required = kept
}

// validatePatterns compiles every `pattern` in the schema with Go's regexp and REMOVES the ones that do
// not compile, reporting each as a warning.
//
// Kubernetes compiles a CRD's patterns as RE2; OpenAPI specifies ECMA-262. Most patterns are identical
// under both, but not all: backreferences and lookahead are valid ECMA and rejected by RE2. Emitting one
// of those produces a CustomResourceDefinition the API server refuses outright -- so the resource does
// not merely lose a constraint, the whole CRD fails to install, exactly as an over-budget CEL rule does.
//
// Dropping the pattern and warning is therefore the conservative choice in the real sense: the resource
// loses one constraint it was never going to get, instead of the install losing the resource. The warning
// names the path so the author can rewrite it RE2-compatibly.
func validatePatterns(schema *Schema, path string) []error {
	if schema == nil {
		return nil
	}

	var warnings []error

	if schema.Pattern != "" {
		if _, err := regexp.Compile(schema.Pattern); err != nil {
			warnings = append(warnings, SchemaGenerationError{
				Path:    path,
				Code:    CodeFieldNotFound,
				Message: fmt.Sprintf("pattern %q at %s is not a valid RE2 expression and was dropped: %v. Kubernetes compiles CRD patterns as RE2 while OpenAPI specifies ECMA-262, so constructs such as backreferences and lookahead are rejected; emitting it would make the API server refuse the entire CustomResourceDefinition", schema.Pattern, path, err),
				Got:     schema.Pattern,
			})
			schema.Pattern = ""
		}
	}

	for _, p := range schema.Properties {
		warnings = append(warnings, validatePatterns(p.Schema, path+"."+p.Name)...)
	}
	warnings = append(warnings, validatePatterns(schema.Items, path+"[]")...)
	for i, a := range schema.AllOf {
		warnings = append(warnings, validatePatterns(a, fmt.Sprintf("%s.allOf[%d]", path, i))...)
	}
	for i, a := range schema.OneOf {
		warnings = append(warnings, validatePatterns(a, fmt.Sprintf("%s.oneOf[%d]", path, i))...)
	}
	for i, a := range schema.AnyOf {
		warnings = append(warnings, validatePatterns(a, fmt.Sprintf("%s.anyOf[%d]", path, i))...)
	}
	if schema.AdditionalProperties != nil {
		warnings = append(warnings, validatePatterns(schema.AdditionalProperties.Schema, path+".additionalProperties")...)
	}

	return warnings
}
