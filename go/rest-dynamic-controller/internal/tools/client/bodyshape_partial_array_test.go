//go:build unit

package restclient

import (
	"reflect"
	"testing"
)

// ISSUE 1160, THE ORIGINAL DEFECT. An array in which a writer that runs after the prune put the key back on
// SOME elements only. ReconcileWith used to resolve `items[].junk` as present if ANY element carried it, so
// the whole path left the report although elements 0 and 2 still lost it. The report must still name it.
// This arm uses only Removed, so it compiles and FAILS against the pre-change code.
func TestReconcileKeepsAPathWhenOnlySomeElementsGotItBack(t *testing.T) {
	body := map[string]interface{}{"items": []interface{}{
		map[string]interface{}{"id": "a", "junk": 1},
		map[string]interface{}{"id": "b", "junk": 2},
		map[string]interface{}{"id": "c", "junk": 3},
	}}
	pruned, rep := shapeFor().PruneWithReport(body)

	// a later writer restores `junk` on element 1 only
	pruned["items"].([]interface{})[1].(map[string]interface{})["junk"] = "explicit"

	rep = rep.ReconcileWith(pruned)
	if !reflect.DeepEqual(rep.Removed, []string{"items[].junk"}) {
		t.Fatalf("Removed = %v: elements 0 and 2 still lost junk, so the path must stay reported", rep.Removed)
	}
}
