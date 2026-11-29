//go:build unit

package restclient

import (
	"reflect"
	"testing"
)

// shapeFor builds a BodyShape by hand: a `webhook` object listing only `url`, a `config` object listing
// only `keep`, and an `items` array of objects listing only `id`.
func shapeFor() *BodyShape {
	obj := func(keys ...string) *BodyShape {
		s := &BodyShape{Properties: map[string]*BodyShape{}, Required: map[string]struct{}{}}
		for _, k := range keys {
			s.Properties[k] = &BodyShape{Open: true}
		}
		return s
	}
	return &BodyShape{
		Properties: map[string]*BodyShape{
			"config":  obj("keep"),
			"webhook": obj("url"),
			"items":   {Items: obj("id")},
		},
		Required: map[string]struct{}{},
	}
}

func TestPruneWithReportNamesLeavesWithoutEmptyingAParentThatKeepsAKey(t *testing.T) {
	body := map[string]interface{}{"config": map[string]interface{}{"keep": 1, "junk": 2}}
	out, rep := shapeFor().PruneWithReport(body)

	if !reflect.DeepEqual(rep.Removed, []string{"config.junk"}) {
		t.Fatalf("Removed = %v, want [config.junk]", rep.Removed)
	}
	if len(rep.Emptied) != 0 {
		t.Fatalf("Emptied = %v, want none: config still carries `keep`", rep.Emptied)
	}
	if !reflect.DeepEqual(out["config"], map[string]interface{}{"keep": 1}) {
		t.Fatalf("pruned body = %v", out)
	}
}

func TestPruneWithReportNamesAnEmptiedParentAndItsLeaves(t *testing.T) {
	body := map[string]interface{}{"webhook": map[string]interface{}{"secret": "s", "token": "t"}}
	out, rep := shapeFor().PruneWithReport(body)

	if !reflect.DeepEqual(rep.Emptied, []string{"webhook"}) {
		t.Fatalf("Emptied = %v, want [webhook]", rep.Emptied)
	}
	if !reflect.DeepEqual(rep.Removed, []string{"webhook.secret", "webhook.token"}) {
		t.Fatalf("Removed = %v: the leaves are listed IN ADDITION to the parent", rep.Removed)
	}
	// The mechanism the report describes: the parent is NOT elided, it is sent as an empty object.
	if got, ok := out["webhook"].(map[string]interface{}); !ok || len(got) != 0 {
		t.Fatalf("webhook = %#v, want an empty map still present in the body", out["webhook"])
	}
}

func TestAParentThatWasAlreadyEmptyIsNotReportedAsEmptied(t *testing.T) {
	_, rep := shapeFor().PruneWithReport(map[string]interface{}{"webhook": map[string]interface{}{}})
	if !rep.IsEmpty() {
		t.Fatalf("report = %+v: the author sent {}; the prune removed nothing", rep)
	}
}

func TestArrayElementPathsAreNormalisedAndDeduplicated(t *testing.T) {
	body := map[string]interface{}{"items": []interface{}{
		map[string]interface{}{"id": "a", "junk": 1},
		map[string]interface{}{"id": "b"},
		map[string]interface{}{"id": "c", "junk": 2},
		map[string]interface{}{"junk": 3},
	}}
	_, rep := shapeFor().PruneWithReport(body)

	if !reflect.DeepEqual(rep.Removed, []string{"items[].junk"}) {
		t.Fatalf("Removed = %v, want one normalised path", rep.Removed)
	}
	if !reflect.DeepEqual(rep.Emptied, []string{"items[]"}) {
		t.Fatalf("Emptied = %v, want [items[]]: element 3 carried only junk", rep.Emptied)
	}
}

// PruneWithReport must return exactly what Prune returns, and must not mutate its input.
func TestPruneAndPruneWithReportReturnTheSameBody(t *testing.T) {
	mk := func() map[string]interface{} {
		return map[string]interface{}{
			"name":    "n",
			"config":  map[string]interface{}{"keep": 1, "junk": 2},
			"webhook": map[string]interface{}{"secret": "s"},
		}
	}
	in := mk()
	got, _ := shapeFor().PruneWithReport(in)
	want := shapeFor().Prune(mk())
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PruneWithReport body %v != Prune body %v", got, want)
	}
	if !reflect.DeepEqual(in, mk()) {
		t.Fatalf("the input was mutated: %v", in)
	}
}
