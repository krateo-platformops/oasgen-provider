package oas2jsonschema

import (
	"errors"
	"fmt"
)

// ParserErrorCode defines the type for parser-specific error codes.
type ParserErrorCode string

const (
	// CodeDocumentCreationError indicates an error when creating a new document from content.
	CodeDocumentCreationError ParserErrorCode = "DocumentCreationError"
	// CodeModelBuildError indicates an error when building the V3 model from the document.
	CodeModelBuildError ParserErrorCode = "ModelBuildError"
	// CodeModelResolutionError indicates an error when resolving references within the model.
	CodeModelResolutionError ParserErrorCode = "ModelResolutionError"
)

// ParserError represents a structured error from the OAS parser.
type ParserError struct {
	// Code is the machine-readable error code.
	Code ParserErrorCode
	// Message is the human-readable error message.
	Message string
	// Err is the underlying error, if any.
	Err error
}

// Error implements the error interface.
func (e ParserError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("parser error [%s]: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("parser error [%s]: %s", e.Code, e.Message)
}

// Unwrap provides compatibility for Go's errors.Is and errors.As.
func (e ParserError) Unwrap() error {
	return e.Err
}

// --------------------------------------------------------------------------------------------

// GenerationCode defines a machine-readable code for the type of generation warning.
type GenerationCode string

const (
	// CodeDuplicateParameter indicates that two verbs resolving to the SAME OAS document declare the
	// same parameter with schemas that DISAGREE. NON-FATAL: generation continues. The declarations are
	// merged into one spec field and first-wins decides it by the order of verbsDescription, so the
	// message names the verb whose definition is in effect. A parameter repeated with an identical schema
	// across verbs (an `id` path parameter on get, update and delete) is normal and is not reported, and
	// the cross-document disagreement stays the fatal CodeCrossDocumentParameterConflict.
	CodeDuplicateParameter GenerationCode = "DuplicateParameter"
	// CodePathNotFound indicates that a path specified in the RestDefinition was not found in the OpenAPI spec.
	CodePathNotFound GenerationCode = "PathNotFound"
	// CodeStatusFieldNotFound indicates that a status field was not found in the response schema.
	CodeStatusFieldNotFound GenerationCode = "StatusFieldNotFound"
	// CodeLookupNotFound indicates that a dependentLookup resolver names a lookup the resource does not
	// declare. It is a generation-time code rather than a CRD validation because the check cannot be
	// expressed as CEL within the apiserver's rule cost budget; see ValidateDependentLookups.
	CodeLookupNotFound GenerationCode = "LookupNotFound"
	// CodeLookupPathNotFound indicates that a dependentLookup's path does not exist under its method in the
	// lookup's own document (its oasPath when set, otherwise spec.oasPath). Distinct from
	// CodeLookupNotFound, which is about a resolver naming an undeclared lookup. It is generation-time
	// rather than CRD validation for the same cost-budget reason; see ValidateLookupPaths.
	CodeLookupPathNotFound GenerationCode = "LookupPathNotFound"
	// CodeNoRootSchema indicates that no base schema could be found for the spec.
	CodeNoRootSchema GenerationCode = "NoRootSchema"
	// CodeNoStatusSchema indicates that no schema could be found for the status.
	CodeNoStatusSchema GenerationCode = "NoStatusSchema"
	// CodeFieldNotFound indicates that a field was not found in the schema.
	CodeFieldNotFound GenerationCode = "FieldNotFound"
	// CodeParameterOmittedByMapping indicates that a parameter is omitted from the generated spec because a
	// request-direction fieldMapping supplies it. This is an EXPECTED steady state, not a defect: the
	// parameter is genuinely not the author's to set. It has its own code so a consumer keying on
	// CodeFieldNotFound is not handed a by-design condition alongside real defects.
	CodeParameterOmittedByMapping GenerationCode = "ParameterOmittedByMapping"

	// CodeStatusFieldShadowsParameter: a DOTTED status field whose first segment names a request
	// parameter, so the status renders an object where the request needs a scalar. See
	// status_field_parameter_shadow.go.
	CodeStatusFieldShadowsParameter GenerationCode = "StatusFieldShadowsParameter"
	// CodeIdentifierNotResolvable indicates that a declared identifier names no field the controller can
	// ever read: it is absent from the generated spec AND from the response schema that populates status.
	// findby compares each listed item against the CR, so an identifier that exists in neither place can
	// never match, and the resource is generated, admitted, and non-functional.
	CodeIdentifierNotResolvable GenerationCode = "IdentifierNotResolvable"
	// CodeCrossDocumentParameterConflict indicates that two verbs resolving to DIFFERENT OAS documents
	// declare the same parameter name with structurally different schemas (#108).
	//
	// Parameters are merged across every verb into one spec, deduplicated by name, first verb wins. Within
	// one document that is harmless -- a path parameter repeated across verbs is the same parameter. Across
	// two documents it is a silent choice between two definitions that disagree, made by verb ORDER, and
	// the losing verb then sends a value shaped for the other document's contract.
	CodeCrossDocumentParameterConflict GenerationCode = "CrossDocumentParameterConflict"
	// CodeIncludedFieldNotFound indicates that an includedSpecFields entry names a field the generated
	// schema does not have. Fatal, unlike the excludedSpecFields equivalent: a typo in an allowlist
	// silently leaves a field OUT, which is invisible, where a typo in a blocklist leaves it IN.
	CodeIncludedFieldNotFound GenerationCode = "IncludedFieldNotFound"
	// CodeIdentifiersMatchPolicyOmitted indicates that a findby whose response can carry more than one
	// item declares two or more identifiers and no identifiersMatchPolicy, so the OR default applies and
	// the FIRST item matching ANY ONE identifier is adopted -- possibly a different object than the
	// resource names (#444).
	CodeIdentifiersMatchPolicyOmitted GenerationCode = "IdentifiersMatchPolicyOmitted"
	// CodeIdentifierNotInFindByResponse indicates that a declared identifier is absent from the ITEMS the
	// findby response carries, so findby can never compare against it. Distinct from
	// CodeIdentifierNotResolvable, which asks whether the user can EXPRESS the identifier and only runs
	// for a resource with no create verb, resolving against the get-preferred response. Matchability is a
	// question for every kind declaring findby, and only the findby response can answer it (#445).
	CodeIdentifierNotInFindByResponse GenerationCode = "IdentifierNotInFindByResponse"

	// CodeFindByQueryParameterUnmapped indicates that a findby verb declares a query parameter that nothing
	// supplies explicitly: no inQuery fieldMapping, no static queries entry, no configurationFields entry,
	// and no excludedSpecFields entry. Before issue 1090 such a parameter was filled from a spec or status
	// field of the same name; it is now not sent at all, silently.
	CodeFindByQueryParameterUnmapped GenerationCode = "FindByQueryParameterUnmapped"

	// CodeObserveAddressedByCreatePopulatedStatus indicates that every get/findby verb of a kind is
	// addressed by a status field only the create response populates, so a failed status write after a
	// successful create cannot be recovered (issue 1184). Non-fatal: the kind works until that write fails.
	CodeObserveAddressedByCreatePopulatedStatus GenerationCode = "ObserveAddressedByCreatePopulatedStatus"

	// CodePageNumberWithoutEndSignal indicates that a verb declares pageNumber pagination with no response
	// header or body signal. rest-dynamic-controller refuses to walk it, so the findby fails at runtime
	// rather than reading one page and reporting the collection complete (issue 1242). Non-fatal: the
	// kind generates, and only that verb is unusable.
	CodePageNumberWithoutEndSignal GenerationCode = "PageNumberWithoutEndSignal"

	// CodeOffsetLimitWithoutStopRule indicates that a verb declares offsetLimit pagination whose response
	// declares neither stop rule or both of them. rest-dynamic-controller refuses to build the paginator,
	// so the findby fails at runtime rather than walking a window it cannot terminate (issue 1240).
	// Non-fatal: the kind generates, and only that verb is unusable.
	CodeOffsetLimitWithoutStopRule GenerationCode = "OffsetLimitWithoutStopRule"

	// CodeCollectingGetWithoutItemsPath indicates that a 'get' declares pagination but no itemsPath. A
	// paginated get COLLECTS the whole collection, and itemsPath is what says which envelope property
	// holds it and where the joined items go back (issue 1379).
	//
	// CHECKED HERE RATHER THAN IN THE CRD, as crd_cost_budget_test.go instructs: pagination is embedded at
	// two schema paths, so one XValidation on verbsDescription is instantiated several times, and the
	// schema's measured headroom against the apiserver's CEL cost budget is small. A rule that takes the
	// install down is worse than a rule that lands one step later -- and CollectPaginated refuses the same
	// shape at runtime, so nothing is unguarded in between.
	CodeCollectingGetWithoutItemsPath GenerationCode = "CollectingGetWithoutItemsPath"

	// CodeCollectingGetWithoutMaxPages indicates that a 'get' paginated with continuationToken declares no
	// maxPages. That bound is OPTIONAL for a findby on purpose -- token absence usually ends the walk, and
	// a findby also exits early on a match -- but a collecting get has neither escape: it reads and
	// accumulates every page by definition (issue 1379).
	CodeCollectingGetWithoutMaxPages GenerationCode = "CollectingGetWithoutMaxPages"

	// CodeFindByPaginationNotDeclared indicates that a findby verb declares no pagination block while the
	// OAS operation it calls declares pagination-shaped query parameters, so the findby reads exactly one
	// page of a collection the vendor's own document says is paged (issue 1240). The failure it predicts is
	// silent and late: the account fills up, the target falls past page one, the no-match is synthesised
	// into a 404 and the reconciler creates a DUPLICATE of a live external resource.
	//
	// ADVISORY ON PURPOSE, where a reserved identifier is refused. The parameter vocabulary is a heuristic
	// over naming conventions, not a fact the document states: a vendor is free to call a filter `limit`.
	// A refusal built on a heuristic blocks a correct definition, and the wrong guess here costs an author
	// one warning to dismiss, where the wrong guess in the other direction costs a duplicated resource.
	CodeFindByPaginationNotDeclared GenerationCode = "FindByPaginationNotDeclared"

	// CodeObserveAddressedByUpdatedField indicates that every get/findby verb of a kind is addressed by a
	// spec field the update verb's body also carries, so editing that field changes what the observe looks
	// for and the update is unreachable for the edit it exists to serve (issue 1183). Non-fatal.
	CodeObserveAddressedByUpdatedField GenerationCode = "ObserveAddressedByUpdatedField"

	// CodeObserveAddressedWithoutRecoveryRoute indicates that every get/findby verb of a kind is addressed by a
	// spec field an update body also carries, and no findby is addressed by a different key the update does
	// not carry, so if that field ever changes nothing leads back to the object (issue 1192). The shape issue
	// 1183 excludes (the update's own address). Non-fatal.
	CodeObserveAddressedWithoutRecoveryRoute GenerationCode = "ObserveAddressedWithoutRecoveryRoute"

	// CodeSpecFieldNotSendableByUpdate indicates that a top-level spec field (derived from the create body)
	// has no destination in the update operation: not in its request body, not one of its parameters, and no
	// fieldMapping on the update reads it. The field is served on the CR and never sent, and the update-body
	// prune cannot report it because it only owns keys nested under a top-level key that was assembled
	// (issue 1213). Non-fatal. The runtime counterpart is the RequestBodyAddressable condition.
	CodeSpecFieldNotSendableByUpdate GenerationCode = "SpecFieldNotSendableByUpdate"

	// CodeCreateUnreachableForActionOnlyKind reports the INVERSE of
	// CodeIdentifierNotInFindByResponse (issue 629). For a kind whose create is its only write verb,
	// unstructured-runtime queues a Create only on !ResourceExists, so the create is reachable
	// exactly one way: a findby that does not match. A findby that CAN match therefore makes the
	// kind's only effect unreachable -- permanently, with nothing failing anywhere.
	CodeCreateUnreachableForActionOnlyKind GenerationCode = "CreateUnreachableForActionOnlyKind"

	// CodeAbsenceIsAuthoritativeRefused indicates that a resource opts into absenceIsAuthoritative
	// (issue 987) while its findby cannot support the claim: no findby verb at all, no pagination
	// (absent means one page, issue 818), or an identifiersMatchPolicy that is OR or unset. Fatal: acting
	// on a false absence releases a finalizer over a live external resource.
	CodeAbsenceIsAuthoritativeRefused GenerationCode = "AbsenceIsAuthoritativeRefused"

	// CodeReservedIdentifierRefused indicates that an identifier names a status property the CRD
	// generator injects itself (conditions, observedGeneration). Fatal (issue 1154): an identifier is how
	// the controller locates the resource, so dropping it would yield a kind that serves and can never
	// match. The sibling for additionalStatusFields is NOT fatal: that entry is dropped and reported as
	// ReservedStatusFieldIgnored on StatusFieldsResolved (issue 1146).
	CodeReservedIdentifierRefused GenerationCode = "ReservedIdentifierRefused"

	// CodeReservedStatusSchemaFieldDropped indicates that an observeApiRef.statusSchema entry names a
	// status property the CRD generator injects itself (conditions, observedGeneration). The entry is
	// DROPPED and the kind still serves, which is the additionalStatusFields treatment rather than the
	// identifier one: typing a generator-owned property is cosmetic, where an identifier is how the
	// controller locates the resource.
	//
	// IT BECAME LOAD-BEARING AT plumbing v1.138.0. Before it, crdgen kept a non-integer
	// status.observedGeneration and warned (KindConventionConflict, plumbing#82). From v1.138.0 it
	// REFUSES with *ConventionConflictError (plumbing#298), so without this drop the bump alone would
	// turn a RestDefinition that generated yesterday into one that generates nothing -- and the refusal
	// names "the input schema", not the stanza the author would have to edit.
	CodeReservedStatusSchemaFieldDropped GenerationCode = "ReservedStatusSchemaFieldDropped"

	// The codes below name warnings that were emitted as bare fmt.Errorf values and so reached the render
	// output with no class (issue 984). Their messages are unchanged; only the identifier is new.

	// CodeConfigurationFieldUnresolved: a configurationFields entry resolved against none of its actions
	// and is omitted from the generated Configuration CRD (#828).
	CodeConfigurationFieldUnresolved GenerationCode = "ConfigurationFieldUnresolved"
	// CodeRequiredParameterUnreachableDefault: a parameter declared required whose only value source is
	// a non-scalar OAS default (#305).
	CodeRequiredParameterUnreachableDefault GenerationCode = "RequiredParameterUnreachableDefault"
	// CodeParameterValidationConflict: a parameter and the request body declare conflicting validation
	// keywords for the same field.
	CodeParameterValidationConflict GenerationCode = "ParameterValidationConflict"
	// CodeStatusSchemaGenerationFailed: building the status schema failed and was downgraded to a warning.
	CodeStatusSchemaGenerationFailed GenerationCode = "StatusSchemaGenerationFailed"
	// CodeCRDGenWarning: a warning crdgen produced while transpiling the generated schema into a CRD.
	CodeCRDGenWarning GenerationCode = "CRDGenWarning"
	// CodeCELRuleDropped: an x-kubernetes-validations rule declared in the OAS document was NOT carried into
	// the generated CRD, either because its shape is unusable or because the apiserver would refuse it
	// (does not compile, or over the cost budget) and refusing one rule refuses the whole CRD (issue 847).
	// The warning names the schema path and the rule's index.
	CodeCELRuleDropped GenerationCode = "CELRuleDropped"
)

// Coded is implemented by every error in this package that carries a machine-readable code. The render
// output reads it so a consumer can filter on the code rather than on the message prose (issue 984).
type Coded interface {
	ErrorCode() string
}

// ErrorCode returns the machine-readable code of the error.
func (e SchemaGenerationError) ErrorCode() string { return string(e.Code) }

// ErrorCode returns the machine-readable code of the error.
func (e SchemaValidationError) ErrorCode() string { return string(e.Code) }

// ErrorCode returns the machine-readable code of the error.
func (e ParserError) ErrorCode() string { return string(e.Code) }

// Pathed is implemented by every error in this package that can say WHERE it applies. The render output
// reads it so the structured `field` channel carries what the prose does, including for errors that are
// built with WithCodeAt rather than as a SchemaGenerationError (whose Error() text must not change).
type Pathed interface {
	ErrorPath() string
}

// ErrorPath returns the field path of the error, which may be empty.
func (e SchemaGenerationError) ErrorPath() string { return e.Path }

// ErrorPath returns the field path of the error, which may be empty.
func (e SchemaValidationError) ErrorPath() string { return e.Path }

// PathOf returns the outermost non-empty path carried by err, and false when none of the chain carries one.
func PathOf(err error) (string, bool) {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if p, ok := e.(Pathed); ok && p.ErrorPath() != "" {
			return p.ErrorPath(), true
		}
	}
	return "", false
}

type codedError struct {
	code GenerationCode
	path string
	err  error
}

func (e codedError) ErrorPath() string { return e.path }

// Error renders "[<code>] at <path>: <wrapped message>" through renderCoded, the same shape the two Schema*Error
// types render, so a consumer keys on the code, and finds the field, for every schema warning whichever type
// produced it (issues 1235, 1258). The wrapped error is a bare sentence with no "generation error" prefix of
// its own, so no prefix is invented here: only the code and the " at <path>:" clause are added. An empty
// code renders no "[]", and an empty path renders no "at" clause, so a warning with neither renders as the
// wrapped message unchanged.
func (e codedError) Error() string {
	return renderCoded("", string(e.code), e.path, e.err.Error())
}
func (e codedError) Unwrap() error { return e.err }

func (e codedError) ErrorCode() string { return string(e.code) }

// WithCode attaches code to err and renders it: Error() is "[<code>] <message>", so the message IS altered,
// once. That reverses the earlier rule that a code must never change the text. The reason is that the code,
// not the prose, is the stable key for a consumer (issue 1235), and a code that reaches the structured
// channel but not the rendered message leaves status.schemaWarnings, the log and the Event keyed on prose.
// The outermost code wins when errors are nested (CodeOf); the message is the wrapped one, unreworded.
// WithCode carries no path, so it renders no "at" clause; WithCodeAt follows the same rule for the path.
func WithCode(code GenerationCode, err error) error {
	if err == nil {
		return nil
	}
	return codedError{code: code, err: err}
}

// WithCodeAt is WithCode plus the field path the warning is about. The path follows the same rule as the code
// (issue 1258): it reaches the structured channel (PathOf) AND the rendered message, which is
// "[<code>] at <path>: <message>". A path that only the structured channel carried left status.schemaWarnings,
// the log and the Event naming a problem without saying which field it was about.
func WithCodeAt(code GenerationCode, path string, err error) error {
	if err == nil {
		return nil
	}
	return codedError{code: code, path: path, err: err}
}

// CodeOf returns the outermost code carried by err, and false when none of the chain carries one.
func CodeOf(err error) (string, bool) {
	var c Coded
	if errors.As(err, &c) {
		return c.ErrorCode(), true
	}
	return "", false
}

// SchemaGenerationError defines a structured error for schema generation warnings.
type SchemaGenerationError struct {
	Path    string
	Code    GenerationCode
	Message string

	Got      any
	Expected any
}

func (e SchemaGenerationError) Error() string {
	// Path is optional: an emitter with no field to point at (a whole-schema condition) leaves it empty. The
	// old unconditional format rendered those as
	//
	//	generation error at : status field 'metadata.tags' not found in response, defaulting to string
	//
	// which reads as a missing format argument -- a reader's first thought is that the warning itself is
	// broken, which is a poor way to introduce a warning whose whole job is to be believed. Omit the
	// clause instead of printing an empty location.
	//
	// Code is rendered in brackets right after the prefix, the form ParserError already uses, so a
	// consumer can key on the code instead of the prose (issue 1235). An empty Code renders no bracket
	// rather than "[]".
	return renderCoded("generation error", string(e.Code), e.Path, e.Message)
}

// renderCoded renders "<prefix> [<code>] at <path>: <message>", omitting the prefix when it is empty, the
// bracket when code is empty and the "at" clause when path is empty. The parts that remain are joined by a
// single space, so an empty prefix never leaves a leading space ("[Code] at p: m", not " [Code] at p: m").
//
// The colon ends a label that says where or what kind of thing the message is about: a prefix or a path.
// With neither, the bracketed code is a bare tag and is followed by the message with no colon, "[Code] m",
// which is the shape the two WithCode call sites have always rendered; with no code either, the result is
// the message alone rather than ": <message>".
func renderCoded(prefix, code, path, message string) string {
	head := prefix
	if code != "" {
		if head != "" {
			head += " "
		}
		head += "[" + code + "]"
	}
	if path != "" {
		if head != "" {
			head += " "
		}
		head += "at " + path
	}
	switch {
	case head == "":
		return message
	case prefix == "" && path == "":
		return head + " " + message
	}
	return head + ": " + message
}

// --------------------------------------------------------------------------------------------

// ValidationCode defines a machine-readable code for the type of error.
type ValidationCode string

const (
	// CodeMissingBaseAction indicates that no 'get' or 'findby' action was found.
	CodeMissingBaseAction ValidationCode = "MissingBaseAction"
	// CodeActionSchemaMissing indicates that the schema for a specific action is nil.
	CodeActionSchemaMissing ValidationCode = "ActionSchemaMissing"
	// CodeTypeMismatch indicates a type mismatch between two schemas.
	CodeTypeMismatch ValidationCode = "TypeMismatch"
	// CodePropertyMismatch indicates that one schema has properties while the other does not.
	CodePropertyMismatch ValidationCode = "PropertyMismatch"
	// CodeResponseHasNoProperties indicates that the WHOLE response body of one action has no properties
	// while the other action's does -- the property mismatch at the root of the comparison, as opposed to
	// CodePropertyMismatch at a nested path. The usual cause is a vendor's empty-object convention (a 201
	// with `type: object` and no properties on create, a modelled object on get), which is benign and
	// permanent; a consumer can tell it from a genuine modelling difference by this code alone.
	CodeResponseHasNoProperties ValidationCode = "ResponseHasNoProperties"
	// CodeMissingArrayItems indicates that one schema has array items while the other does not.
	CodeMissingArrayItems ValidationCode = "MissingArrayItems"
	// CodeRecursionLimitExceeded indicates that the recursion limit was exceeded during validation.
	CodeRecursionLimitExceeded ValidationCode = "RecursionLimitExceeded"
)

// ErrSuccessResponseHasNoBody reports that an action's declared success response carries no content at
// all -- the shape of a documented 204.
//
// It exists so the VALIDATOR can distinguish "there is nothing to compare" from "something was returned
// and we could not read it". The first is not an authoring error and the author cannot act on it: the
// vendor documents success with no body, and rewriting the asset to add one would make the document
// false. The second is worth reporting (#484's sibling: a permanent message with no action behind it is
// the fastest way to teach people to ignore warnings).
var ErrSuccessResponseHasNoBody = errors.New("the action's success response declares no body, so there is no schema to compare")

// SchemaValidationError defines a structured error for schema validation.
type SchemaValidationError struct {
	Path    string
	Code    ValidationCode
	Message string

	Got      any
	Expected any
}

func (e SchemaValidationError) Error() string {
	// Same shape and the same empty-path guard as SchemaGenerationError: a whole-schema warning has no
	// location, and "validation error at : ..." reads as a missing format argument (issue 1235).
	return renderCoded("validation error", string(e.Code), e.Path, e.Message)
}
