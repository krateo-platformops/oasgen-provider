//go:build unit || integration

package restclient

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Unit tests for wireForms itself. They live apart from the redact() behaviour tests on purpose: these
// name the helper directly, so they cannot compile against an implementation that lacks it. Keeping them
// here lets the behaviour tests be run against the OLD implementation as a control, which is the only way
// to show that those tests are capable of failing.

// The common case must stay free: a value no encoder touches yields only itself, so redaction does the
// same single comparison it always did.
func TestWireFormsOfAnUnescapableValueIsJustItself(t *testing.T) {
	assert.Equal(t, []string{"ghp0123456789abcdef"}, wireForms("ghp0123456789abcdef"))
	assert.Nil(t, wireForms(""), "an empty value must contribute no forms at all")
}

// And a value that IS touched yields the forms that actually appear on the wire.
func TestWireFormsCoversEachEncoderThatReachesADump(t *testing.T) {
	forms := wireForms(`a b"c`)
	assert.Contains(t, forms, `a b"c`, "the raw value must stay covered")
	assert.Contains(t, forms, `a b\"c`, "the JSON-escaped form, for a body")
	assert.Contains(t, forms, url.QueryEscape(`a b"c`), "the query-encoded form")
	assert.Contains(t, forms, url.PathEscape(`a b"c`), "the path-escaped form")
}

// Both conventions must be among the registered forms.
func TestWireFormsCoversBothJSONConventions(t *testing.T) {
	forms := wireForms(`x"<y/z`)
	assert.Contains(t, forms, `x\"\u003cy/z`, "our own encoder HTML-escapes")
	assert.Contains(t, forms, `x\"<y/z`, "a vendor encoder typically does not")
	assert.Contains(t, forms, `x\"<y\/z`, "and may additionally escape the solidus")
}
