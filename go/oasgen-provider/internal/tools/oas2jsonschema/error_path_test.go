package oas2jsonschema

import (
	"errors"
	"testing"
)

// The structured `field` channel in the render output reads SchemaGenerationError.Path. These tests pin
// that an emitter which already knows the field it is talking about puts it there, not only in the prose.

func assertPath(t *testing.T, err error, want string) {
	t.Helper()
	var ge SchemaGenerationError
	if errors.As(err, &ge) {
		if ge.Path != want {
			t.Errorf("Path = %q, want %q (message %q)", ge.Path, want, ge.Message)
		}
		return
	}
	got, ok := PathOf(err)
	if !ok || got != want {
		t.Errorf("PathOf = %q (ok=%v), want %q (error %q)", got, ok, want, err)
	}
}

func TestExcludedSpecFieldWarningsCarryThePath(t *testing.T) {
	g := &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		resourceConfig:  &ResourceConfig{ExcludedSpecFields: []string{"projectId", "ghost"}},
	}
	schema := &Schema{
		Type:       []string{"object"},
		Properties: []Property{{Name: "projectId", Schema: &Schema{Type: []string{"string"}}}},
	}
	warnings := g.removeExcludedSpecFields(schema, map[string]bool{"projectId": true})
	if len(warnings) != 2 {
		t.Fatalf("warnings = %d, want 2 (required refusal, not found): %v", len(warnings), warnings)
	}
	assertPath(t, warnings[0], "spec.projectId")
	assertPath(t, warnings[1], "spec.ghost")
}

func TestConfiguredFieldNotFoundCarriesThePath(t *testing.T) {
	g := &OASSchemaGenerator{
		generatorConfig: DefaultGeneratorConfig(),
		resourceConfig: &ResourceConfig{ConfigurationFields: []ConfigurationField{
			{FromOpenAPI: FromOpenAPI{Name: "ghost", In: "query"}},
		}},
	}
	warnings := g.removeConfiguredFields(&Schema{Type: []string{"object"}})
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want 1: %v", len(warnings), warnings)
	}
	assertPath(t, warnings[0], "configurationFields.ghost")
}

func TestIncludeTreeErrorsCarryThePath(t *testing.T) {
	_, err := buildIncludeTree([]string{"a[unterminated"})
	if err == nil {
		t.Fatal("want an error for an unparseable included path")
	}
	assertPath(t, err, "spec.a[unterminated")
}

func TestParameterValidationConflictCarriesThePath(t *testing.T) {
	existing := &Schema{Type: []string{"string"}, Pattern: "^a"}
	param := &Schema{Type: []string{"string"}, Pattern: "^b"}
	warnings := reconcileParameterValidation(existing, param, "ref", "get")
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want 1", len(warnings))
	}
	assertPath(t, warnings[0], "spec.ref")
	if code, ok := CodeOf(warnings[0]); !ok || code != string(CodeParameterValidationConflict) {
		t.Errorf("code = %q, want it preserved", code)
	}
}

func TestWithCodeAtRendersTheCodeAndKeepsTheWrappedMessage(t *testing.T) {
	inner := errors.New("boom")
	err := WithCodeAt(CodeFieldNotFound, "spec.x", inner)
	if err.Error() != "[FieldNotFound] at spec.x: boom" {
		t.Errorf("message = %q, want the code in brackets, the path, then the wrapped message", err.Error())
	}
	if p, _ := PathOf(err); p != "spec.x" {
		t.Errorf("PathOf = %q", p)
	}
	if _, ok := PathOf(WithCode(CodeFieldNotFound, inner)); ok {
		t.Error("WithCode alone must carry no path")
	}
}
