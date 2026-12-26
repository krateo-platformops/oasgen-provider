package oas2jsonschema

import (
	"time"

	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// GeneratorConfig holds configuration options for the schema generator.
type GeneratorConfig struct {
	AcceptedMIMETypes        []string
	SuccessCodes             []int
	IncludeIdentifiersInSpec bool
	MaxRecursionDepth        int
	MaxRecursionNodes        int32
	RecursionTimeout         time.Duration
}

// DefaultGeneratorConfig returns a new GeneratorConfig with default values.
func DefaultGeneratorConfig() *GeneratorConfig {
	return &GeneratorConfig{
		AcceptedMIMETypes:        []string{"application/json"},
		SuccessCodes:             []int{200, 201},
		IncludeIdentifiersInSpec: false,
		MaxRecursionDepth:        50,
		MaxRecursionNodes:        5000,
		RecursionTimeout:         30 * time.Second,
	}
}

// ResourceConfig holds the necessary configuration extracted from a
// source (like a RestDefinition) to guide the schema generation process along with
// the OAS specification.
type ResourceConfig struct {
	Verbs                  []Verb
	Identifiers            []string
	AdditionalStatusFields []string
	ConfigurationFields    []ConfigurationField
	ExcludedSpecFields     []string
	IncludedSpecFields     []string
	// DependentLookups are the resource's named pre-call reads. Generation does not execute them -- that
	// is the controller's job -- but it is the only place that can check they are coherent: that a
	// lookup's path exists under its method in the lookup's OWN document (its oasPath when set, otherwise
	// spec.oasPath; ValidateLookupPaths, which WARNS), and that every resolver naming a lookup names one that is
	// declared (ValidateDependentLookups). It does not check a lookup's parameters, select or match
	// against the operation.
	//
	// Those last two checks live here rather than as CRD validation because they have to traverse
	// verbsDescription x fieldMapping, and neither list is bounded, so as CEL they exceed the apiserver's
	// rule cost budget and refuse the whole CRD at install (#169). See the note on the API type.
	DependentLookups []DependentLookup
	// ObserveDelegated is true when the resource sets observeApiRef, i.e. observation is delegated to a
	// Snowplow RESTAction.
	//
	// Generation needs it for one thing only: such a resource's findby verb is DECLARED but never
	// EXECUTED. rest-dynamic-controller's Observe calls observeViaRestAction first and returns -- "this
	// replaces the get/findby observe entirely (no OAS call is made for this resource)" -- and its Exists
	// refuses outright rather than reading, because a delegated observe cannot be read without risking a
	// partial status. Delete verification uses the get verb, and CEL forbids a dispatch verb alongside any
	// *ApiRef. So nothing reaches the identifier matching, and a findby declared under delegation exists
	// to satisfy the needs-an-observe-verb rule and to shape the generated CRD (#444).
	ObserveDelegated bool
	// ObserveStatusSchema types the fields a DELEGATED observe returns (issue 889), from
	// observeApiRef.statusSchema. Plumbed in render/helper.go beside ObserveDelegated.
	//
	// Nil means "not declared", which is not the same as "no fields": it falls through to the three
	// schema sources getBaseSchemaForStatus already tries, which is today's behaviour. Only a resource
	// that declares the map is affected.
	ObserveStatusSchema map[string]string

	// CreateDelegated is true when the resource sets createApiRef, i.e. creation is delegated to a
	// Snowplow RESTAction rather than performed by a create verb.
	//
	// IT IS A REACHABLE CREATE, which is the whole reason this field exists. The runtime handles
	// createApiRef before it ever builds a create call (rest-dynamic-controller's restResources.go:1191,
	// returning at :1212), so such a kind creates perfectly well with no create verb declared. A
	// diagnostic that concludes "this resource cannot create" from the absence of a create verb alone
	// would therefore be a false positive on exactly the kinds that are fine -- and a confidently worded
	// one, which is the failure mode issue 625 exists to stop repeating.
	//
	// Plumbed in render/helper.go beside ObserveDelegated. Before this field the generator could see four
	// of the five things that make a create reachable and silently assumed the fifth.
	CreateDelegated bool
	// AbsenceIsAuthoritative is true when the resource sets the absenceIsAuthoritative block (issue 987).
	// Generation reads only its PRESENCE, to decide whether the findby must be refused for not being able
	// to support it; the duration and the immutability assertion are the runtime's.
	AbsenceIsAuthoritative bool
	// LookupIsComplete mirrors absenceIsAuthoritative.lookupIsComplete: the author's assertion that the
	// findby sees every candidate although it declares no pagination. Read only by
	// ValidateAbsenceIsAuthoritative, as the alternative to HasPagination (issue 987).
	LookupIsComplete bool
}

type ConfigurationField struct {
	FromOpenAPI        FromOpenAPI
	FromRestDefinition FromRestDefinition
}

type FromOpenAPI struct {
	Name string
	In   string // "query", "path", "header", "cookie" (TODO: add validation for this)
}

type FromRestDefinition struct {
	Actions []string
}

// Verb defines a specific API operation (action, method, path).
type Verb struct {
	Action string
	Method string
	Path   string
	// ItemsPath names the envelope property holding the collection, for a findby whose response is not a
	// bare array. Empty means "infer", which succeeds only when the inference is unambiguous.
	ItemsPath string
	// IdentifiersMatchPolicy mirrors a findby verb's declared policy: "AND", "OR", or empty for the OR
	// default. Generation matches nothing -- that is the controller's job -- but it is the only place that
	// can tell an author, before a single call is made, that omitting it on a findby over a COLLECTION
	// means "adopt the first item matching ANY identifier" (#444). Read only off the findby verb, which
	// is also the only verb rest-dynamic-controller copies it from.
	IdentifiersMatchPolicy string
	// HasPagination reports whether the verb declares pagination. Only presence is carried: generation
	// does not paginate, but absenceIsAuthoritative must refuse a findby that reads a SINGLE page,
	// because absent pagination means exactly that (issue 818, issue 987).
	HasPagination bool
	// PageNumberWithoutEndSignal is set when the verb declares pagination.type pageNumber and its
	// response carries neither a header nor a body signal. rest-dynamic-controller refuses to walk such a
	// block (a short page is not an end signal), so generation says so before anything is deployed.
	// Carried separately from HasPagination because that field is presence only.
	PageNumberWithoutEndSignal bool
	// OffsetLimitWithoutStopRule is set when the verb declares pagination.type offsetLimit and its response
	// declares neither a body total nor endsOnEmptyPage, or declares BOTH. rest-dynamic-controller refuses
	// such a block (with no rule an empty window is undecidable, because the advance is the item count; with
	// two, the authorities can disagree on the same response), so generation says so before anything is
	// deployed. Carried separately from HasPagination for the same reason as PageNumberWithoutEndSignal --
	// and because the CRD cannot carry this one: as an XValidation it cost four rules, Pagination being
	// embedded at two paths, and put the schema over the apiserver's CEL cost budget.
	OffsetLimitWithoutStopRule bool
	// ContinuationTokenWithoutMaxPages is set when the verb declares pagination.type continuationToken and
	// its continuationToken block declares no maxPages. Carried separately from HasPagination for the same
	// reason as the two flags above -- that field is presence only -- and it is only a DEFECT on a
	// collecting get, which is why the check tests the action too (issue 1379).
	ContinuationTokenWithoutMaxPages bool
	// SuccessCodes are the status codes this verb's author declared as success, BEYOND the generator's
	// default set. Without them a create that answers 202 has no response schema the generator can find:
	// the default is {200, 201} and nothing could widen it, so an asynchronous create -- an ordinary
	// shape, and the one async.poll exists for -- warned "no suitable response schema found for action
	// 'create'" with no way for an author to say otherwise (#804).
	//
	// MERGED with the default, never replacing it, which is what the API field's own documentation
	// promises and what rest-dynamic-controller already does at runtime (builder.go:93). Before this the
	// field reached the runtime and NOT the generator, so the concept existed, the field existed, the
	// documentation promised it, and the generator could not see it.
	SuccessCodes []int
	// FieldMapping carries the unified request/response field mappings declared for this verb.
	//
	// The generation layer consumes the response-direction entries (InResponse set) to resolve the type
	// of relocated status fields against the response schema. It ALSO consumes the request-direction
	// entries: mappingSuppliedParams reads InPath and InQuery to omit a parameter the mapping supplies,
	// so the author is not asked for a field the controller never reads from them (#325, #409, #419).
	// This comment previously said request-direction entries were "carried for completeness but are not
	// used during generation", which stopped being true when that suppression landed.
	// Queries and Headers are the STATIC values injected on every request for this verb. They are
	// carried because they SUPPLY a parameter, which makes them indistinguishable from a fieldMapping
	// for any check asking "will this parameter have a value?" -- and they win over both spec and
	// status, because rest-dynamic-controller sets them before auto-population and auto-population
	// does not overwrite ("Avoid overwriting existing values").
	//
	// Their absence here was a blind spot rather than a decision: the shim's anti-drift test iterates
	// the DOMAIN type's fields, so a field present on VerbsDescription and missing from this struct is
	// invisible to it. Found when the github-provider-kog session measured that a static query beats a
	// spec value, which made a check of mine fire on a parameter that is in fact always supplied.
	StaticQueries []StaticValue
	StaticHeaders []StaticValue

	FieldMapping []FieldMappingEntry
	// Correlation is set only on a dispatch verb, and is what makes one observable (#199). Generation
	// needs it for two things a dispatch resource has no other source for: the STATUS base schema, which
	// comes from an item of the correlation collection rather than from a get/findby response, and the
	// refusal checks that the collection endpoint exists and that the token names a real spec field.
	Correlation *Correlation
	// Async is set when the verb declares an asynchronous operation. Generation needs it because such a
	// verb's own response is an operation HANDLE, not the resource: a 202 carrying {"operationId": ...}
	// has no resource-shaped schema to compare against the base action's, so comparing it reports a
	// missing schema for a definition that is perfectly correct (#228).
	//
	// The same situation as a dispatch base, which the comparison already exempts for the same stated
	// reason. Mirrored as a library-agnostic type like Correlation above, carrying the document-facing
	// fields: the poll's method and path are what a future check would validate against the document, in
	// the way echoedAt is validated for correlation.
	Async *Async
}

// Async mirrors the RestDefinition's async block, library-agnostic (see the API type for the full
// contract). Only the document-facing parts: generation does not drive the operation, it only needs to
// know the verb is asynchronous -- and, in due course, that the poll endpoint it names exists.
type Async struct {
	// Mode is "requeue" for poll-across-reconciles, empty for the inline poll.
	Mode string
	// PollMethod and PollPath name the operation-status endpoint.
	PollMethod string
	PollPath   string
	// PostGet reports whether the resource is re-read once the operation succeeds.
	PostGet bool
}

// Correlation mirrors the RestDefinition's correlation block, library-agnostic (see the API type for the
// design and why each part is mandatory).
type Correlation struct {
	FromSpec         string
	ObserveMethod    string
	ObservePath      string
	ObserveItemsPath string
	// ObserveQueries are correlation.observe.queries: static query parameters on the observe call.
	ObserveQueries []StaticValue
	EchoedAt       string
}

// FieldMappingEntry is a library-agnostic representation of a single RestDefinition fieldMapping entry,
// carrying only what the generation layer needs: the API-side anchor, the CR-side destination, and the
// kind of value transform (if any). It intentionally omits the transform payload (alias pairs or jq
// source), which is runtime-only and irrelevant to schema generation.
type FieldMappingEntry struct {
	InPath           string
	InQuery          string
	InBody           string
	InResponse       string
	InCustomResource string
	// ValueMappingType is "" (no transform, type resolvable from the source), "alias" (a statically-typed
	// string/enum remap), or "jq" (an opaque program whose output type is not statically analyzable).
	ValueMappingType string
	// ResolverLookupName is the dependentLookups entry this entry's resolver substitutes from, or "" when
	// the entry has no resolver or a resolver of another kind. Generation needs it only to check the name
	// is declared; resolving the value is the controller's job.
	ResolverLookupName string
	// ResolverType is the resolver KIND on this entry ("secretRef", "dependentLookup"), or "" when it has
	// none. ResolverLookupName cannot stand in for it: a secretRef entry has a resolver and no lookup
	// name, so testing the name would miss exactly the case that has shipped longest.
	ResolverType string
	// ResolverHasWhen reports whether the resolver carries a `when` guard, which makes it CONDITIONAL.
	//
	// Generation needs the bit and not the path. An unconditional resolver always supplies its
	// destination, so the parameter is never the author's to set and mappingSuppliedParams omits the spec
	// property outright. A CONDITIONAL one is skipped when its guard does not hold -- "no Secret is read
	// and nothing is written to the request" -- so the author is still the supplier in that case, and
	// omitting the property would leave the kind with no way to provide the value at all. The guard's own
	// path is a separate read and may name any property, so even a guard that does not point at this
	// parameter leaves the guard-false case unsatisfiable.
	ResolverHasWhen bool
}

// DependentLookup mirrors the RestDefinition's dependentLookups entry, library-agnostic (see the API type
// for the full contract). Only the document-facing parts, as for Correlation and Async: generation does not
// run the lookup, it checks that what was declared can work.
type DependentLookup struct {
	Name    string
	Method  string
	Path    string
	OASPath string
	// Parameters are the lookup's own path/query bindings. Generation checks each named parameter exists
	// on the operation, which is the check that catches a lookup transcribed from an API's prose docs
	// rather than from the document it will actually run against.
	Parameters []LookupParameter
	// Select and Match are mutually exclusive, already enforced at admission. Both are carried because
	// which one is set determines what a response-shape check would have to look at.
	Select string
	Match  *LookupMatch
}

// LookupParameter mirrors one of a lookup's parameter bindings.
type LookupParameter struct {
	InPath           string
	InQuery          string
	InCustomResource string
	FromLookup       string
	ValueMappingType string
}

// LookupMatch mirrors a lookup's client-side match block. There is deliberately no "take the first match"
// option; see the API type for what taking items[0] did to Keycloak.
type LookupMatch struct {
	ItemsAt                  string
	WhereField               string
	EqualsFromCustomResource string
	SelectField              string
	OnMissing                string
}

// --- Library-Agnostic Domain Models ---

// Schema is a library-agnostic representation of a JSON Schema Object, which is used
// within the OpenAPI specification to define the structure of data payloads.
// It is not a representation of the entire OpenAPI document itself.
// Potentially, this struct could be modified to include more fields in the future.
// It is the domainSchema defined in this domain (oas2jsonschema).
type Schema struct {
	Type        []string // OAS 3.1 allows multiple types (e.g., ["string", "null"])
	Description string
	Properties  []Property // Using a slice to preserve order of properties (TODO: consider using a map)
	Items       *Schema    // For array types, this defines the schema of items in the array
	AllOf       []*Schema
	// OneOf and AnyOf carry a composition keyword on a schema that declares NO type of its own
	// (issue 563), and only then -- see convertLibopenapiSchemaWithVisited for why a typed parent is left
	// alone. They are passed through to crdgen UNMERGED: crdgen owns the decision of what a structural
	// schema can say about a union (a divergent union becomes an untyped any-value, an integer|string
	// pair becomes x-kubernetes-int-or-string) and it is the one that warns.
	OneOf                []*Schema
	AnyOf                []*Schema
	Required             []string
	Default              interface{} // Default value for the schema
	Enum                 []interface{}
	AdditionalProperties *AdditionalProperties
	MaxProperties        int
	// MinProperties is a POINTER where MaxProperties is a plain int, deliberately. MaxProperties is
	// emitted under a `> 0` guard, which conflates "declared as 0" with "not declared". For a maximum
	// that is pathological; for a minimum, `minProperties: 0` is meaningful and is JSON Schema's own
	// default, so the distinction has to survive. Matches MinItems/MaxItems, which are already *int64,
	// rather than matching its own neighbour (#423).
	MinProperties *int64
	// Nullable carries OAS 3.0's `nullable: true` and Swagger 2.0's `x-nullable` into the generated CRD.
	//
	// A bool rather than a pointer because `nullable: false` and absent mean the same thing to
	// apiextensions, so there is nothing for a third state to express.
	//
	// OAS 3.1 needs nothing here: it spells nullability as `type: [T, "null"]`, which already survives
	// because Type is a []string the converter copies whole, getPrimaryType skips "null", and schemaToMap
	// emits a multi-element type as a JSON array. That is why 3.1 worked while 3.0 and 2.0 did not --
	// 3.1 expresses it inside a field that was already carried (#420).
	Nullable bool
	Format   string // JSON Schema "format"; numeric formats (int32/int64/float/double) are emitted into the generated schema, all formats are also added to the description
	// Extensions carries the OAS extension keys that survive the allowlist in list_map_keys.go, and
	// schemaToMap emits them onto the generated CRD.
	//
	// THE COMMENT HERE USED TO SAY "Currently not used but can hold custom extensions". That was TRUE at
	// 0.52.0 -- a consumer verified there was no population site in the whole tree, against controls of
	// 4 assignment sites for .Nullable and 6 for .MinItems -- and nothing swept it when
	// libopenapi_adapter.go started filling the field. It read as "do not bother" to the next person
	// asking whether extensions are plumbed, which is exactly the question it was found by.
	//
	// WHAT REACHES A CRD IS A CLOSED FOUR-KEY LIST, not anything an author writes:
	// x-kubernetes-list-type, x-kubernetes-list-map-keys, x-kubernetes-map-type and
	// x-kubernetes-validations. crdgen's passthroughExtensions has copied the last since v1.14.2, so the
	// gate was here, not downstream (issue 847). The map-semantics key was added last (issue 1309), after
	// rest-dynamic-controller began reading it from the document directly (issue 1305) -- the declaration
	// worked and the CRD showed no sign of it.
	//
	// A CEL rule is shape-normalised here and then PRE-VALIDATED at render time: a rule the apiserver
	// rejects refuses the WHOLE CRD, so every Kind in that RestDefinition would stop being served, from a
	// document the author may not control. The render stage compiles and cost-estimates each rule inside
	// the finished CRD, drops only the ones that fail, and warns naming each.
	//
	// WHICH SCHEMAS REACH THIS FIELD. The shared converter (convertLibopenapiSchema) serves every OAS 3
	// schema AND every Swagger 2.0 BODY schema. A Swagger 2.0 non-body parameter is hand-built by
	// synthesiseV2ParameterSchema, which reads the parameter's own extensions too (issue 848). The ITEMS
	// of such a parameter cannot carry any: libopenapi's v2.Items has no Extensions field.
	Extensions map[string]interface{}

	// ExtensionRejections lists declared extension values the allowlist refused (issue 847), so
	// warnRefusedExtensions can report them with a schema path instead of the rule vanishing. Nil in the
	// common case. Never emitted into the schema.
	ExtensionRejections []extensionRejection

	// --- validation keywords (#249) ---
	//
	// These were absent until #249, so a `pattern`, `minLength` or `maximum` written in a vendor document
	// was read, discarded at this boundary, and never reached the CRD. The document therefore looked as
	// though it declared a constraint that nothing enforced, with no diagnostic saying otherwise -- worse
	// than not supporting them, because the declaration reads as working.
	//
	// All of them map one-to-one onto apiextensionsv1.JSONSchemaProps, so there is no translation here,
	// with one exception noted on ExclusiveMinimum below.
	//
	// Pointers where the zero value is meaningful: `minimum: 0` and `minLength: 0` are real constraints
	// and must be distinguishable from absent.
	Pattern   string
	MinLength *int64
	MaxLength *int64
	Minimum   *float64
	Maximum   *float64
	// ExclusiveMinimum/ExclusiveMaximum are BOOLEAN modifiers on Minimum/Maximum, which is the OAS 3.0 and
	// JSON Schema draft-4 reading, and the only one a CRD can express. OAS 3.1 redefines them as numbers;
	// that form has no faithful CRD representation and is reported as a warning rather than silently
	// coerced, because coercing it would change which values the API server accepts.
	ExclusiveMinimum bool
	ExclusiveMaximum bool
	MultipleOf       *float64
	MinItems         *int64
	MaxItems         *int64
	UniqueItems      bool
}

// AdditionalProperties is JSON Schema §5.18 in EITHER of its two forms; nil means the keyword is absent.
//
// Only the boolean form used to survive the OAS conversion, so a typed free-form map
// (additionalProperties: {type: string}, i.e. map[string]string) reached crdgen as nothing at all and the
// generated CRD lost both the type and its validation. crdgen has always been able to represent the object
// form — its own AdditionalProperties unmarshals from either a bool or a nested schema — so the value was
// being discarded on this side, before it ever got there.
//
// Schema wins when set: the two forms are mutually exclusive in the source document, and a value schema is
// strictly more informative than "true".
type AdditionalProperties struct {
	// Bool is the boolean form: true permits any additional property, false forbids them.
	Bool bool
	// Schema is the object form: the schema every additional value must satisfy.
	Schema *Schema
}

// IsSchema reports whether this is the object (typed-map) form.
func (a *AdditionalProperties) IsSchema() bool { return a != nil && a.Schema != nil }

// Property represents a single key-value pair in a schema's properties.
// Using a slice of these preserves order.
type Property struct {
	Name   string
	Schema *Schema
}

// SecuritySchemeType defines the type of a security scheme (e.g., http, apiKey).
type SecuritySchemeType string

// Source: https://swagger.io/docs/specification/v3_0/authentication/
const (
	SchemeTypeHTTP SecuritySchemeType = "http"
	// apiKey is supported for `in: header` only. A scheme with any other `in`
	// (query, cookie) is not rejected outright: buildAuthMethodsSchemaMap
	// collects it, with its type and `in`, into the skipped list it returns.
	SchemeTypeAPIKey        SecuritySchemeType = "apiKey"
	SchemeTypeOAuth2        SecuritySchemeType = "oauth2"        // Currently not supported
	SchemeTypeOpenIDConnect SecuritySchemeType = "openIdConnect" // Currently not supported
)

// SecuritySchemeInfo is a library-agnostic representation of a security scheme.
// It mirrors the structure of an OpenAPI security scheme.
// In this Go code, it is a "sum type" that captures different security scheme types.
// The 'Type' field is the high-level category (e.g., 'http', 'apiKey', 'oauth2', 'openIdConnect').
// The 'Scheme' field is a sub-detail used only when Type is 'http' (e.g., 'basic', 'bearer').
// Other fields like 'In' and 'ParamName' are used for other types (e.g., 'apiKey').
type SecuritySchemeInfo struct {
	Name      string
	Type      SecuritySchemeType
	Scheme    string // e.g., "basic", "bearer"
	In        string // e.g., "header", "query"
	ParamName string // The name of the header or query parameter (for apiKey)
}

// ParameterInfo is a library-agnostic representation of an API parameter.
// StaticValue is a name/value pair injected on every request for a verb -- a static query parameter or
// header. Only the NAME matters to generation: the value is sent verbatim and never shapes a schema.
type StaticValue struct {
	Name  string
	Value string
}

type ParameterInfo struct {
	Name        string
	In          string
	Description string
	Required    bool
	Schema      *Schema
	// InheritedFromPath is true when the operation did not declare this parameter itself and got it from
	// its path item. Used only to tell an author where to look.
	InheritedFromPath bool
}

// RequestBodyInfo is a library-agnostic representation of a request body.
// The Go type name reflects the OpenAPI spec's 'requestBody' object
type RequestBodyInfo struct {
	Content map[string]*Schema
}

// ResponseInfo is a library-agnostic representation of a response.
// The Go type name reflects the OpenAPI spec's single response object under the 'responses' map.
type ResponseInfo struct {
	Content map[string]*Schema
}

// GenerationResult holds the output of the schema generation process.
type GenerationResult struct {
	SpecSchema          []byte
	StatusSchema        []byte
	ConfigurationSchema []byte
	GenerationWarnings  []error
	ValidationWarnings  []error
	// SkippedSecuritySchemes names security schemes that could not be expressed, as
	// "<name> (type: <type>, in: <in>)". Separate from GenerationWarnings because it needs acting on rather
	// than logging: when it is non-empty and no auth method was generated, the resource has no way to
	// authenticate at all.
	SkippedSecuritySchemes []string
}

type BasicAuth struct {
	UsernameRef rtv1.SecretKeySelector `json:"usernameRef"`
	PasswordRef rtv1.SecretKeySelector `json:"passwordRef"`
}

type BearerAuth struct {
	TokenRef rtv1.SecretKeySelector `json:"tokenRef"`
}

// APIKeyAuth is the credential shape for an OAS `type: apiKey, in: header` security scheme: a value sent
// verbatim in a header the document names.
//
// Header and ValuePrefix live here, on the Configuration CR, rather than being derived at request time,
// because rest-dynamic-controller resolves authentication BEFORE the OAS is parsed — its definitiongetter
// imports no OpenAPI library and the document model is built later, on the client. The declared header name
// therefore has to travel oasgen -> CRD -> CR -> RDC like every other OAS-derived fact in this stack.
type APIKeyAuth struct {
	// TokenRef points at the Secret holding the credential VALUE ONLY, with no prefix. Keeping the wire
	// format out of the Secret means a rotation path (ESO, a token endpoint) writes the raw credential and
	// never has to know about HTTP framing.
	TokenRef rtv1.SecretKeySelector `json:"tokenRef"`
	// Header is the header the credential is sent in, defaulted from the security scheme's declared name
	// when the document is unambiguous. It is a real field rather than a hidden constant so the value the
	// generator derived is visible in the CR — which is what someone debugging a 401 needs.
	Header string `json:"header"`
	// ValuePrefix is prepended to the credential on the wire. Empty by default: OAS `apiKey` means "send
	// this value", and there is no prefix concept in the specification.
	//
	// Set it to "Bearer " — INCLUDING THE TRAILING SPACE — for APIs that declare apiKey with an
	// Authorization header but expect bearer framing. Without the space the wire value is "Bearerxyz",
	// which fails identically to a wrong credential.
	//
	// It is deliberately NOT defaulted to "Bearer " on an Authorization header: a Secret already holding
	// the full header value would then silently become "Bearer Bearer ...".
	// +optional
	ValuePrefix string `json:"valuePrefix,omitempty"`
}

// deepCopy creates a deep copy of the Schema.
func (s *Schema) deepCopy() *Schema {
	// Initialize a map to track visited schemas to handle circular references.
	visited := make(map[*Schema]*Schema)
	return s.deepCopyRec(visited)
}

func (s *Schema) deepCopyRec(visited map[*Schema]*Schema) *Schema {
	if s == nil {
		return nil
	}

	// If we have already copied this schema, return the existing copy to break the cycle.
	if copied, ok := visited[s]; ok {
		return copied
	}

	// Create a new schema and register it in the visited map before recursing.
	newSchema := &Schema{}
	visited[s] = newSchema

	// Copy scalar fields and slices of basic types.
	if s.Type != nil {
		newSchema.Type = append([]string{}, s.Type...)
	}
	newSchema.Description = s.Description
	if s.Required != nil {
		newSchema.Required = append([]string{}, s.Required...)
	}

	// Note: Default and Enum are shallow-copied. This is an accepted limitation
	// as they are expected to contain primitive types.
	newSchema.Default = s.Default
	if s.AdditionalProperties != nil {
		ap := &AdditionalProperties{Bool: s.AdditionalProperties.Bool}
		if s.AdditionalProperties.Schema != nil {
			ap.Schema = s.AdditionalProperties.Schema.deepCopyRec(visited)
		}
		newSchema.AdditionalProperties = ap
	}
	newSchema.MaxProperties = s.MaxProperties
	if s.MinProperties != nil {
		v := *s.MinProperties
		newSchema.MinProperties = &v
	}
	newSchema.Nullable = s.Nullable
	newSchema.Format = s.Format

	// Extensions was dropped here before #249 -- found by the reflection guard rather than by looking,
	// which is the point of the guard. Harmless so far because nothing reads Extensions yet, but it is the
	// same latent class: a field added to Schema and forgotten in this hand-written list.
	// Copied, not aliased, so a later pass cannot mutate the parsed document's map.
	if s.Extensions != nil {
		newSchema.Extensions = make(map[string]interface{}, len(s.Extensions))
		for k, v := range s.Extensions {
			newSchema.Extensions[k] = v
		}
	}
	if s.ExtensionRejections != nil {
		newSchema.ExtensionRejections = append([]extensionRejection(nil), s.ExtensionRejections...)
	}

	// Validation keywords (#249). Pointers are copied by VALUE into fresh ones rather than aliased: the
	// spec base schema is deep-copied so later passes can mutate it -- validatePatterns clears an
	// uncompilable pattern, prepareSchemaForCRD rewrites types -- and sharing a *int64 with the parsed
	// document would let one resource's generation alter another's source.
	newSchema.Pattern = s.Pattern
	newSchema.ExclusiveMinimum = s.ExclusiveMinimum
	newSchema.ExclusiveMaximum = s.ExclusiveMaximum
	newSchema.UniqueItems = s.UniqueItems
	if s.MinLength != nil {
		v := *s.MinLength
		newSchema.MinLength = &v
	}
	if s.MaxLength != nil {
		v := *s.MaxLength
		newSchema.MaxLength = &v
	}
	if s.Minimum != nil {
		v := *s.Minimum
		newSchema.Minimum = &v
	}
	if s.Maximum != nil {
		v := *s.Maximum
		newSchema.Maximum = &v
	}
	if s.MultipleOf != nil {
		v := *s.MultipleOf
		newSchema.MultipleOf = &v
	}
	if s.MinItems != nil {
		v := *s.MinItems
		newSchema.MinItems = &v
	}
	if s.MaxItems != nil {
		v := *s.MaxItems
		newSchema.MaxItems = &v
	}

	if s.Enum != nil {
		newSchema.Enum = make([]interface{}, len(s.Enum))
		copy(newSchema.Enum, s.Enum)
	}

	// Recursively copy nested schemas, passing the visited map along.
	if s.Items != nil {
		newSchema.Items = s.Items.deepCopyRec(visited)
	}

	if s.Properties != nil {
		newSchema.Properties = make([]Property, len(s.Properties))
		for i, p := range s.Properties {
			var copiedSchema *Schema
			if p.Schema != nil {
				copiedSchema = p.Schema.deepCopyRec(visited)
			}
			newSchema.Properties[i] = Property{
				Name:   p.Name,
				Schema: copiedSchema,
			}
		}
	}

	if s.AllOf != nil {
		newSchema.AllOf = make([]*Schema, len(s.AllOf))
		for i, allOfSchema := range s.AllOf {
			newSchema.AllOf[i] = allOfSchema.deepCopyRec(visited)
		}
	}
	if s.OneOf != nil {
		newSchema.OneOf = make([]*Schema, len(s.OneOf))
		for i, m := range s.OneOf {
			newSchema.OneOf[i] = m.deepCopyRec(visited)
		}
	}
	if s.AnyOf != nil {
		newSchema.AnyOf = make([]*Schema, len(s.AnyOf))
		for i, m := range s.AnyOf {
			newSchema.AnyOf[i] = m.deepCopyRec(visited)
		}
	}

	return newSchema
}
