//go:build unit || integration

package restclient

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// WHAT THIS PINS
//
// ExactMapPaths decides which maps the drift comparison treats as wholly owned by the custom resource,
// so that a key present on the remote and absent from the CR is drift (issue 1305). Emit a path that is
// not a declared atomic map and a kind whose vendor sets its own keys drifts for ever with no update
// able to retire it; fail to emit one that is, and a tag policy silently tolerates the unmanaged key it
// exists to catch.
//
// THE STRUCT EXCLUSION IS THE SAFETY-CRITICAL ROW. `x-kubernetes-map-type: atomic` is legal on an
// object with declared properties, and there "a key the CR does not name" is an optional field the CR
// simply does not set. Honouring the marker on a struct would make every kind with an unset optional
// field drift for ever, which is strictly worse than the gap this feature closes.
const exactMapSpec = `
openapi: 3.0.0
info: {title: volumes, version: "1.0"}
paths:
  /volumes/{id}:
    put:
      operationId: replaceVolume
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
                metadata:
                  type: object
                  x-kubernetes-map-type: atomic
                  additionalProperties: {type: string, maxLength: 255}
                freeForm:
                  type: object
                  x-kubernetes-map-type: atomic
                  additionalProperties: true
                serverHeld:
                  type: object
                  additionalProperties: {type: string}
                granular:
                  type: object
                  x-kubernetes-map-type: granular
                  additionalProperties: {type: string}
                aStruct:
                  type: object
                  x-kubernetes-map-type: atomic
                  properties:
                    size: {type: integer}
                    kind: {type: string}
                attachments:
                  type: array
                  items:
                    type: object
                    properties:
                      id: {type: string}
                      tags:
                        type: object
                        x-kubernetes-map-type: atomic
                        additionalProperties: {type: string}
                nested:
                  type: object
                  properties:
                    labels:
                      type: object
                      x-kubernetes-map-type: atomic
                      additionalProperties: {type: string}
                mapOfObjects:
                  type: object
                  additionalProperties:
                    type: object
                    properties:
                      tags:
                        type: object
                        x-kubernetes-map-type: atomic
                        additionalProperties: {type: string}
      responses:
        "200": {description: ok}
  /nobody:
    put:
      operationId: noBody
      responses:
        "200": {description: ok}
`

func TestExactMapPaths(t *testing.T) {
	client := clientFromSpec(t, exactMapSpec)

	got, err := client.ExactMapPaths("PUT", "/volumes/{id}")
	require.NoError(t, err)

	want := []string{
		"metadata",
		"freeForm",
		// Inside an array of objects, with NO index segment: the comparison strips numeric segments
		// before looking a path up, so the two representations meet.
		"attachments.tags",
		"nested.labels",
		// Inside a MAP's value schema, with no segment for the key either -- a key is data, so there is
		// no segment a schema could name.
		"mapOfObjects.tags",
	}
	assert.ElementsMatch(t, want, got)
}

// Each exclusion is its own statement: a single equality assertion is satisfied by a walker that is
// wrong for several reasons at once, and the failure would not say which.
func TestExactMapPathsExclusions(t *testing.T) {
	client := clientFromSpec(t, exactMapSpec)
	got, err := client.ExactMapPaths("PUT", "/volumes/{id}")
	require.NoError(t, err)

	assert.NotContains(t, got, "serverHeld",
		"a map with no marker keeps today's behaviour: its extra remote keys are the vendor's")
	assert.NotContains(t, got, "granular",
		"granular is the DEFAULT and the opposite declaration: keys may be owned separately")
	assert.NotContains(t, got, "aStruct",
		"atomic on an object with declared properties is not a map; honouring it would make every unset "+
			"optional field drift")
	assert.NotContains(t, got, "mapOfObjects",
		"the marker on a nested map applies at its OWN path only, never to the map containing it")

	// SETUP CONTROL: the fixture really was read, so the four absences above are not an empty answer.
	assert.Contains(t, got, "metadata", "SETUP: the fixture's marked map was not found at all")
}

func TestExactMapPathsOperationWithNoBodyIsATrueEmptyAnswer(t *testing.T) {
	client := clientFromSpec(t, exactMapSpec)
	got, err := client.ExactMapPaths("PUT", "/nobody")
	require.NoError(t, err, "an operation with no request body is not an error")
	assert.Empty(t, got)
}

func TestExactMapPathsUnknownPathAndOperation(t *testing.T) {
	client := clientFromSpec(t, exactMapSpec)

	_, err := client.ExactMapPaths("PUT", "/missing")
	require.Error(t, err, "a path the document does not declare must not read as an empty answer")

	_, err = client.ExactMapPaths("DELETE", "/volumes/{id}")
	require.Error(t, err, "an operation the path does not declare must not read as an empty answer")
}
