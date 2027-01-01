//go:build unit || integration

package restclient

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests fix the contract of value-based redaction: a registered value must be covered in the form
// it is DUMPED in, not only in the form it was resolved in. Between those two moments an encoder may
// rewrite it, and a text comparison against the earlier form cannot match the later one.
//
// A value built only from characters no encoder touches is its own encoded form, so it exercises none of
// this; the cases below are the ones where the two forms differ.
//
// Each test builds the wire form with the SAME encoder production uses, rather than hand-writing the
// escaped text, so a test cannot pass against an escaping we merely imagined.

// A registered value whose own text is JSON, carried as a field of a JSON body.
func TestRedactHidesASecretThatIsItselfJSON(t *testing.T) {
	// Made-up values, shaped like a credential record some vendors accept.
	const secret = `{"value":"h4shed-p4ssw0rd","salt":"r4nd0m-s4lt"}`

	// Exactly how the body reaches the wire: json.Marshal, as in Call and the create path.
	bodyBytes, err := json.Marshal(map[string]interface{}{"secretData": secret})
	require.NoError(t, err)
	dump := "POST /admin/realms/r/users HTTP/1.1\r\nHost: kc.example\r\n\r\n" + string(bodyBytes)

	// Precondition: the raw secret genuinely does NOT occur on the wire, which is the whole defect.
	require.NotContains(t, dump, secret,
		"if the raw text did occur, this test would pass for the wrong reason and prove nothing")

	got := string(redact([]byte(dump), []string{secret}))

	assert.NotContains(t, got, "h4shed-p4ssw0rd", "a registered value must not survive in the dump")
	assert.NotContains(t, got, "r4nd0m-s4lt", "nor any part of it")
	assert.Contains(t, got, "***REDACTED***", "the field must be replaced, not merely absent")
	assert.Contains(t, got, "Host: kc.example", "unrelated content must survive")
}

// A secret placed in an inQuery parameter is percent-encoded by url.Values.Encode.
func TestRedactHidesAPercentEncodedSecretInAQuery(t *testing.T) {
	const secret = "tok en/with+special=chars"

	v := url.Values{}
	v.Add("token", secret)
	dump := "GET /things?" + v.Encode() + " HTTP/1.1\r\nHost: api.example\r\n\r\n"

	require.NotContains(t, dump, secret, "the query encoder must really have changed the text")

	got := string(redact([]byte(dump), []string{secret}))
	assert.NotContains(t, got, url.QueryEscape(secret), "the encoded form must be covered")
	assert.NotContains(t, got, "with%2Bspecial", "and no fragment of it may remain")
	assert.Contains(t, got, "Host: api.example")
}

// A secret placed in an inPath parameter is escaped by url.PathEscape.
func TestRedactHidesAPathEscapedSecret(t *testing.T) {
	const secret = "a b/c"

	dump := "GET /things/" + url.PathEscape(secret) + " HTTP/1.1\r\n\r\n"
	require.NotContains(t, dump, secret)

	got := string(redact([]byte(dump), []string{secret}))
	assert.NotContains(t, got, url.PathEscape(secret), "the escaped form must be covered")
}

// Regression: the case that always worked must keep working.
func TestRedactStillHidesAPlainSecret(t *testing.T) {
	const secret = "s3cr3tvalue"
	dump := "POST / HTTP/1.1\r\n\r\n{\"password\":\"" + secret + "\"}"
	got := string(redact([]byte(dump), []string{secret}))
	assert.NotContains(t, got, secret)
}

// The change must not redact more than it was asked to: over-redaction destroys the log's usefulness
// and would be its own defect.
func TestRedactLeavesUnrelatedTextAlone(t *testing.T) {
	dump := "POST /v1/x HTTP/1.1\r\nHost: api.example\r\n\r\n{\"name\":\"my-resource\",\"region\":\"eu-west\"}"
	got := string(redact([]byte(dump), []string{"an-unrelated-secret"}))
	assert.Equal(t, dump, got, "nothing in this dump is sensitive, so nothing may change")
}

// Longest-first ordering. The raw value is a substring of its own JSON-escaped form here, so replacing
// the raw one first would cut the escaped one apart and leave the remainder behind, while the marker it
// left would read as a successful replacement.
func TestRedactLeavesNoHalfCredential(t *testing.T) {
	const secret = `pre"post`

	q, err := json.Marshal(secret)
	require.NoError(t, err)
	escaped := string(q[1 : len(q)-1]) // pre\"post
	require.NotEqual(t, secret, escaped)

	dump := "POST / HTTP/1.1\r\n\r\n{\"f\":\"" + escaped + "\"}"
	got := string(redact([]byte(dump), []string{secret}))

	assert.NotContains(t, got, "pre", "a fragment of the value survived")
	assert.NotContains(t, got, "post", "a fragment of the value survived")
	assert.Equal(t, 1, strings.Count(got, "***REDACTED***"),
		"the value must be replaced once, not left as two halves around a marker")
}

// A RESPONSE body is encoded by the vendor, not by us, and the two conventions differ.
//
// Note which case actually bites. A bare <, > or & needs no JSON escaping at all, so a vendor that
// leaves those alone emits the value unchanged and the RAW registration already covers it. The gap
// opens only when the value also contains something that MUST be escaped: we then emit \u003c where
// the vendor emits <, and neither the raw form nor ours matches what arrived.
func TestRedactHidesAValueEchoedByAnEncoderThatDoesNotEscapeHTML(t *testing.T) {
	const secret = `p"<q&r`

	ours, err := json.Marshal(secret)
	require.NoError(t, err)
	ourForm := string(ours[1 : len(ours)-1]) // p\"\u003cq\u0026r
	vendorForm := `p\"<q&r`                  // what Jackson and most non-Go encoders write

	require.NotEqual(t, secret, vendorForm, "the vendor form must differ from the raw value")
	require.NotEqual(t, ourForm, vendorForm, "and from our own encoding, or this proves nothing")

	dump := "HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\n\r\n" +
		`{"error":"bad value","echoed":"` + vendorForm + `"}`

	got := string(redact([]byte(dump), []string{secret}))
	assert.NotContains(t, got, vendorForm, "a value echoed in the vendor's encoding must be covered")
	assert.NotContains(t, got, "q&r", "and no fragment of it may remain")
	assert.Contains(t, got, "bad value", "the rest of the vendor's answer must survive")
}

// Several encoders write "/" as "\/", which is legal JSON. This one needs no quote in the value to
// bite, and base64 is full of slashes, so a hash or a salt hits it routinely.
func TestRedactHidesAValueWrittenWithAnEscapedSolidus(t *testing.T) {
	const secret = "ab/cd+ef/gh=" // base64-shaped

	vendorForm := strings.ReplaceAll(secret, "/", `\/`)
	require.NotEqual(t, secret, vendorForm)

	ours, err := json.Marshal(secret)
	require.NoError(t, err)
	require.Equal(t, secret, string(ours[1:len(ours)-1]),
		"our own encoder leaves this value untouched, so only the raw form was ever registered for it")

	dump := "HTTP/1.1 409 Conflict\r\n\r\n" + `{"detail":"exists","value":"` + vendorForm + `"}`

	got := string(redact([]byte(dump), []string{secret}))
	assert.NotContains(t, got, vendorForm, "the escaped-solidus form must be covered")
	assert.NotContains(t, got, "cd+ef", "and no fragment of it may remain")
	assert.Contains(t, got, "exists")
}
