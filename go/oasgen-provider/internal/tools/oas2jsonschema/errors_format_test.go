package oas2jsonschema

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSchemaGenerationErrorOmitsAnEmptyLocation covers a defect found by reading the output on a live
// cluster, not by reading the code.
//
// Path is optional, and in practice usually absent: most emitters in this package set only Code and
// Message. The unconditional "generation error at %s: %s" then rendered "generation error at : ...",
// which reads as a missing format argument. That is a poor way to introduce a warning whose entire job
// is to be believed — a reader's first conclusion is that the warning is broken, not the RestDefinition.
func TestSchemaGenerationErrorOmitsAnEmptyLocation(t *testing.T) {
	withoutPath := SchemaGenerationError{
		Code:    CodeStatusFieldNotFound,
		Message: "status field 'metadata.tags' not found in response, defaulting to string",
	}
	got := withoutPath.Error()

	assert.NotContains(t, got, "at :", "an empty location must be omitted, not printed")
	assert.Equal(t, "generation error [StatusFieldNotFound]: status field 'metadata.tags' not found in response, defaulting to string", got)

	withPath := SchemaGenerationError{
		Path:    "identifiers.metadata.name",
		Code:    CodeIdentifierNotResolvable,
		Message: "identifier is not present in the response schema",
	}
	assert.Equal(t,
		"generation error [IdentifierNotResolvable] at identifiers.metadata.name: identifier is not present in the response schema",
		withPath.Error(),
		"a location that exists must still be shown")
}

// The status-field warnings now carry a location, because the person reading them is holding a
// RestDefinition and needs the coordinate they can act on.
func TestStatusFieldWarningsCarryALocation(t *testing.T) {
	// statusFieldPath is a method now: the stanza it names depends on which one the field is in.
	g := &OASSchemaGenerator{resourceConfig: &ResourceConfig{AdditionalStatusFields: []string{"metadata.tags"}}}
	e := SchemaGenerationError{
		Path:    g.statusFieldPath("metadata.tags"),
		Code:    CodeStatusFieldNotFound,
		Message: "status field 'metadata.tags' not found in response, defaulting to string",
	}
	assert.True(t, strings.HasPrefix(e.Error(), "generation error [StatusFieldNotFound] at additionalStatusFields.metadata.tags:"),
		"got %q", e.Error())
}

// TestSchemaWarningRendersItsCode is the matrix for issue 1235: the machine-readable code is rendered in
// brackets after the prefix (the form ParserError uses), an empty Path omits the "at" clause for BOTH types,
// and an empty Code omits the bracket rather than rendering "[]".
func TestSchemaWarningRendersItsCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"generation code+path", SchemaGenerationError{Path: "identifiers.realm", Code: CodeStatusFieldNotFound, Message: "m"},
			"generation error [StatusFieldNotFound] at identifiers.realm: m"},
		{"generation code, no path", SchemaGenerationError{Code: CodeStatusFieldNotFound, Message: "m"},
			"generation error [StatusFieldNotFound]: m"},
		{"generation no code, path", SchemaGenerationError{Path: "identifiers.realm", Message: "m"},
			"generation error at identifiers.realm: m"},
		{"generation no code, no path", SchemaGenerationError{Message: "m"},
			"generation error: m"},
		{"validation code+path", SchemaValidationError{Path: "a.b", Code: CodeMissingBaseAction, Message: "m"},
			"validation error [MissingBaseAction] at a.b: m"},
		{"validation code, no path", SchemaValidationError{Code: CodeMissingBaseAction, Message: "m"},
			"validation error [MissingBaseAction]: m"},
		{"validation no code, path", SchemaValidationError{Path: "a.b", Message: "m"},
			"validation error at a.b: m"},
		{"validation no code, no path", SchemaValidationError{Message: "m"},
			"validation error: m"},
		{"validation real whole-schema warning", SchemaValidationError{Code: CodeMissingBaseAction,
			Message: "no 'get' or 'findby' action found to serve as a base for schema validation"},
			"validation error [MissingBaseAction]: no 'get' or 'findby' action found to serve as a base for schema validation"},
		// codedError wraps a bare sentence: the code, then the path when there is one (issue 1258), then the
		// sentence, no invented prefix.
		{"coded code, no path", WithCode(CodeCELRuleDropped, errors.New("m")), "[CELRuleDropped] m"},
		{"coded code+path", WithCodeAt(CodeCELRuleDropped, "spec.x", errors.New("m")), "[CELRuleDropped] at spec.x: m"},
		{"coded empty code", WithCode("", errors.New("m")), "m"},
		{"coded empty code+path", WithCodeAt("", "spec.x", errors.New("m")), "at spec.x: m"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, c.err.Error())
			assert.NotContains(t, c.err.Error(), "[]", "an empty code must not render an empty bracket")
			assert.NotContains(t, c.err.Error(), "at :", "an empty path must not render a dangling location")
		})
	}
}

// ParserError is the exemplar the two types above now follow; this pins that it was not touched.
func TestParserErrorFormatIsUnchanged(t *testing.T) {
	assert.Equal(t, "parser error [X]: msg", ParserError{Code: "X", Message: "msg"}.Error())
	assert.Equal(t, "parser error [X]: msg: boom", ParserError{Code: "X", Message: "msg", Err: errors.New("boom")}.Error())
}

// TestRenderCodedEmptyPrefix pins renderCoded's handling of an empty prefix directly (issue 1258). The
// prefix used to be joined to the code with an unconditional "%s [%s]", so an empty prefix rendered a
// LEADING SPACE (" [Code] at p: m"). codedError is the first caller with no prefix.
func TestRenderCodedEmptyPrefix(t *testing.T) {
	cases := []struct {
		name                    string
		prefix, code, path, msg string
		want                    string
	}{
		{"empty prefix, code and path", "", "SomeCode", "spec.a[2]", "m", "[SomeCode] at spec.a[2]: m"},
		{"empty prefix, code, no path", "", "SomeCode", "", "m", "[SomeCode] m"},
		{"empty prefix, path, no code", "", "", "spec.a", "m", "at spec.a: m"},
		{"empty prefix, no code, no path is the message alone", "", "", "", "m", "m"},
		{"prefix, code and path", "generation error", "SomeCode", "spec.a", "m", "generation error [SomeCode] at spec.a: m"},
		{"prefix, no code, no path", "generation error", "", "", "m", "generation error: m"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderCoded(tc.prefix, tc.code, tc.path, tc.msg)
			assert.Equal(t, tc.want, got)
			assert.False(t, strings.HasPrefix(got, " "), "no leading space: %q", got)
		})
	}
}

// TestCodedErrorRendersItsPath pins issue 1258: the path reaches the rendered message, with no prefix word.
func TestCodedErrorRendersItsPath(t *testing.T) {
	inner := errors.New(`spec fields "x" are not sendable`)

	t.Run("with a path", func(t *testing.T) {
		err := WithCodeAt(CodeSpecFieldNotSendableByUpdate, "spec.resource.verbsDescription[2]", inner)
		assert.Equal(t, `[SpecFieldNotSendableByUpdate] at spec.resource.verbsDescription[2]: spec fields "x" are not sendable`, err.Error())
	})
	t.Run("without a path renders as before (the WithCode call sites)", func(t *testing.T) {
		assert.Equal(t, `[SpecFieldNotSendableByUpdate] spec fields "x" are not sendable`,
			WithCode(CodeSpecFieldNotSendableByUpdate, inner).Error())
		assert.Equal(t, `[SpecFieldNotSendableByUpdate] spec fields "x" are not sendable`,
			WithCodeAt(CodeSpecFieldNotSendableByUpdate, "", inner).Error())
	})
	t.Run("empty code with a path", func(t *testing.T) {
		assert.Equal(t, `at spec.a: spec fields "x" are not sendable`, WithCodeAt("", "spec.a", inner).Error())
	})
	t.Run("empty code and path is the wrapped message unchanged", func(t *testing.T) {
		assert.Equal(t, inner.Error(), WithCode("", inner).Error())
	})
	t.Run("the structured channel is unchanged", func(t *testing.T) {
		err := WithCodeAt(CodeSpecFieldNotSendableByUpdate, "spec.a", inner)
		p, ok := PathOf(err)
		assert.True(t, ok)
		assert.Equal(t, "spec.a", p)
		c, ok := CodeOf(err)
		assert.True(t, ok)
		assert.Equal(t, "SpecFieldNotSendableByUpdate", c)
	})
}
