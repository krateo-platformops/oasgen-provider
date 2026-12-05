package server

import (
	"errors"
	"fmt"
	"testing"

	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// THE DEFAULT ARM IS THE ONE THE CONSUMER COMPLAINT WAS ABOUT, and it was the only arm with no test.
//
// warning() has three arms: two `case errors.As(...)` arms for the concrete error types, which the
// existing assertions in server_test.go already cover, and a `default:` arm that asks PathOf. A
// consumer reported `"field": ""` on a render warning whose path sat only in the message prose --
// that warning reaches the DEFAULT arm, because it is a coded wrapper around a fmt.Errorf and not
// one of the two concrete types.
//
// So a test that constructs a SchemaGenerationError and finds Field populated proves nothing about
// the reported defect: it exercises a `case` arm that already worked. The assertion has to enter
// through the default arm, which is what WithCodeAt produces.
//
// The negative arm is not optional here. If PathOf returned a path for ANY error, Field would be
// populated for reasons unrelated to this change and the positive assertion would pass for free.
func TestWarningDefaultArmFillsFieldFromPathOf(t *testing.T) {
	const want = "configurationFields.ghost"

	// Enters the default arm: a coded wrapper, not a concrete SchemaGenerationError.
	wrapped := oas2jsonschema.WithCodeAt(oas2jsonschema.CodeFieldNotFound, want, fmt.Errorf("field %q not found", "ghost"))

	var sge oas2jsonschema.SchemaGenerationError
	var sve oas2jsonschema.SchemaValidationError
	require.False(t, errors.As(wrapped, &sge), "setup: must NOT match the first case arm, or this tests the wrong branch")
	require.False(t, errors.As(wrapped, &sve), "setup: must NOT match the second case arm, or this tests the wrong branch")

	got := warning(wrapped)
	assert.Equal(t, want, got.Field, "the default arm must fill Field from PathOf; empty is the reported defect")

	// NEGATIVE CONTROL: a plain error carries no path, so Field must stay empty. Without this, an
	// always-true PathOf would satisfy the assertion above.
	plain := warning(errors.New("no path anywhere in this error"))
	assert.Empty(t, plain.Field, "a pathless error must leave Field empty, or Field says nothing")
}
