package oas2jsonschema

import (
	"fmt"
)

// OASSchemaGenerator orchestrates the generation of CRD schemas from an OpenAPI document.
type OASSchemaGenerator struct {
	generatorConfig *GeneratorConfig
	resourceConfig  *ResourceConfig
	// docs resolves which document each verb's path belongs to. While #108 is unimplemented it holds a
	// single document and every verb resolves to it.
	//
	// The ONLY document field. An earlier revision of this seam kept `doc` alongside it for the
	// resource-level reads, and the two promptly disagreed: tests construct this struct literally, so
	// `docs` was nil while `doc` was set, and the nil-safe For() returned nil rather than panicking --
	// which moved the panic one line later into FindPath. Two fields that must agree is the same shape
	// that produced the 0.28.0 readiness loop. Resource-level reads go through doc() below.
	docs *DocumentSet
	// skippedSecuritySchemes records security schemes the generator could not express, populated during
	// configuration-schema generation. Surfaced by the caller as a warning and a condition: a resource whose
	// only scheme was skipped has no way to authenticate, and today that is discovered via 401s.
	skippedSecuritySchemes []string
}

// doc is the document named by spec.oasPath, for the reads that are a property of the RESOURCE rather
// than of one verb: the security schemes and the CRD version.
//
// Use docFor instead wherever a VERB's path is being resolved. Those two reads look identical at the
// call site and mean different things, which is how three of them came to use this one by mistake.
func (g *OASSchemaGenerator) doc() OASDocument { return g.docs.Default() }

// docFor is the document a VERB's path must be resolved against: its own, when it overrode spec.oasPath,
// and the default otherwise.
//
// Every lookup of the form `FindPath(verb.Path)` has to go through here. The seam commit claimed
// ExtractSchemaForAction was the only such expression; it was not, and the three that kept reading the
// default document silently resolved an overriding verb against the wrong one -- or, for a path present
// only in the override document, failed with "path not found" while the path plainly existed where the
// verb said it was.
func (g *OASSchemaGenerator) docFor(action string) OASDocument { return g.docs.For(action) }

// SkippedSecuritySchemes returns the security schemes that could not be generated, as
// "<name> (type: <type>, in: <in>)". Empty unless GenerateConfigurationSchema has run.
func (g *OASSchemaGenerator) SkippedSecuritySchemes() []string { return g.skippedSecuritySchemes }

// NewOASSchemaGenerator creates a new, configured OASSchemaGenerator.
func NewOASSchemaGenerator(doc OASDocument, config *GeneratorConfig, resourceConfig *ResourceConfig) *OASSchemaGenerator {
	return NewOASSchemaGeneratorFromSet(NewDocumentSet(doc), config, resourceConfig)
}

// NewOASSchemaGeneratorFromSet is the form that takes a document set directly.
//
// Kept alongside the single-document constructor so the many existing callers and tests are untouched by
// the seam: they pass one document, it becomes a set of one, and nothing about their behaviour changes.
func NewOASSchemaGeneratorFromSet(docs *DocumentSet, config *GeneratorConfig, resourceConfig *ResourceConfig) *OASSchemaGenerator {
	return &OASSchemaGenerator{
		generatorConfig: config,
		resourceConfig:  resourceConfig,
		docs:            docs,
	}
}

// Generate orchestrates the full schema (spec + status) generation process along with configuration schema if needed.
func (g *OASSchemaGenerator) Generate() (*GenerationResult, error) {
	var generationWarnings []error

	// A secretRef resolver aimed at a path or query parameter would put the Secret's value in the request
	// URL. Refused outright, and FIRST: it is a property of the declaration alone, needs no schema, and
	// there is no version of this definition worth generating. See refuseSecretRefInURL for why this is
	// fatal where the sibling misconfigurations above are warnings (#555).
	if err := g.refuseSecretRefInURL(); err != nil {
		return nil, err
	}

	// A reserved IDENTIFIER (conditions, observedGeneration) is refused, and FIRST, for the same reason:
	// it is a property of the declaration alone. It must be fatal here rather than left to
	// BuildStatusSchema, whose failure is downgraded to a warning below -- and a kind generated without
	// its identifier serves and can never match (issue 1154). The additionalStatusFields counterpart is
	// dropped and reported, not refused; see StatusFieldsOf.
	if _, err := statusFieldsFor(g.resourceConfig); err != nil {
		return nil, err
	}

	// Generate Spec Schema
	specSchema, warnings, err := g.BuildSpecSchema()
	if err != nil {
		// Fatal error
		return nil, fmt.Errorf("failed to generate spec schema: %w", err)
	}
	generationWarnings = append(generationWarnings, warnings...)

	// Generate Status Schema
	statusSchema, warnings, err := g.BuildStatusSchema()
	if err != nil {
		// A failure to generate status schema is currently not considered a fatal error for compatibility reasons
		generationWarnings = append(generationWarnings, WithCode(CodeStatusSchemaGenerationFailed, fmt.Errorf("failed to generate status schema: %w", err)))
	}
	generationWarnings = append(generationWarnings, warnings...)

	// A findby that can adopt the WRONG object because the resource never said which identifiers must
	// match. Non-fatal by decision: the alternative is flipping a released default under existing
	// resources, which is the more dangerous of the two changes (#444).
	if w := g.warnIdentifiersMatchPolicyOmitted(); w != nil {
		generationWarnings = append(generationWarnings, w)
	}

	// A findby query parameter that is no longer auto-filled from a field of the same name and that nothing
	// supplies explicitly (issue 1090). Non-fatal: the request is still valid, it just omits a filter.
	generationWarnings = append(generationWarnings, g.warnFindByQueryParametersUnmapped()...)

	// A configurationFields entry that resolves against none of its actions is omitted from the
	// generated Configuration CRD, and used to be omitted silently (#828). Non-fatal here because the
	// refusal is a separate decision; this is the diagnostic that was missing, and it names the cause
	// per action rather than the fact.
	generationWarnings = append(generationWarnings, g.warnConfigurationFieldsUnresolved()...)

	// A parameter declared `required: true` whose only value source is an OAS `default`. Accepted at
	// generation today and then fails EVERY call, because rest-dynamic-controller enforces `required` at
	// request construction and never consults `default` (#305).
	generationWarnings = append(generationWarnings, g.warnRequiredParameterWithUnreachableDefault()...)

	// An identifier the findby response does not carry. Unlike the policy warning above this one is
	// emitted for EVERY kind declaring findby, because matching is not conditional on the absence of a
	// create verb -- which is exactly the guard that made the existing resolvability warning unreachable
	// for most kinds (#445).
	// ONE verdict, BOTH directions. These two diagnostics are opposites -- one suppresses for the
	// action-only shape, the other fires only for it -- and computing the matchability twice would
	// let them drift apart. Issue 627 was the cost of exactly that: one function stamping three
	// values while comparing one of them.
	matchabilityVerdict := g.matchability()
	generationWarnings = append(generationWarnings, g.warnIdentifiersMissingFromFindByResponse(matchabilityVerdict)...)
	generationWarnings = append(generationWarnings, g.warnCreateUnreachableForActionOnlyKind(matchabilityVerdict)...)

	// A dotted status field whose first segment names a request parameter (#463). Reported here rather
	// than from the spec builder because it is a property of the STATUS declaration against the verbs,
	// and neither builder owns both.
	generationWarnings = append(generationWarnings, g.warnDottedStatusFieldShadowsParameter(specSchema)...)

	// A pageNumber block with no end signal, which the controller refuses to walk (issue 1242).
	generationWarnings = append(generationWarnings, g.warnPageNumberWithoutEndSignal()...)

	// An offsetLimit block with no stop rule, or with both, which the controller refuses to build (1240).
	generationWarnings = append(generationWarnings, g.warnOffsetLimitWithoutStopRule()...)

	// A findby with NO pagination block against an operation whose own parameters say the collection is
	// paged: one page is read and the reconciler duplicates anything past it (issue 1240).
	generationWarnings = append(generationWarnings, g.warnFindByPaginationNotDeclared()...)

	// A collecting get -- a 'get' that declares pagination (issue 1379) -- that cannot be walked: no
	// itemsPath to read the pages from and write the join back to, or a continuationToken walk with no
	// bound. Both are checked here rather than in the CRD; see collecting_get.go for why.
	generationWarnings = append(generationWarnings, g.warnCollectingGetWithoutItemsPath()...)
	generationWarnings = append(generationWarnings, g.warnCollectingGetWithoutMaxPages()...)

	// An observe addressed only by a status field the create response populates: unrecoverable if the
	// status write after a successful create fails (issue 1184).
	generationWarnings = append(generationWarnings, g.warnObserveAddressedByCreatePopulatedStatus(specSchema)...)

	// The spec mirror: an observe addressed by a spec field the update also changes, so the edit makes
	// the observe find nothing and the update is never reached (issue 1183).
	generationWarnings = append(generationWarnings, g.warnObserveAddressedByUpdatedField(specSchema)...)

	// The shape 1183 excludes: addressed by the update's own field, with no findby on a stable key to get
	// back to the object if that field changes (issue 1192).
	generationWarnings = append(generationWarnings, g.warnObserveAddressedWithoutRecoveryRoute(specSchema)...)

	// A top-level spec field the update operation has no destination for: served on the CR, never sent
	// (issue 1213). Needs the finished spec, so it sits with the other spec-reading checks.
	generationWarnings = append(generationWarnings, g.warnSpecFieldNotSendableByUpdate(specSchema)...)

	// A request-direction fieldMapping whose inCustomResource names nothing the CR will carry (#458).
	// Reported here, after BOTH schemas exist, because the source may be rooted at spec or at status and
	// neither builder owns both -- the same reason the shadow check above sits here.
	generationWarnings = append(generationWarnings, g.warnUnresolvableMappingSource(specSchema, statusSchema)...)

	generationWarnings = append(generationWarnings, g.warnReservedStatusSchemaFieldDropped()...)

	// Validate Status Schema
	validationWarnings := ValidateSchemasFor(g.docs, g.resourceConfig.Verbs, g.generatorConfig, g.resourceConfig.Identifiers)

	// Generate Configuration Schema if needed
	var configurationSchema []byte
	if len(g.resourceConfig.ConfigurationFields) > 0 || len(g.doc().SecuritySchemes()) > 0 {
		var err error
		configurationSchema, err = g.BuildConfigurationSchema()
		if err != nil {
			// Fatal error since configuration schema is required in these cases
			return nil, fmt.Errorf("failed to generate configuration schema: %w", err)
		}
	}

	// Annotate schemas to disambiguate duplicate field names.
	// This is necessary due to the underlying tool for generating CRDs.
	//finalSpec, finalStatus, err := annotateSchemas(specSchema, statusSchema, "x-crdgen-identifier-name")
	//if err != nil {
	//	return nil, fmt.Errorf("failed to annotate schemas with 'x-crdgen-identifier-name': %w", err)
	//}
	//
	//// Annotate configuration schema if exists, to disambiguate duplicate field names.
	//// This is necessary due to the underlying tool for generating CRDs.
	//var finalConfig []byte
	//if len(configurationSchema) > 0 {
	//	var err error
	//	finalConfig, _, err = annotateSchemas(configurationSchema, nil, "x-crdgen-identifier-name")
	//	if err != nil {
	//		return nil, fmt.Errorf("failed to annotate configuration schema with 'x-crdgen-identifier-name': %w", err)
	//	}
	//}

	// TODO: consider to log the generated spec schema for debugging purposes (we need the logger setup)
	//log.Print("======= Final Spec Schema =======")
	//log.Print(string(specSchema))
	//log.Print("======= End Spec Schema =======")

	// TODO: consider to log the generated status schema for debugging purposes (we need the logger setup)
	//log.Print("======= Final Status Schema  =======")
	//log.Print(string(statusSchema))
	//log.Print("======= End Status Schema =======")

	// TODO: consider to log the generated configuration schema for debugging purposes (we need the logger setup)
	//log.Print("Final configuration schema")
	//if configurationSchema != nil {
	//	log.Print(string(configurationSchema))
	//}
	//log.Print("======= End Configuration Schema =======")

	return &GenerationResult{
		SpecSchema:             specSchema,
		StatusSchema:           statusSchema,
		ConfigurationSchema:    configurationSchema,
		GenerationWarnings:     generationWarnings,
		SkippedSecuritySchemes: g.skippedSecuritySchemes,
		ValidationWarnings:     validationWarnings,
	}, nil
}
