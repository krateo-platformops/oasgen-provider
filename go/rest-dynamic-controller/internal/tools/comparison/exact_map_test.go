//go:build unit || integration

package comparison

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ISSUE 1305. A spec field that is a string map had no way to treat a key present on the remote and
// absent from the CR as drift. The comparison iterates the CR's keys, so such a key is invisible to it
// -- which is right for the common map, whose extra keys the vendor itself sets, and wrong for a map
// the CR owns outright. A governance tag policy cannot enforce a tag set it cannot see a stray key in.
//
// THE CONTROL IS THE POINT OF THIS FILE. Every drift assertion below is paired with the SAME data
// compared by a Comparer built without the marker, which must report EQUAL. Without that pair, a
// comparer that reported drift on every map with any remote key would satisfy the drift assertions and
// break every kind in the fleet.

func exact(paths ...string) *Comparer {
	return (&Comparer{}).WithExactMapPaths(paths)
}

// SUBJECT: a key the remote holds and the CR does not name is drift, and the verdict names it.
func TestExactMapReportsAnUnmanagedRemoteKey(t *testing.T) {
	t.Attr("okf-feature", "array-and-map-comparison")
	mg := map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-a"}}
	rm := map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-a", "stray": "x"}}

	got, err := exact("metadata").CompareExisting(mg, rm)
	require.NoError(t, err)
	require.False(t, got.IsEqual,
		"SUBJECT: the remote holds a key the custom resource does not name, on a map declared exactly owned")
	require.NotNil(t, got.Reason)
	assert.Equal(t, "metadata.stray", got.Reason.FieldPath(),
		"the verdict must name the unmanaged key, so the drift signature is about the right field")

	// CONTROL, and the mutation the issue asks for: the same two documents with the marker IGNORED.
	// This is what makes the assertion above evidence about the marker rather than about maps.
	ctl, err := (&Comparer{}).CompareExisting(mg, rm)
	require.NoError(t, err)
	assert.True(t, ctl.IsEqual,
		"CONTROL: without the marker an extra remote key must stay invisible; a comparer that reports it "+
			"anyway would make every kind whose vendor sets its own keys drift for ever")
}

// CONTROL: an unmarked map keeps today's behaviour exactly, even when the comparer carries a marker for
// a DIFFERENT path. A marker that leaked to its siblings would be indistinguishable from one that works.
func TestAnUnmarkedMapIsUnaffected(t *testing.T) {
	mg := map[string]interface{}{
		"metadata":   map[string]interface{}{"owner": "team-a"},
		"serverHeld": map[string]interface{}{"owner": "team-a"},
	}
	rm := map[string]interface{}{
		"metadata":   map[string]interface{}{"owner": "team-a"},
		"serverHeld": map[string]interface{}{"owner": "team-a", "vendorKey": "x"},
	}

	got, err := exact("metadata").CompareExisting(mg, rm)
	require.NoError(t, err)
	assert.True(t, got.IsEqual,
		"CONTROL: serverHeld is not marked, so its extra remote key is not drift; reason: %v", got.Reason)
}

// CONTROL: the arm changes nothing about the two directions that already worked.
func TestExactMapLeavesTheExistingDirectionsAlone(t *testing.T) {
	marked := exact("metadata")

	changed, err := marked.CompareExisting(
		map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-a"}},
		map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-b"}})
	require.NoError(t, err)
	assert.False(t, changed.IsEqual, "a changed value was always drift and must stay drift")

	// A key the CR NAMES and the remote lacks is still the absent-key default: drift only under
	// WithRequiredPaths (issue 886). Marking a map exact says what the remote may NOT hold, not what it
	// must; conflating the two would make this arm a second, silent implementation of that one.
	absent, err := marked.CompareExisting(
		map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-a", "tier": "gold"}},
		map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-a"}})
	require.NoError(t, err)
	assert.True(t, absent.IsEqual,
		"a CR-named key missing from the remote is the absent-key default, which issue 886 governs; "+
			"reason: %v", absent.Reason)

	equal, err := marked.CompareExisting(
		map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-a"}},
		map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-a"}})
	require.NoError(t, err)
	assert.True(t, equal.IsEqual, "identical maps are equal; reason: %v", equal.Reason)
}

// SUBJECT: a nested map is marked at its OWN path only. The acceptance criterion from the issue, and the
// thing that makes the feature decidable rather than inherited.
func TestExactMapAppliesAtItsOwnPathOnly(t *testing.T) {
	mg := map[string]interface{}{
		"outer": map[string]interface{}{
			"labels": map[string]interface{}{"owner": "team-a"},
		},
	}
	// An extra key in the MARKED child.
	child := map[string]interface{}{
		"outer": map[string]interface{}{
			"labels": map[string]interface{}{"owner": "team-a", "stray": "x"},
		},
	}
	// An extra key in the UNMARKED parent, beside the marked child.
	parent := map[string]interface{}{
		"outer": map[string]interface{}{
			"labels":  map[string]interface{}{"owner": "team-a"},
			"vendor":  "x",
			"another": "y",
		},
	}

	marked := exact("outer.labels")

	gotChild, err := marked.CompareExisting(mg, child)
	require.NoError(t, err)
	require.False(t, gotChild.IsEqual, "SUBJECT: the marked child's unmanaged key is drift")
	assert.Equal(t, "outer.labels.stray", gotChild.Reason.FieldPath())

	gotParent, err := marked.CompareExisting(mg, parent)
	require.NoError(t, err)
	assert.True(t, gotParent.IsEqual,
		"SUBJECT: the marker is on outer.labels, so outer's own extra keys are NOT drift; reason: %v",
		gotParent.Reason)
}

// SUBJECT: a marked map inside an array of objects. The runtime path carries an element index that the
// schema-derived path cannot, so the lookup must strip it -- the same requirement isSetPath documents,
// and the one whose absence is silent (every marked map would quietly fall back to today's behaviour).
func TestExactMapInsideAnArrayElement(t *testing.T) {
	mg := map[string]interface{}{
		"rules": []interface{}{
			map[string]interface{}{"id": "r1", "tags": map[string]interface{}{"owner": "team-a"}},
		},
	}
	rm := map[string]interface{}{
		"rules": []interface{}{
			map[string]interface{}{"id": "r1", "tags": map[string]interface{}{"owner": "team-a", "stray": "x"}},
		},
	}

	got, err := exact("rules.tags").CompareExisting(mg, rm)
	require.NoError(t, err)
	require.False(t, got.IsEqual,
		"SUBJECT: the index segment was not stripped, so the schema-derived path never matched the "+
			"runtime path and the marker did nothing")
	assert.True(t, strings.HasSuffix(got.Reason.FieldPath(), "tags.stray"),
		"the verdict names the unmanaged key inside the element: %s", got.Reason.FieldPath())

	ctl, err := (&Comparer{}).CompareExisting(mg, rm)
	require.NoError(t, err)
	assert.True(t, ctl.IsEqual, "CONTROL: unmarked, the same extra key is invisible")
}

// The reported key is a deterministic function of the two documents. Go randomises map iteration, and
// the drift signature keys on the reported path: a verdict naming a different extra key per observe
// turns the non-convergence budget into a coin flip -- the defect the sorted key loop in CompareExisting
// documents, in a branch that did not exist when it was written.
func TestExactMapNamesTheFirstUnmanagedKeyDeterministically(t *testing.T) {
	mg := map[string]interface{}{"metadata": map[string]interface{}{"owner": "team-a"}}
	rm := map[string]interface{}{"metadata": map[string]interface{}{
		"owner": "team-a", "zeta": "z", "alpha": "a", "mid": "m",
	}}

	marked := exact("metadata")
	for i := 0; i < 50; i++ {
		got, err := marked.CompareExisting(mg, rm)
		require.NoError(t, err)
		require.False(t, got.IsEqual)
		require.Equal(t, "metadata.alpha", got.Reason.FieldPath(),
			"iteration %d reported a different key: the verdict is not a function of the documents", i)
	}
}

// An empty marked map on the CR side against a populated remote is drift: emptiness is the author
// saying the map holds nothing, and every remote key is then unmanaged. This is the one place the
// exact arm goes further than the one-directional empty-object guard above it, which deliberately
// leaves CR-side `{}` silent for an UNMARKED map.
func TestAnEmptyMarkedMapMakesEveryRemoteKeyUnmanaged(t *testing.T) {
	mg := map[string]interface{}{"metadata": map[string]interface{}{}}
	rm := map[string]interface{}{"metadata": map[string]interface{}{"stray": "x"}}

	got, err := exact("metadata").CompareExisting(mg, rm)
	require.NoError(t, err)
	require.False(t, got.IsEqual, "SUBJECT: an empty exactly-owned map tolerates no remote key")
	assert.Equal(t, "metadata.stray", got.Reason.FieldPath())

	ctl, err := (&Comparer{}).CompareExisting(mg, rm)
	require.NoError(t, err)
	assert.True(t, ctl.IsEqual,
		"CONTROL: unmarked, CR-side {} stays silent -- a map key may legitimately be absent upstream")
}
