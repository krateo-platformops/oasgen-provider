//go:build unit

package restclient

import (
	"fmt"
	"reflect"
	"testing"
)

// Issue 1160: the report names WHICH elements were pruned.
func TestReconcileNamesTheElementsThatStillLostTheKey(t *testing.T) {
	body := map[string]interface{}{"items": []interface{}{
		map[string]interface{}{"id": "a", "junk": 1},
		map[string]interface{}{"id": "b", "junk": 2},
		map[string]interface{}{"id": "c", "junk": 3},
	}}
	pruned, rep := shapeFor().PruneWithReport(body)
	if !reflect.DeepEqual(rep.RemovedAt, []string{"items[0].junk", "items[1].junk", "items[2].junk"}) {
		t.Fatalf("RemovedAt before reconcile = %v", rep.RemovedAt)
	}
	pruned["items"].([]interface{})[1].(map[string]interface{})["junk"] = "explicit"

	rep = rep.ReconcileWith(pruned)
	if !reflect.DeepEqual(rep.RemovedAt, []string{"items[0].junk", "items[2].junk"}) {
		t.Fatalf("RemovedAt = %v, want elements 0 and 2 only", rep.RemovedAt)
	}
	if !reflect.DeepEqual(rep.Removed, []string{"items[].junk"}) {
		t.Fatalf("Removed = %v: the normalised path stays, for the fingerprint", rep.Removed)
	}
}

func TestReconcileDropsThePathOnlyWhenEveryElementGotItBack(t *testing.T) {
	body := map[string]interface{}{"items": []interface{}{
		map[string]interface{}{"id": "a", "junk": 1},
		map[string]interface{}{"id": "b", "junk": 2},
	}}
	pruned, rep := shapeFor().PruneWithReport(body)
	for _, el := range pruned["items"].([]interface{}) {
		el.(map[string]interface{})["junk"] = "explicit"
	}
	rep = rep.ReconcileWith(pruned)
	if len(rep.Removed) != 0 || len(rep.RemovedAt) != 0 {
		t.Fatalf("report = %+v, want nothing removed", rep)
	}
}

// `[2]` must precede `[10]`, or the 20-path cap would list a different 20 than the first 20 elements.
func TestRemovedAtIsInNaturalOrder(t *testing.T) {
	var els []interface{}
	for i := 0; i < 12; i++ {
		els = append(els, map[string]interface{}{"id": i, "junk": i})
	}
	_, rep := shapeFor().PruneWithReport(map[string]interface{}{"items": els})
	if len(rep.RemovedAt) != 12 {
		t.Fatalf("RemovedAt = %v", rep.RemovedAt)
	}
	for i, p := range rep.RemovedAt {
		if want := fmt.Sprintf("items[%d].junk", i); p != want {
			t.Fatalf("RemovedAt[%d] = %s, want %s", i, p, want)
		}
	}
	if !reflect.DeepEqual(rep.Removed, []string{"items[].junk"}) {
		t.Fatalf("Removed = %v", rep.Removed)
	}
}

func TestNormaliseIndexes(t *testing.T) {
	for in, want := range map[string]string{
		"items[3].junk":          "items[].junk",
		"a[12].b[0].c":           "a[].b[].c",
		"plain.path":             "plain.path",
		"items[].already":        "items[].already",
		"odd[x].keeps":           "odd[x].keeps",
		"items[3][4].nestedGrid": "items[][].nestedGrid",
	} {
		if got := normaliseIndexes(in); got != want {
			t.Errorf("normaliseIndexes(%q) = %q, want %q", in, got, want)
		}
	}
}
