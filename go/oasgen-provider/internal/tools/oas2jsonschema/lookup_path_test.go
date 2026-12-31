package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lookupDoc is a document with exactly one path carrying exactly the given methods.
func lookupDoc(path string, methods ...string) *mockOASDocument {
	ops := map[string]Operation{}
	for _, m := range methods {
		ops[m] = &mockOperation{}
	}
	return &mockOASDocument{Paths: map[string]*mockPathItem{path: {Ops: ops}}}
}

func lookupGenerator(docs *DocumentSet, lookups ...DependentLookup) *OASSchemaGenerator {
	return NewOASSchemaGeneratorFromSet(docs, DefaultGeneratorConfig(), &ResourceConfig{DependentLookups: lookups})
}

// TestValidateLookupPaths: each arm is its own case. The path /branches exists ONLY in the override
// document, /repos ONLY in the default, so a check that read the wrong document answers wrongly rather than
// agreeing by accident. A bad path is a WARNING (loud at runtime), not a refusal; see ValidateLookupPaths.
func TestValidateLookupPaths(t *testing.T) {
	t.Attr("okf-feature", "dependent-lookups")
	def := lookupDoc("/repos", "get")
	override := lookupDoc("/branches", "get")
	overrideSet := func() *DocumentSet {
		return NewDocumentSet(def).WithLookupOverrides(map[string]OASDocument{"branch": override})
	}

	t.Run("arm 1: no override, path exists in the default document", func(t *testing.T) {
		g := lookupGenerator(NewDocumentSet(def), DependentLookup{Name: "repo", Method: "GET", Path: "/repos"})
		res, warns, err := g.ValidateLookupPaths()
		require.NoError(t, err)
		assert.Empty(t, warns)
		assert.Equal(t, LookupPathCheck{Declared: 1, Checked: 1}, res)
		t.Logf("checked %d of %d lookups", res.Checked, res.Declared)
	})

	t.Run("arm 2: override, path exists only in the override document", func(t *testing.T) {
		g := lookupGenerator(overrideSet(), DependentLookup{Name: "branch", Method: "GET", Path: "/branches", OASPath: "other.yaml"})
		res, warns, err := g.ValidateLookupPaths()
		require.NoError(t, err)
		assert.Empty(t, warns, "the path is in the lookup's own document; resolving against the default would warn")
		assert.Equal(t, LookupPathCheck{Declared: 1, Checked: 1}, res)
	})

	t.Run("arm 3: path in neither document warns with the new code", func(t *testing.T) {
		g := lookupGenerator(overrideSet(), DependentLookup{Name: "branch", Method: "GET", Path: "/nowhere", OASPath: "other.yaml"})
		_, warns, err := g.ValidateLookupPaths()
		require.NoError(t, err, "a bad path is a warning, never a refusal")
		require.Len(t, warns, 1)
		code, ok := CodeOf(warns[0])
		require.True(t, ok)
		assert.Equal(t, string(CodeLookupPathNotFound), code)
		assert.NotEqual(t, string(CodeLookupNotFound), code)
		assert.Contains(t, warns[0].Error(), `is not declared in`)
		assert.Contains(t, warns[0].Error(), "1 of 1")
		path, _ := PathOf(warns[0])
		assert.Equal(t, "spec.resource.dependentLookups[0].path", path)
	})

	t.Run("an override lookup is not satisfied by a path that exists only in the default document", func(t *testing.T) {
		g := lookupGenerator(overrideSet(), DependentLookup{Name: "branch", Method: "GET", Path: "/repos", OASPath: "other.yaml"})
		_, warns, err := g.ValidateLookupPaths()
		require.NoError(t, err)
		require.Len(t, warns, 1)
		assert.Contains(t, warns[0].Error(), "other.yaml")
	})

	t.Run("arm 5: method not defined on an existing path warns", func(t *testing.T) {
		g := lookupGenerator(NewDocumentSet(def), DependentLookup{Name: "repo", Method: "POST", Path: "/repos"})
		_, warns, err := g.ValidateLookupPaths()
		require.NoError(t, err)
		require.Len(t, warns, 1)
		code, _ := CodeOf(warns[0])
		assert.Equal(t, string(CodeLookupPathNotFound), code)
		assert.Contains(t, warns[0].Error(), "defines no POST operation")
		path, _ := PathOf(warns[0])
		assert.Equal(t, "spec.resource.dependentLookups[0].method", path)
	})

	t.Run("guard: a lookup declaring oasPath in a set built without WithLookupOverrides fails loudly", func(t *testing.T) {
		g := lookupGenerator(NewDocumentSet(def), DependentLookup{Name: "branch", Method: "GET", Path: "/repos", OASPath: "other.yaml"})
		_, warns, err := g.ValidateLookupPaths()
		require.Error(t, err, "checking it against the default document would be a confident wrong answer")
		assert.Empty(t, warns)
		assert.Contains(t, err.Error(), "WithLookupOverrides")
	})

	t.Run("a lookup naming the default document is registered and checked against it", func(t *testing.T) {
		set := NewDocumentSet(def).WithLookupOverrides(map[string]OASDocument{"repo": def})
		g := lookupGenerator(set, DependentLookup{Name: "repo", Method: "GET", Path: "/repos", OASPath: "default.yaml"})
		res, warns, err := g.ValidateLookupPaths()
		require.NoError(t, err)
		assert.Empty(t, warns)
		assert.Equal(t, 1, res.Checked)
	})

	t.Run("the denominator is reported when nothing could be checked", func(t *testing.T) {
		g := lookupGenerator(NewDocumentSet(nil), DependentLookup{Name: "repo", Method: "GET", Path: "/nowhere"})
		res, warns, err := g.ValidateLookupPaths()
		require.NoError(t, err)
		assert.Empty(t, warns)
		assert.Equal(t, LookupPathCheck{Declared: 1, Checked: 0}, res, "0 problems from 0 inspected must be distinguishable")
	})

	t.Run("no lookups declared", func(t *testing.T) {
		res, _, err := lookupGenerator(NewDocumentSet(def)).ValidateLookupPaths()
		require.NoError(t, err)
		assert.Equal(t, LookupPathCheck{}, res)
	})
}

// A lookup named like a verb must not be routed through that verb's override.
func TestLookupOverrideIsKeyedByLookupNameNotVerbAction(t *testing.T) {
	def := lookupDoc("/repos", "get")
	verbDoc := lookupDoc("/elsewhere", "post")
	set := NewDocumentSetWithOverrides(def, map[string]OASDocument{"create": verbDoc})
	assert.Same(t, OASDocument(def), set.ForLookup("create"))
	assert.Same(t, OASDocument(verbDoc), set.For("create"))
}
