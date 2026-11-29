//go:build unit || integration

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 981: the update verb's method comes from the RestDefinition, and every kind has a disposition.

// Perm's update verb is a POST (the issue's RepositoryPermission shape), Widget's is a PUT. Widget has an
// object (`meta`) whose every key the update schema drops, so it is EMPTIED, not merely thinned.
const dispositionDoc = `
openapi: 3.0.3
info: {title: disp, version: "1.0"}
paths:
  /perms:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                perm:
                  type: object
                  properties:
                    name: {type: string}
                    secret: {type: string}
                    token: {type: string}
      responses: {"201": {description: ok}}
  /perms/{id}:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                perm:
                  type: object
                  properties:
                    name: {type: string}
      responses: {"200": {description: ok}}
  /widgets:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                widget:
                  type: object
                  properties:
                    name: {type: string}
                    meta:
                      type: object
                      properties:
                        a: {type: string}
                        b: {type: string}
      responses: {"201": {description: ok}}
  /widgets/{id}:
    put:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                widget:
                  type: object
                  properties:
                    name: {type: string}
                    meta:
                      type: object
                      properties:
                        other: {type: string}
      responses: {"200": {description: ok}}
  /same:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                x: {type: string}
      responses: {"201": {description: ok}}
  /gadgets/{id}:
    get:
      responses: {"200": {description: ok}}
    put:
      responses: {"200": {description: ok}}
`

const dispositionRD = `
apiVersion: ogen.krateo.io/v1alpha1
kind: RestDefinition
metadata: {name: disp}
spec:
  resources:
    - kind: Perm
      verbsDescription:
        - {action: create, method: POST, path: /perms}
        - {action: update, method: POST, path: "/perms/{id}"}
    - kind: Widget
      verbsDescription:
        - {action: create, method: POST, path: /widgets}
        - {action: update, method: PUT, path: "/widgets/{id}"}
    - kind: ReadOnly
      verbsDescription:
        - {action: get, method: GET, path: "/gadgets/{id}"}
    - kind: Bodyless
      verbsDescription:
        - {action: update, method: GET, path: "/gadgets/{id}"}
    - kind: NoBodyOnUpdate
      verbsDescription:
        - {action: update, method: PUT, path: "/gadgets/{id}"}
    - kind: Selfsame
      verbsDescription:
        - {action: create, method: POST, path: /same}
        - {action: update, method: POST, path: /same}
`

func censusRD(t *testing.T, doc, rd string) *Report {
	t.Helper()
	rep, err := CensusDefinition([]byte(doc), nil, []byte(rd), "", "", "", "")
	require.NoError(t, err)
	return rep
}

func kindOp(t *testing.T, r *Report, kind string) Operation {
	t.Helper()
	for _, o := range r.Operations {
		if o.Kind == kind {
			return o
		}
	}
	t.Fatalf("kind %s absent from the report", kind)
	return Operation{}
}

// The regression for issue 981: an update verb that is a POST with a request body is INSPECTED and its
// prunable paths reported. Hard-coding put/patch makes this fail.
func TestPostUpdateVerbIsInspectedNotSkipped(t *testing.T) {
	r := censusRD(t, dispositionDoc, dispositionRD)
	o := kindOp(t, r, "Perm")
	require.True(t, o.Inspected, "a POST update verb must be inspected, got %q: %s", o.Disposition, o.Skipped)
	assert.Equal(t, DispInspected, o.Disposition)
	assert.Equal(t, "POST", o.Method)
	assert.Equal(t, "POST /perms", o.Create)
	assert.Equal(t, []string{"perm.secret", "perm.token"}, o.Pruned)
	assert.Equal(t, MethodSourceDefinition, r.MethodSource)

	// End to end through the flags, so a regression in the wiring fails too.
	dir := t.TempDir()
	oas, rd := filepath.Join(dir, "oas.yaml"), filepath.Join(dir, "rd.yaml")
	require.NoError(t, os.WriteFile(oas, []byte(dispositionDoc), 0o600))
	require.NoError(t, os.WriteFile(rd, []byte(dispositionRD), 0o600))
	var out, errb bytes.Buffer
	require.Equal(t, 0, run([]string{"--oas", oas, "--restdefinition", rd, "--kind", "Perm"}, &out, &errb), errb.String())
	assert.Contains(t, out.String(), "  perm.secret\n")
	assert.Contains(t, out.String(), "1 of 1 operations had prunable paths")
}

// Without a RestDefinition the method is ASSUMED, and the output says a POST update is not seen.
func TestWithoutARestDefinitionTheAssumptionIsStated(t *testing.T) {
	r := census(t, dispositionDoc, "", "", "")
	assert.Equal(t, MethodSourceAssumed, r.MethodSource)
	var buf bytes.Buffer
	WriteText(&buf, r)
	assert.Contains(t, buf.String(), "ASSUMED put/patch")
	assert.Contains(t, buf.String(), "POST is NOT seen")
	_, err := Census([]byte(dispositionDoc), nil, "", "post", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--restdefinition")
}

// Positive control the tool ships: a synthetic kind whose update schema omits a nested field. Exact
// paths AND the emptied parent.
func TestShippedPositiveControlReportsPathsAndEmptiedParent(t *testing.T) {
	r := censusRD(t, dispositionDoc, dispositionRD)
	o := kindOp(t, r, "Widget")
	require.True(t, o.Inspected)
	assert.Equal(t, []string{"widget.meta.a", "widget.meta.b"}, o.Pruned)
	assert.Equal(t, []string{"widget.meta"}, o.Emptied, "meta lost every key: it is sent as {}")
	assert.Equal(t, 1, r.TotalEmptied)

	var buf bytes.Buffer
	WriteText(&buf, r)
	assert.Contains(t, buf.String(), "emptied (sent as {}): widget.meta")
}

// Negative control: the identical schema with nothing prunable reports exactly 0 paths and 0 emptied.
func TestShippedNegativeControlReportsZero(t *testing.T) {
	doc := strings.Replace(dispositionDoc, "other: {type: string}", "a: {type: string}\n                        b: {type: string}", 1)
	r := censusRD(t, doc, dispositionRD)
	o := kindOp(t, r, "Widget")
	require.True(t, o.Inspected, "the zero must come from an inspected kind")
	assert.Len(t, o.Pruned, 0)
	assert.Len(t, o.Emptied, 0)
}

// Every kind appears in exactly one bucket and the buckets sum to the total. A kind silently absent, or
// counted twice, fails this.
func TestEveryKindLandsInExactlyOneDisposition(t *testing.T) {
	r := censusRD(t, dispositionDoc, dispositionRD)
	declared := []string{"Perm", "Widget", "ReadOnly", "Bodyless", "NoBodyOnUpdate", "Selfsame"}

	seen := map[string]int{}
	for _, o := range r.Operations {
		seen[o.Kind]++
		assert.Contains(t, []string{DispInspected, DispNoUpdateVerb, DispNoRequestBody, DispNoBaseline}, o.Disposition, o.Kind)
	}
	for _, k := range declared {
		assert.Equal(t, 1, seen[k], "kind %s must appear exactly once", k)
	}
	assert.Equal(t, len(declared), r.Total)
	assert.Equal(t, r.Total, r.Inspected+r.SkippedNoUpdateVerb+r.SkippedNoRequestBody+r.SkippedNoBaseline)
	assert.Equal(t, r.Skipped, r.SkippedNoUpdateVerb+r.SkippedNoRequestBody+r.SkippedNoBaseline)

	assert.Equal(t, DispNoUpdateVerb, kindOp(t, r, "ReadOnly").Disposition)
	assert.Equal(t, DispNoRequestBody, kindOp(t, r, "Bodyless").Disposition, "a GET update verb sends no body")
	assert.Equal(t, DispNoRequestBody, kindOp(t, r, "NoBodyOnUpdate").Disposition, "a PUT whose operation declares no body")
	assert.Equal(t, DispNoBaseline, kindOp(t, r, "Selfsame").Disposition, "update == create has nothing to compare")
	assert.Equal(t, 2, r.Inspected)
	assert.Equal(t, 1, r.SkippedNoUpdateVerb)
	assert.Equal(t, 2, r.SkippedNoRequestBody)
	assert.Equal(t, 1, r.SkippedNoBaseline)

	var buf bytes.Buffer
	WriteText(&buf, r)
	assert.Contains(t, buf.String(), "2 inspected of 6 total; skipped: 1 no update verb, 2 no request body, 1 no create baseline")
}
