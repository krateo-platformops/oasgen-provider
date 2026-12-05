package oas2jsonschema

import (
	"fmt"
	"reflect"
	"sort"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/text"
)

// Note: currently the Configuration CRD has no status subresource.

// BuildConfigurationSchema builds the spec schema for the Configuration CRD.
func (g *OASSchemaGenerator) BuildConfigurationSchema() ([]byte, error) {
	if len(g.resourceConfig.ConfigurationFields) == 0 && len(g.doc().SecuritySchemes()) == 0 {
		return nil, nil
	}

	// Root schema for the entire configuration.
	rootSchema := &Schema{
		Type:       []string{"object"},
		Properties: []Property{},
	}

	paramTypeSchemas := make(map[string]*Schema)

	for _, field := range g.resourceConfig.ConfigurationFields {
		fieldParam, err := g.findParameterInOAS(field)
		if err != nil {
			// The entry is omitted, and WHY is reported by warnConfigurationFieldsUnresolved below
			// rather than being swallowed here. This used to be a bare `continue` with a
			// `// TODO: Consider logging a warning here.` (#828): no property reached the generated
			// Configuration CRD, nothing said so, and the author found out three layers away when the
			// apiserver rejected an unknown field in a Configuration CR -- an error that names the CR,
			// which is correct and useless, because the CR is right and the CRD is missing a property
			// it should have had.
			//
			// The omission stays non-fatal here: the refusal decided for #828 is a separate change,
			// and it may only fire where EVERY action failed with CauseParameterUndeclared, which is
			// what UnresolvedFieldSet.AllUndeclared answers.
			continue
		}
		// Ensure the top-level schema for the parameter's location (e.g., "query") already exists.
		paramIn := fieldParam.In
		if _, ok := paramTypeSchemas[paramIn]; !ok {
			paramTypeSchemas[paramIn] = &Schema{Type: []string{"object"}, Properties: []Property{}}
		}
		paramTypeSchema := paramTypeSchemas[paramIn]

		// Iterate over all actions this configuration field applies to.
		for _, action := range field.FromRestDefinition.Actions {
			// Each action takes the parameter as ITS OWN document declares it (#108). A field scoped to
			// several actions can span two documents, and resolving once for the whole field stamped
			// whichever document answered first onto every action -- so Aruba's create, served by the 1.1
			// document, was offered api-version as the 1.0 document describes it: optional, defaulting to
			// "1", against an endpoint that requires "1.1". Admission accepted the omission and the wrong
			// version went on the wire with nothing to report it.
			//
			// Falling back to the field-level resolution keeps this a correction and not a removal: an
			// action whose own document does not declare the parameter still gets an entry, exactly as
			// before, rather than silently losing a field some Configuration may already set.
			param := fieldParam
			if actionParam, aerr := g.findParameterForAction(field, action); aerr == nil {
				param = actionParam
			}

			var actionSchema *Schema
			found := false
			// Check if a schema for this action (e.g., "get") already exists
			for i := range paramTypeSchema.Properties {
				if paramTypeSchema.Properties[i].Name == action {
					actionSchema = paramTypeSchema.Properties[i].Schema
					found = true
					break
				}
			}
			// If not found, create a new schema for the action (e.g., "get").
			if !found {
				actionSchema = &Schema{Type: []string{"object"}, Properties: []Property{}}
				paramTypeSchema.Properties = append(paramTypeSchema.Properties, Property{
					Name:   action,
					Schema: actionSchema,
				})
			}

			// Add a deep copy of the parameter's schema to the action's schema
			// to prevent issues with shared schema references.
			actionSchema.Properties = append(actionSchema.Properties, Property{Name: param.Name, Schema: param.Schema.deepCopy()})
			if param.Required {
				actionSchema.Required = append(actionSchema.Required, param.Name)
			}
		}
	}

	if len(paramTypeSchemas) > 0 {
		configurationSchema := &Schema{
			Type:       []string{"object"},
			Properties: []Property{},
		}
		// SORTED, because ranging the map put the `configuration` block's properties in a random order --
		// and Properties is a slice SPECIFICALLY to preserve order (types.go:189). Filling it from a map
		// discarded the one property the type exists to keep, so a generated Configuration CRD was not
		// byte-reproducible (#397).
		//
		// Sorted rather than first-seen, unlike the required/enum sites in helpers.go: this map is keyed
		// by parameter type, so there is no document order to preserve and the emitted name is the only
		// sensible key. It also fires for ANY document with more than one parameter type, not only ones
		// that use allOf -- which makes it the broader of the four sites.
		paramTypes := make([]string, 0, len(paramTypeSchemas))
		for paramType := range paramTypeSchemas {
			paramTypes = append(paramTypes, paramType)
		}
		sort.Strings(paramTypes)
		for _, paramType := range paramTypes {
			configurationSchema.Properties = append(configurationSchema.Properties, Property{Name: paramType, Schema: paramTypeSchemas[paramType]})
		}
		rootSchema.Properties = append(rootSchema.Properties, Property{
			Name:   "configuration",
			Schema: configurationSchema,
		})
	}

	authMethodsSchemas, skippedSchemes, err := g.buildAuthMethodsSchemaMap()
	if err != nil {
		return nil, fmt.Errorf("could not generate auth schemas for configuration: %w", err)
	}
	g.skippedSecuritySchemes = skippedSchemes
	if len(authMethodsSchemas) > 0 {
		addAuthMethods(rootSchema, authMethodsSchemas)
	}
	//log.Printf("Len of auth methods schemas: %d", len(authMethodsSchemas))

	return GenerateJsonSchema(rootSchema, g.generatorConfig)
}

// buildAuthMethodsSchemaMap generates the JSON schemas for the authentication methods, and returns the
// names of any schemes it could not generate.
//
// Those names are RETURNED rather than dropped because the failure was invisible: a document whose only
// scheme is unsupported still yields a Configuration CRD — hasSecuritySchemes is len(SecuritySchemes()) > 0,
// i.e. presence, not supportability — and addAuthMethods is then skipped because this map is empty. The
// user gets a <Kind>Configuration that looks like where credentials go, with no authentication field in it,
// and finds out via 401s. A CRD that lies is worse than no CRD.
//
// It is a warning rather than an error on purpose. Unlike a rejected requestTransform or poll path, the
// user declared nothing here — the VENDOR's document mentions a scheme we cannot generate — and we cannot
// know whether the endpoint actually enforces the scheme it advertises. Failing generation would break
// anyone running an oauth2-declaring document against an endpoint that does not enforce it, whose only
// recourse would be editing the vendor spec.
func (g *OASSchemaGenerator) buildAuthMethodsSchemaMap() (map[string]*Schema, []string, error) {
	schemes := g.doc().SecuritySchemes()

	// A header default is only meaningful when exactly one apiKey scheme exists; with several there is no
	// single correct answer, so the generated field stays required and the author chooses.
	apiKeyCount := 0
	for _, s := range schemes {
		if s.Type == SchemeTypeAPIKey && s.In == "header" {
			apiKeyCount++
		}
	}

	schemaMap := make(map[string]*Schema)
	var skipped []string
	for _, secScheme := range schemes {
		key, ok := authMethodKey(secScheme)
		if !ok {
			skipped = append(skipped, fmt.Sprintf("%s (type: %s, in: %s)", secScheme.Name, secScheme.Type, secScheme.In))
			continue
		}
		defaultHeader := ""
		if apiKeyCount == 1 {
			defaultHeader = secScheme.ParamName
		}
		authSchema, err := createSchemaForSecurityScheme(secScheme, defaultHeader)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s (%v)", secScheme.Name, err))
			continue
		}
		schemaMap[key] = authSchema
	}
	return schemaMap, skipped, nil
}

// addAuthMethods adds the `authentication` property to the configuration schema.
func addAuthMethods(schema *Schema, authSchemas map[string]*Schema) {
	// SORTED, for the same reason as the `configuration` block above: ranging authSchemas put the
	// `authentication` block's properties in a random order, so the generated Configuration CRD differed
	// between renders of the same document (#397). Keyed by scheme name, so there is no document order to
	// preserve.
	//
	// Sorted on the EMITTED name rather than the map key, so the output order matches what a reader of
	// the CRD sees. FirstToLower is not order-preserving in general -- "AToken" and "aToken" both become
	// "aToken" -- and sorting the keys instead would put them in an order the emitted names contradict.
	authMethodsProps := make([]Property, 0, len(authSchemas))
	for key, authSchema := range authSchemas {
		authMethodsProps = append(authMethodsProps, Property{Name: text.FirstToLower(key), Schema: authSchema})
	}
	sort.Slice(authMethodsProps, func(i, j int) bool { return authMethodsProps[i].Name < authMethodsProps[j].Name })

	authMethodsSchema := &Schema{
		Type:        []string{"object"},
		Description: "The authentication methods available for this API.",
		Properties:  authMethodsProps,
	}
	schema.Properties = append(schema.Properties, Property{Name: "authentication", Schema: authMethodsSchema})
}

// authMethodKey is the property name a scheme is exposed under within `authentication`, and the string
// rest-dynamic-controller switches on (auth.ToType). It is derived from the scheme KIND, not from
// SecuritySchemeInfo.Scheme: that sub-field is populated only for `type: http`, so keying by it would name
// an apiKey scheme's property "" (the empty string).
//
// The vocabulary is deliberately closed — basic, bearer, apiKey. Deriving it from the document's own scheme
// names (ApiKeyAuth, TokenAuth, ...) would make RDC's switch impossible without a second lookup table, and
// would bake vendor naming into the CR schema, so a vendor rename would become a breaking CRD change here.
func authMethodKey(info SecuritySchemeInfo) (string, bool) {
	switch {
	case info.Type == SchemeTypeHTTP && info.Scheme == "basic":
		return "basic", true
	case info.Type == SchemeTypeHTTP && info.Scheme == "bearer":
		return "bearer", true
	case info.Type == SchemeTypeAPIKey && info.In == "header":
		return "apiKey", true
	}
	return "", false
}

// createSchemaForSecurityScheme generates the JSON schema for a given security scheme.
//
// Supported: http/basic, http/bearer, and apiKey in a header. apiKey in query or cookie is deliberately not
// supported — query in particular puts credentials in URLs and access logs — and neither is oauth2 or
// openIdConnect; all of them are reported by the caller rather than dropped.
//
// defaultHeader is applied to the apiKey shape's `header` field when non-empty. The caller leaves it empty
// when the document declares SEVERAL apiKey schemes, so no default satisfies it and the author says which
// one they mean, instead of the generator picking one arbitrarily.
func createSchemaForSecurityScheme(info SecuritySchemeInfo, defaultHeader string) (*Schema, error) {
	if info.Type == SchemeTypeHTTP && info.Scheme == "basic" {
		return reflectSchema(reflect.TypeOf(BasicAuth{}))
	}

	if info.Type == SchemeTypeHTTP && info.Scheme == "bearer" {
		return reflectSchema(reflect.TypeOf(BearerAuth{}))
	}

	if info.Type == SchemeTypeAPIKey && info.In == "header" {
		sch, err := reflectSchema(reflect.TypeOf(APIKeyAuth{}))
		if err != nil {
			return nil, err
		}
		applyAPIKeyHeaderDefault(sch, defaultHeader, info)
		return sch, nil
	}

	return nil, fmt.Errorf("unsupported security scheme %q (type: %s, in: %s)", info.Name, info.Type, info.In)
}

// applyAPIKeyHeaderDefault sets the generated `header` property's default and description. With a single
// apiKey scheme the default makes the field zero-config; with several the caller passes an empty
// defaultHeader, leaving the author to choose.
//
// `header` IS REQUIRED IN BOTH CASES -- required is not what changes between the two branches, and an
// earlier version of the comment below implied it was. What changes is whether a default satisfies it.
// Kubernetes applies structural defaults BEFORE validation, so with a single scheme a Configuration that
// omits `header` is defaulted to the scheme's declared name and then passes the required check; with
// several, omitting it is rejected. The default turns a required field into an effectively optional one.
//
// Pinned by TestApiKeyHeaderIsBothRequiredAndDefaulted, and cross-checked against a real fleet: the
// openstack-ironic-operator-kog session's Ironic documents declare apiKey exclusively (7 of 7, 0 bearer),
// and their served Configuration CRDs carry the same `required: [header, tokenRef]` this renders.
func applyAPIKeyHeaderDefault(sch *Schema, defaultHeader string, info SecuritySchemeInfo) {
	for i := range sch.Properties {
		if sch.Properties[i].Name != "header" || sch.Properties[i].Schema == nil {
			continue
		}
		if defaultHeader != "" {
			sch.Properties[i].Schema.Default = defaultHeader
			sch.Properties[i].Schema.Description = fmt.Sprintf(
				"Header the credential is sent in. Defaulted from security scheme %q, which declares %q.",
				info.Name, defaultHeader)
		} else {
			sch.Properties[i].Schema.Description = "Header the credential is sent in. This document declares " +
				"more than one apiKey scheme, so there is no single correct default: set this to the header of " +
				"the scheme this configuration should use."
		}
		return
	}
}

// warnConfigurationFieldsUnresolved reports every configurationFields entry that resolved against NONE of
// its actions, naming the CAUSE per action.
//
// WHY A WARNING AND NOT SILENCE (#828): the builder omits such an entry from the generated Configuration
// CRD. Nothing failed, the RestDefinition still reaches Ready, and the author discovers it only when the
// apiserver rejects their Configuration CR for an unknown field -- three layers from the cause, naming the
// CR rather than the CRD that is missing a property.
//
// WHY THE CAUSE AND NOT JUST THE FACT: four different things used to produce one message, and only one of
// them is the author's parameter being undeclared. Telling an author to check a spelling that is correct,
// when their document is stale or they bound the entry to an action the resource does not declare, sends
// them to fix the wrong thing.
//
// RETURNED rather than logged, so it reaches the render `errors` channel at severity `warning` and appears
// in RestDefinition status -- the same route the identifier warnings take. A provider log line would not
// reach the author, who is reading a CR.
func (g *OASSchemaGenerator) warnConfigurationFieldsUnresolved() []error {
	var out []error
	for _, field := range g.resourceConfig.ConfigurationFields {
		if _, err := g.findParameterInOAS(field); err != nil {
			out = append(out, WithCodeAt(CodeConfigurationFieldUnresolved, "configurationFields."+field.FromOpenAPI.Name, fmt.Errorf(
				"configurationFields entry %q (in: %q) is omitted from the generated Configuration CRD "+
					"because it resolved against none of its actions, so setting it in a Configuration CR "+
					"will be rejected as an unknown field: %w",
				field.FromOpenAPI.Name, field.FromOpenAPI.In, err)))
		}
	}
	return out
}
