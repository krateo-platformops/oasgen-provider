package oas2jsonschema

import (
	"encoding/json"
	"testing"

	pathparsing "github.com/krateo-platformops/oasgen-provider/internal/tools/pathparsing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoveExcludedSpecFields(t *testing.T) {
	baseSchema := func() *Schema {
		return &Schema{
			Type: []string{"object"},
			Properties: []Property{
				{Name: "pullRequestId", Schema: &Schema{Type: []string{"integer"}}},
				{Name: "maxCommentLength", Schema: &Schema{Type: []string{"integer"}}},
				{Name: "searchCriteria.creatorId", Schema: &Schema{Type: []string{"string"}}},
				{Name: "completionOptions", Schema: &Schema{
					Type: []string{"object"},
					Properties: []Property{
						{Name: "triggeredByAutoComplete", Schema: &Schema{Type: []string{"boolean"}}},
						{Name: "timeout", Schema: &Schema{Type: []string{"integer"}}},
					},
					Required: []string{"timeout"},
				}},
			},
			Required: []string{"pullRequestId", "completionOptions"},
		}
	}

	testCases := []struct {
		name           string
		schema         *Schema
		excludedFields []string
		expectedSchema *Schema
		expectedWarns  int
	}{
		{
			name:           "should remove multiple top-level fields",
			schema:         baseSchema(),
			excludedFields: []string{"pullRequestId", "maxCommentLength"},
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "searchCriteria.creatorId", Schema: &Schema{Type: []string{"string"}}},
					{Name: "completionOptions", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "triggeredByAutoComplete", Schema: &Schema{Type: []string{"boolean"}}},
							{Name: "timeout", Schema: &Schema{Type: []string{"integer"}}},
						},
						Required: []string{"timeout"},
					}},
				},
				Required: []string{"completionOptions"},
			},
		},
		{
			name:           "should remove a nested field using dot notation",
			schema:         baseSchema(),
			excludedFields: []string{"completionOptions.triggeredByAutoComplete"},
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "pullRequestId", Schema: &Schema{Type: []string{"integer"}}},
					{Name: "maxCommentLength", Schema: &Schema{Type: []string{"integer"}}},
					{Name: "searchCriteria.creatorId", Schema: &Schema{Type: []string{"string"}}},
					{Name: "completionOptions", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "timeout", Schema: &Schema{Type: []string{"integer"}}},
						},
						Required: []string{"timeout"},
					}},
				},
				Required: []string{"pullRequestId", "completionOptions"},
			},
		},
		{
			name:           "should remove a field with a literal dot using bracket notation",
			schema:         baseSchema(),
			excludedFields: []string{"['searchCriteria.creatorId']"},
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "pullRequestId", Schema: &Schema{Type: []string{"integer"}}},
					{Name: "maxCommentLength", Schema: &Schema{Type: []string{"integer"}}},
					{Name: "completionOptions", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "triggeredByAutoComplete", Schema: &Schema{Type: []string{"boolean"}}},
							{Name: "timeout", Schema: &Schema{Type: []string{"integer"}}},
						},
						Required: []string{"timeout"},
					}},
				},
				Required: []string{"pullRequestId", "completionOptions"},
			},
		},
		{
			name:           "should handle a mix of notations",
			schema:         baseSchema(),
			excludedFields: []string{"maxCommentLength", "completionOptions.triggeredByAutoComplete", "['searchCriteria.creatorId']"},
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "pullRequestId", Schema: &Schema{Type: []string{"integer"}}},
					{Name: "completionOptions", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "timeout", Schema: &Schema{Type: []string{"integer"}}},
						},
						Required: []string{"timeout"},
					}},
				},
				Required: []string{"pullRequestId", "completionOptions"},
			},
		},
		{
			name:           "should do nothing if excludedFields is empty",
			schema:         baseSchema(),
			excludedFields: []string{},
			expectedSchema: baseSchema(),
		},
		{
			name:           "should generate warnings for fields that are not found",
			schema:         baseSchema(),
			excludedFields: []string{"nonExistentField", "completionOptions.nonExistent"},
			expectedSchema: baseSchema(),
			expectedWarns:  2,
		},
		{
			name:           "should generate a warning for invalid path syntax",
			schema:         baseSchema(),
			excludedFields: []string{"['unclosed.bracket"},
			expectedSchema: baseSchema(),
			expectedWarns:  1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			g := &OASSchemaGenerator{
				generatorConfig: DefaultGeneratorConfig(), // Initialize the config
				resourceConfig: &ResourceConfig{
					ExcludedSpecFields: tc.excludedFields,
				},
			}

			// Act
			warnings := g.removeExcludedSpecFields(tc.schema, nil)

			// Assert
			assert.Equal(t, tc.expectedSchema, tc.schema)
			assert.Len(t, warnings, tc.expectedWarns)
		})
	}
}

func TestRemoveConfiguredFields(t *testing.T) {
	t.Attr("okf-feature", "configuration-fields")
	baseSchema := func() *Schema {
		return &Schema{
			Type: []string{"object"},
			Properties: []Property{
				{Name: "apiKey", Schema: &Schema{Type: []string{"string"}}},
				{Name: "auth.token", Schema: &Schema{Type: []string{"string"}}}, // note the dot in the name (literal dot)
				{Name: "credentials", Schema: &Schema{
					Type: []string{"object"},
					Properties: []Property{
						{Name: "user", Schema: &Schema{Type: []string{"string"}}},
						{Name: "pass", Schema: &Schema{Type: []string{"string"}}},
					},
				}},
			},
			Required: []string{"apiKey"},
		}
	}

	testCases := []struct {
		name             string
		schema           *Schema
		configuredFields []ConfigurationField
		expectedSchema   *Schema
		expectedWarns    int
	}{
		{
			name:   "should remove a simple configured field",
			schema: baseSchema(),
			configuredFields: []ConfigurationField{
				{FromOpenAPI: FromOpenAPI{Name: "apiKey"}},
			},
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "auth.token", Schema: &Schema{Type: []string{"string"}}},
					{Name: "credentials", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "user", Schema: &Schema{Type: []string{"string"}}},
							{Name: "pass", Schema: &Schema{Type: []string{"string"}}},
						},
					}},
				},
				Required: []string{},
			},
		},
		{
			name:   "should remove a nested configured field",
			schema: baseSchema(),
			configuredFields: []ConfigurationField{
				{FromOpenAPI: FromOpenAPI{Name: "credentials.user"}},
			},
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "apiKey", Schema: &Schema{Type: []string{"string"}}},
					{Name: "auth.token", Schema: &Schema{Type: []string{"string"}}},
					{Name: "credentials", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "pass", Schema: &Schema{Type: []string{"string"}}},
						},
					}},
				},
				Required: []string{"apiKey"},
			},
		},
		{
			name:   "should remove a configured field with a literal dot",
			schema: baseSchema(),
			configuredFields: []ConfigurationField{
				{FromOpenAPI: FromOpenAPI{Name: "['auth.token']"}},
			},
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "apiKey", Schema: &Schema{Type: []string{"string"}}},
					{Name: "credentials", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "user", Schema: &Schema{Type: []string{"string"}}},
							{Name: "pass", Schema: &Schema{Type: []string{"string"}}},
						},
					}},
				},
				Required: []string{"apiKey"},
			},
		},
		{
			name:             "should do nothing if configuredFields is empty",
			schema:           baseSchema(),
			configuredFields: []ConfigurationField{},
			expectedSchema:   baseSchema(),
		},
		{
			name:   "should generate a warning for a configured field that is not found",
			schema: baseSchema(),
			configuredFields: []ConfigurationField{
				{FromOpenAPI: FromOpenAPI{Name: "nonExistent"}},
			},
			expectedSchema: baseSchema(),
			expectedWarns:  1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			g := &OASSchemaGenerator{
				generatorConfig: DefaultGeneratorConfig(),
				resourceConfig: &ResourceConfig{
					ConfigurationFields: tc.configuredFields,
				},
			}

			// Act
			warnings := g.removeConfiguredFields(tc.schema)

			// Assert
			require.Equal(t, tc.expectedSchema, tc.schema, "The schema was not modified as expected.")
			assert.Len(t, warnings, tc.expectedWarns)
		})
	}
}

func TestAddParametersToSpec(t *testing.T) {
	baseSchema := &Schema{
		Type:       []string{"object"},
		Properties: []Property{{Name: "existingProp", Schema: &Schema{Type: []string{"string"}}}},
	}

	mockDoc := &mockOASDocument{
		Paths: map[string]*mockPathItem{
			"/path1": {Ops: map[string]Operation{
				"get": &mockOperation{Parameters: []ParameterInfo{
					{Name: "param1", In: "query", Schema: &Schema{Type: []string{"string"}}, Required: true},
					{Name: "commonParam", In: "query", Schema: &Schema{Type: []string{"string"}}},
				}},
			}},
			"/path2": {Ops: map[string]Operation{
				"post": &mockOperation{Parameters: []ParameterInfo{
					{Name: "param2", In: "header", Schema: &Schema{Type: []string{"integer"}}},
					{Name: "commonParam", In: "query", Schema: &Schema{Type: []string{"string"}}},  // Duplicate
					{Name: "existingProp", In: "query", Schema: &Schema{Type: []string{"string"}}}, // Name collision
					{Name: "Authorization", In: "header", Schema: &Schema{Type: []string{"string"}}},
				}},
			}},
		},
	}

	g := &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(), // the same-document comparison (issue 1249) reads it
		docs:            NewDocumentSet(mockDoc),  // Inject the mock document
		resourceConfig: &ResourceConfig{
			Verbs: []Verb{
				{Path: "/path1", Method: "get"},
				{Path: "/path2", Method: "post"},
			},
		},
	}

	schema := baseSchema.deepCopy()
	_, _, _ = g.addParametersToSpec(schema)

	// Assertions
	props := schema.Properties
	propMap := make(map[string]Property)
	for _, p := range props {
		propMap[p.Name] = p
	}

	assert.Len(t, props, 4, "Should have existing prop + 3 new params")
	assert.Contains(t, propMap, "param1", "Should have added param1")
	assert.Contains(t, propMap, "param2", "Should have added param2")
	assert.Contains(t, propMap, "commonParam", "Should have added commonParam")
	assert.NotContains(t, propMap, "Authorization", "Should have skipped Authorization header")

	assert.Equal(t, "PARAMETER: query", propMap["param1"].Schema.Description, "Description should be set correctly")
	assert.Equal(t, "PARAMETER: header", propMap["param2"].Schema.Description, "Description should be set correctly")

	assert.Len(t, schema.Required, 1, "Should have 1 required field")
	assert.Equal(t, "param1", schema.Required[0])
}

func TestAddConfigurationRefToSpec(t *testing.T) {
	// Arrange
	schema := &Schema{
		Type:       []string{"object"},
		Properties: []Property{},
		Required:   []string{},
	}

	// Act
	addConfigurationRefToSpec(schema)

	// Assert
	require.Len(t, schema.Properties, 1)
	prop := schema.Properties[0]
	assert.Equal(t, "configurationRef", prop.Name)
	assert.Equal(t, "object", prop.Schema.Type[0])
	assert.Contains(t, prop.Schema.Description, "A reference to the Configuration CR")

	require.Len(t, prop.Schema.Properties, 2)
	assert.Equal(t, "name", prop.Schema.Properties[0].Name)
	assert.Equal(t, "namespace", prop.Schema.Properties[1].Name)

	assert.Equal(t, []string{"name"}, prop.Schema.Required)
	assert.Equal(t, []string{"configurationRef"}, schema.Required)
}

func TestAddIdentifiersToSpec(t *testing.T) {
	testCases := []struct {
		name           string
		initialSchema  *Schema
		identifiers    []string
		expectedSchema *Schema
	}{
		{
			name: "Add a new identifier",
			initialSchema: &Schema{
				Type:       []string{"object"},
				Properties: []Property{{Name: "prop1", Schema: &Schema{Type: []string{"string"}}}},
			},
			identifiers: []string{"id"},
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "prop1", Schema: &Schema{Type: []string{"string"}}},
					{Name: "id", Schema: &Schema{Description: "IDENTIFIER: id", Type: []string{"string"}}},
				},
			},
		},
		{
			name: "Identifier already exists",
			initialSchema: &Schema{
				Type:       []string{"object"},
				Properties: []Property{{Name: "id", Schema: &Schema{Type: []string{"string"}, Description: "Original Description."}}},
			},
			identifiers: []string{"id"},
			expectedSchema: &Schema{
				Type:       []string{"object"},
				Properties: []Property{{Name: "id", Schema: &Schema{Type: []string{"string"}, Description: "Original Description. (IDENTIFIER: id)"}}},
			},
		},
		{
			name:           "Empty identifiers list",
			initialSchema:  &Schema{Type: []string{"object"}, Properties: []Property{}},
			identifiers:    []string{},
			expectedSchema: &Schema{Type: []string{"object"}, Properties: []Property{}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			addIdentifiersToSpec(tc.initialSchema, tc.identifiers)
			assert.Equal(t, tc.expectedSchema, tc.initialSchema)
		})
	}
}

func TestIsAuthorizationHeader(t *testing.T) {
	testCases := []struct {
		name     string
		param    ParameterInfo
		expected bool
	}{
		{name: "Exact match", param: ParameterInfo{In: "header", Name: "Authorization"}, expected: true},
		{name: "Lowercase", param: ParameterInfo{In: "header", Name: "authorization"}, expected: true},
		{name: "With prefix", param: ParameterInfo{In: "header", Name: "X-Authorization"}, expected: true},
		{name: "Not in header", param: ParameterInfo{In: "query", Name: "Authorization"}, expected: false},
		{name: "Different header", param: ParameterInfo{In: "header", Name: "Content-Type"}, expected: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, isAuthorizationHeader(tc.param))
		})
	}
}

// TestBuildSpecSchema ensures all its internal steps (adding parameters, config refs, and removing fields)
// work together correctly to produce a final, valid spec schema.
func TestBuildSpecSchema(t *testing.T) {
	// Arrange
	mockDoc := &mockOASDocument{
		Paths: map[string]*mockPathItem{
			"/items": {
				Ops: map[string]Operation{
					"post": &mockOperation{ // This will be the base schema
						RequestBody: RequestBodyInfo{
							Content: map[string]*Schema{
								"application/json": {
									Type: []string{"object"},
									Properties: []Property{
										{Name: "name", Schema: &Schema{Type: []string{"string"}}},
										{Name: "details", Schema: &Schema{
											Type: []string{"object"},
											Properties: []Property{
												{Name: "color", Schema: &Schema{Type: []string{"string"}}},
												{Name: "weight", Schema: &Schema{Type: []string{"number"}}},
											},
										}},
									},
									Required: []string{"name"},
								},
							},
						},
						Parameters: []ParameterInfo{
							{Name: "X-Tenant-ID", In: "header", Schema: &Schema{Type: []string{"string"}}}, // This will be a configured field
						},
					},
				},
			},
			"/items/{id}": {
				Ops: map[string]Operation{
					"get": &mockOperation{
						Parameters: []ParameterInfo{
							{Name: "id", In: "path", Schema: &Schema{Type: []string{"string"}}}, // This will be an identifier
							{Name: "verbose", In: "query", Schema: &Schema{Type: []string{"boolean"}}},
							{Name: "Authorization", In: "header", Schema: &Schema{Type: []string{"string"}}}, // Should be skipped
						},
					},
				},
			},
		},
		securitySchemes: []SecuritySchemeInfo{
			{Name: "BearerAuth", Type: SchemeTypeHTTP, Scheme: "bearer"},
		},
	}

	generatorConfig := DefaultGeneratorConfig()

	resourceConfig := &ResourceConfig{
		Verbs: []Verb{
			{Action: "create", Method: "post", Path: "/items"},
			{Action: "get", Method: "get", Path: "/items/{id}"},
		},
		Identifiers: []string{"fieldOnlyInResponseAndShouldNotBeAdded", "name"},
		ConfigurationFields: []ConfigurationField{
			{FromOpenAPI: FromOpenAPI{Name: "X-Tenant-ID", In: "header"}},
		},
		ExcludedSpecFields: []string{"details.weight"}, // Exclude a nested field
	}

	g := NewOASSchemaGenerator(mockDoc, generatorConfig, resourceConfig)

	// Act
	specBytes, warnings, err := g.BuildSpecSchema()

	// Assert
	require.NoError(t, err)
	require.Empty(t, warnings)
	require.NotNil(t, specBytes)

	var schemaMap map[string]interface{}
	err = json.Unmarshal(specBytes, &schemaMap)
	require.NoError(t, err, "Generated schema should be valid JSON")

	// 1. Check for base schema properties
	properties := schemaMap["properties"].(map[string]interface{})
	assert.Contains(t, properties, "name", "Should contain 'name' from base schema")
	assert.Contains(t, properties, "details", "Should contain 'details' object from base schema")

	// 2. Check for added parameters
	assert.Contains(t, properties, "verbose", "Should contain 'verbose' parameter from 'get' operation")
	verboseProp := properties["verbose"].(map[string]interface{})
	assert.Equal(t, "boolean", verboseProp["type"])
	assert.Contains(t, verboseProp["description"], "PARAMETER: query")

	// 3. Check for non-added identifiers (since by default they are not added to spec) and for field that is both identifier and part of base schema
	assert.NotContains(t, properties, "fieldOnlyInResponseAndShouldNotBeAdded", "Should NOT contain 'fieldOnlyInResponseAndShouldNotBeAdded' identifier")
	assert.Contains(t, properties, "name", "Should contain 'name' since it is an identifer but it is added since it is a part of the base schema")

	// 4. Check for added configurationRef
	assert.Contains(t, properties, "configurationRef", "Should contain 'configurationRef'")
	configRef := properties["configurationRef"].(map[string]interface{})
	assert.Equal(t, "object", configRef["type"])

	// 5. Check for removed configured fields
	assert.NotContains(t, properties, "X-Tenant-ID", "Should NOT contain configured field 'X-Tenant-ID'")

	// 6. Check for removed excluded fields
	detailsProp := properties["details"].(map[string]interface{})
	detailsSubProps := detailsProp["properties"].(map[string]interface{})
	assert.Contains(t, detailsSubProps, "color", "Details object should still contain 'color'")
	assert.NotContains(t, detailsSubProps, "weight", "Should NOT contain excluded field 'details.weight'")

	// 7. Check required fields
	required := schemaMap["required"].([]interface{})
	assert.ElementsMatch(t, []interface{}{"name", "configurationRef"}, required, "Required fields should be correct")

	// 8. Check that Authorization header was skipped
	assert.NotContains(t, properties, "Authorization", "Should NOT contain 'Authorization' header")
}

func TestRemoveFieldAtPath(t *testing.T) {
	gen := &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
	}

	testCases := []struct {
		name             string
		initialSchema    *Schema
		pathToRemove     string
		expectedSchema   *Schema
		expectedFound    bool
		expectParseError bool
	}{
		{
			name: "Remove simple nested field",
			initialSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "a", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "b", Schema: &Schema{Type: []string{"string"}}},
							{Name: "c", Schema: &Schema{Type: []string{"string"}}},
						},
						Required: []string{"b"},
					}},
				},
			},
			pathToRemove: "a.b",
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "a", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "c", Schema: &Schema{Type: []string{"string"}}},
						},
						Required: []string{},
					}},
				},
			},
			expectedFound: true,
		},
		{
			name: "Remove field with literal dot in name",
			initialSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "searchCriteria.creatorId", Schema: &Schema{Type: []string{"string"}}},
					{Name: "otherField", Schema: &Schema{Type: []string{"string"}}},
				},
				Required: []string{"searchCriteria.creatorId"},
			},
			pathToRemove: "['searchCriteria.creatorId']",
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "otherField", Schema: &Schema{Type: []string{"string"}}},
				},
				Required: []string{},
			},
			expectedFound: true,
		},
		{
			name: "Remove nested field under a field with a literal dot",
			initialSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "a.b", Schema: &Schema{
						Type: []string{"object"},
						Properties: []Property{
							{Name: "leaf", Schema: &Schema{Type: []string{"string"}}},
						},
					}},
					{Name: "other", Schema: &Schema{Type: []string{"string"}}},
				},
			},
			pathToRemove: "['a.b'].leaf",
			expectedSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "a.b", Schema: &Schema{
						Type:       []string{"object"},
						Properties: []Property{},
					}},
					{Name: "other", Schema: &Schema{Type: []string{"string"}}},
				},
			},
			expectedFound: true,
		},
		{
			name: "Path not found - simple",
			initialSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "a", Schema: &Schema{Type: []string{"string"}}},
				},
			},
			pathToRemove: "a.b",
			expectedSchema: &Schema{ // Unchanged
				Type: []string{"object"},
				Properties: []Property{
					{Name: "a", Schema: &Schema{Type: []string{"string"}}},
				},
			},
			expectedFound: false,
		},
		{
			name: "Path not found - literal dot name does not exist",
			initialSchema: &Schema{
				Type: []string{"object"},
				Properties: []Property{
					{Name: "a.b", Schema: &Schema{Type: []string{"string"}}},
				},
			},
			pathToRemove: "['c.d']",
			expectedSchema: &Schema{ // Unchanged
				Type: []string{"object"},
				Properties: []Property{
					{Name: "a.b", Schema: &Schema{Type: []string{"string"}}},
				},
			},
			expectedFound: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pathSegments, err := pathparsing.ParsePath(tc.pathToRemove)
			if tc.expectParseError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			// Use a deep copy to avoid modifying the original test case data
			schemaToModify := tc.initialSchema.deepCopy()

			found := gen.removeFieldAtPath(schemaToModify, pathSegments)

			assert.Equal(t, tc.expectedFound, found)
			assert.Equal(t, tc.expectedSchema, schemaToModify)
		})
	}
}

// TestBuildSpecSchema_ReadOnlyResource covers #75: a resource whose OAS exposes only findby/get -- no
// create -- produced a spec containing nothing but its path parameters and configurationRef, because the
// spec is derived from the create request body and there isn't one. Its declared identifiers then named
// fields that existed nowhere, so findby could never match and get could never bind its {id}: the two
// paths block each other and the resource is generated, admitted, and non-functional.
//
// Reproduces the reported shape: Aruba's read-only LoadBalancer, identified by name, listed under a
// projectId path parameter.
func TestBuildSpecSchema_ReadOnlyResource(t *testing.T) {
	newDoc := func(listItem []Property) *mockOASDocument {
		return &mockOASDocument{
			Paths: map[string]*mockPathItem{
				"/projects/{projectId}/loadBalancers": {Ops: map[string]Operation{
					"get": &mockOperation{
						Parameters: []ParameterInfo{
							{Name: "projectId", In: "path", Schema: &Schema{Type: []string{"string"}}, Required: true},
						},
						Responses: map[int]ResponseInfo{
							200: {Content: map[string]*Schema{
								"application/json": {Type: []string{"object"}, Properties: listItem},
							}},
						},
					},
				}},
			},
		}
	}

	verbs := []Verb{{Action: ActionFindBy, Path: "/projects/{projectId}/loadBalancers", Method: "get"}}

	t.Run("identifier is materialised into the spec as a selector", func(t *testing.T) {
		g := &OASSchemaGenerator{
			docs: NewDocumentSet(newDoc([]Property{
				{Name: "name", Schema: &Schema{Type: []string{"string"}}},
				{Name: "id", Schema: &Schema{Type: []string{"string"}}},
			})),
			generatorConfig: DefaultGeneratorConfig(),
			resourceConfig:  &ResourceConfig{Verbs: verbs, Identifiers: []string{"name"}},
		}

		out, warnings, err := g.BuildSpecSchema()
		require.NoError(t, err)
		require.NotNil(t, out)

		var got map[string]interface{}
		require.NoError(t, json.Unmarshal(out, &got))
		props, _ := got["properties"].(map[string]interface{})

		// Before the fix these were exactly ["projectId"] (plus configurationRef where auth applies),
		// and a CR carrying spec.name was rejected: unknown field "spec.name".
		assert.Contains(t, props, "name", "the identifier must be expressible in the spec, or nothing can select the object")
		assert.Contains(t, props, "projectId", "path parameters are still projected")

		for _, w := range warnings {
			if ge, ok := w.(SchemaGenerationError); ok {
				assert.NotEqual(t, CodeIdentifierNotResolvable, ge.Code,
					"name IS present in the findby response schema, so it must not warn")
			}
		}
	})

	t.Run("identifier type is taken from the response schema, not forced to string", func(t *testing.T) {
		g := &OASSchemaGenerator{
			docs: NewDocumentSet(newDoc([]Property{
				{Name: "serial", Schema: &Schema{Type: []string{"integer"}}},
			})),
			generatorConfig: DefaultGeneratorConfig(),
			resourceConfig:  &ResourceConfig{Verbs: verbs, Identifiers: []string{"serial"}},
		}

		out, _, err := g.BuildSpecSchema()
		require.NoError(t, err)

		var got map[string]interface{}
		require.NoError(t, json.Unmarshal(out, &got))
		props := got["properties"].(map[string]interface{})
		serial := props["serial"].(map[string]interface{})
		assert.Equal(t, "integer", serial["type"], "a numeric identifier must stay numeric")
	})

	t.Run("identifier absent from the response schema warns", func(t *testing.T) {
		g := &OASSchemaGenerator{
			docs: NewDocumentSet(newDoc([]Property{
				{Name: "id", Schema: &Schema{Type: []string{"string"}}},
			})),
			generatorConfig: DefaultGeneratorConfig(),
			resourceConfig:  &ResourceConfig{Verbs: verbs, Identifiers: []string{"nonexistent"}},
		}

		_, warnings, err := g.BuildSpecSchema()
		require.NoError(t, err)

		var found bool
		for _, w := range warnings {
			if ge, ok := w.(SchemaGenerationError); ok && ge.Code == CodeIdentifierNotResolvable {
				found = true
			}
		}
		assert.True(t, found, "an identifier naming no field of the listed items can never match; that must be reported, not silently accepted")
	})

	t.Run("a resource WITH a create verb is unaffected", func(t *testing.T) {
		doc := newDoc([]Property{{Name: "name", Schema: &Schema{Type: []string{"string"}}}})
		doc.Paths["/projects/{projectId}/loadBalancers"].Ops["post"] = &mockOperation{
			RequestBody: RequestBodyInfo{Content: map[string]*Schema{
				"application/json": {Type: []string{"object"}, Properties: []Property{
					{Name: "displayName", Schema: &Schema{Type: []string{"string"}}},
				}},
			}},
		}
		g := &OASSchemaGenerator{
			docs:            NewDocumentSet(doc),
			generatorConfig: DefaultGeneratorConfig(),
			resourceConfig: &ResourceConfig{
				Verbs: append(verbs, Verb{Action: ActionCreate, Path: "/projects/{projectId}/loadBalancers", Method: "post"}),
				// 'name' is NOT in the create body: with a create verb present the selector logic must not
				// run, so the spec keeps deriving purely from that body plus parameters.
				Identifiers: []string{"name"},
			},
		}

		out, _, err := g.BuildSpecSchema()
		require.NoError(t, err)

		var got map[string]interface{}
		require.NoError(t, json.Unmarshal(out, &got))
		props := got["properties"].(map[string]interface{})
		assert.Contains(t, props, "displayName", "the create body still drives the spec")
		assert.NotContains(t, props, "name", "selector materialisation must apply ONLY to read-only resources")
	})
}

// TestBuildSpecSchema_NestedIdentifierSelector covers #106: a DOTTED identifier was emitted as a flat
// property literally named "metadata.name", while RDC reads identifiers as nested paths (isInResource
// splits on "." and walks spec -> metadata -> name). The two could never agree, so findby matched
// nothing for any read-only resource with a nested identifier -- silently, on a CR reporting Ready.
//
// It shipped in 0.22.x because the #75 test modelled a FLAT findby item, where a flat emitted key looks
// correct. This one uses the envelope shape real APIs return -- {total, values:[{metadata:{...}}]} --
// which is what makes the difference observable.
func TestBuildSpecSchema_NestedIdentifierSelector(t *testing.T) {
	// The shape Aruba (and most metadata-wrapped APIs) actually return.
	envelopeItem := []Property{
		{Name: "metadata", Schema: &Schema{
			Type: []string{"object"},
			Properties: []Property{
				{Name: "id", Schema: &Schema{Type: []string{"string"}}},
				{Name: "name", Schema: &Schema{Type: []string{"string"}}},
				{Name: "serial", Schema: &Schema{Type: []string{"integer"}}},
			},
		}},
		{Name: "status", Schema: &Schema{Type: []string{"object"}}},
	}
	doc := &mockOASDocument{
		Paths: map[string]*mockPathItem{
			"/projects/{projectId}/cloudServers": {Ops: map[string]Operation{
				"get": &mockOperation{
					Parameters: []ParameterInfo{
						{Name: "projectId", In: "path", Schema: &Schema{Type: []string{"string"}}, Required: true},
					},
					Responses: map[int]ResponseInfo{
						200: {Content: map[string]*Schema{
							"application/json": {Type: []string{"array"}, Items: &Schema{Type: []string{"object"}, Properties: envelopeItem}},
						}},
					},
				},
			}},
		},
	}
	verbs := []Verb{{Action: ActionFindBy, Path: "/projects/{projectId}/cloudServers", Method: "get"}}

	t.Run("dotted identifier nests instead of becoming a flat dotted key", func(t *testing.T) {
		g := &OASSchemaGenerator{
			docs:            NewDocumentSet(doc),
			generatorConfig: DefaultGeneratorConfig(),
			resourceConfig:  &ResourceConfig{Verbs: verbs, Identifiers: []string{"metadata.name"}},
		}
		out, _, err := g.BuildSpecSchema()
		require.NoError(t, err)

		var got map[string]interface{}
		require.NoError(t, json.Unmarshal(out, &got))
		props := got["properties"].(map[string]interface{})

		assert.NotContains(t, props, "metadata.name",
			"a flat key containing a dot is unreadable by RDC, which walks spec->metadata->name (#106)")
		require.Contains(t, props, "metadata", "the identifier must nest under a real metadata object")

		md := props["metadata"].(map[string]interface{})
		mdProps, ok := md["properties"].(map[string]interface{})
		require.True(t, ok, "metadata must be an object with properties")
		assert.Contains(t, mdProps, "name", "the leaf must exist at the nested path RDC reads")
	})

	t.Run("nested identifier keeps its declared type", func(t *testing.T) {
		g := &OASSchemaGenerator{
			docs:            NewDocumentSet(doc),
			generatorConfig: DefaultGeneratorConfig(),
			resourceConfig:  &ResourceConfig{Verbs: verbs, Identifiers: []string{"metadata.serial"}},
		}
		out, _, err := g.BuildSpecSchema()
		require.NoError(t, err)

		var got map[string]interface{}
		require.NoError(t, json.Unmarshal(out, &got))
		md := got["properties"].(map[string]interface{})["metadata"].(map[string]interface{})
		serial := md["properties"].(map[string]interface{})["serial"].(map[string]interface{})
		assert.Equal(t, "integer", serial["type"],
			"the type must be resolved by walking the same nested path, not defaulted to string")
	})

	t.Run("a nested identifier that really is absent still warns", func(t *testing.T) {
		g := &OASSchemaGenerator{
			docs:            NewDocumentSet(doc),
			generatorConfig: DefaultGeneratorConfig(),
			resourceConfig:  &ResourceConfig{Verbs: verbs, Identifiers: []string{"metadata.nonexistent"}},
		}
		_, warnings, err := g.BuildSpecSchema()
		require.NoError(t, err)

		var found bool
		for _, w := range warnings {
			if ge, ok := w.(SchemaGenerationError); ok && ge.Code == CodeIdentifierNotResolvable {
				found = true
			}
		}
		assert.True(t, found, "the warning must still discriminate a genuinely absent nested identifier")
	})
}
