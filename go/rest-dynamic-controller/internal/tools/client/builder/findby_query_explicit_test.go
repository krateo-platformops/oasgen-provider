//go:build unit

package builder

import (
	"context"
	"reflect"
	"testing"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/pb33f/libopenapi"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Issue 1090. A findby query parameter is a list FILTER, and one the vendor can change on the target
// excludes it: findby reports not-found and the create path makes a duplicate. So a findby query parameter
// is no longer filled from a spec field of the same name; an author supplies it with an inQuery
// fieldMapping.
//
// THE SCOPE IS findby x query ONLY, and the arms that matter most are the guards: findby PATH parameters
// (identity, normally required) and a NON-findby verb's query must still be auto-filled.
//
// Each destination uses a name that shares no substring with any other field or parameter here, so a
// Contains-style comparison cannot satisfy an assertion by accident.
const findByScopeDoc = `
openapi: 3.0.0
info: {title: t, version: "1"}
paths:
  /orgs/{pkrefid}/things:
    get:
      parameters:
        - name: pkrefid
          in: path
          required: true
          schema: {type: string}
        - name: qvzmode
          in: query
          schema: {type: string}
        - name: hbwsort
          in: query
          schema: {type: string}
      responses:
        "200": {description: ok}
  /things/{thingid}:
    get:
      parameters:
        - name: thingid
          in: path
          required: true
          schema: {type: string}
        - name: jxqlevel
          in: query
          schema: {type: string}
      responses:
        "200": {description: ok}
`

func findByScopeCall(t *testing.T, action apiaction.APIAction) *CallInfo {
	t.Helper()
	d, err := libopenapi.NewDocument([]byte(findByScopeDoc))
	if err != nil {
		t.Fatalf("fixture is not a document: %v", err)
	}
	v3Doc, errs := d.BuildV3Model()
	if len(errs) > 0 {
		t.Fatalf("fixture did not build: %v", errs)
	}
	cli := &restclient.UnstructuredClient{DocScheme: v3Doc}
	info := &getter.Info{
		Resource: getter.Resource{
			Kind:        "Thing",
			Identifiers: []string{"thingid"},
			VerbsDescription: []getter.VerbsDescription{
				{Action: string(apiaction.FindBy), Method: "GET", Path: "/orgs/{pkrefid}/things"},
				{Action: string(apiaction.Get), Method: "GET", Path: "/things/{thingid}"},
			},
		},
	}
	_, ci, err := APICallBuilder(cli, info, action)
	if err != nil || ci == nil {
		t.Fatalf("APICallBuilder(%s): %v (callInfo nil: %v)", action, err, ci == nil)
	}
	return ci
}

func findByScopeCR() *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"pkrefid":  "org-1",
			"qvzmode":  "mode-1",
			"hbwsort":  "sort-1",
			"thingid":  "t-1",
			"jxqlevel": "lvl-1",
		},
	}}
	u.SetKind("Thing")
	u.SetName("thing-1")
	u.SetNamespace("default")
	return u
}

func TestFindByQueryIsNotAutoFilledFromAField(t *testing.T) {
	ci := findByScopeCall(t, apiaction.FindBy)
	// THE PREMISE: without these the arms below pass because the branch never fires.
	if !ci.ReqParams.Query.Contains("qvzmode") || !ci.ReqParams.Parameters.Contains("pkrefid") {
		t.Fatal("fixture does not declare the findby parameters the arms exercise")
	}
	conf := BuildCallConfig(context.Background(), ci, findByScopeCR(), nil, nil)

	if v, ok := conf.Query["qvzmode"]; ok {
		t.Errorf("findby query qvzmode was auto-filled from the field (%q); it must be absent", v)
	}
	if v, ok := conf.Query["hbwsort"]; ok {
		t.Errorf("findby query hbwsort was auto-filled from the field (%q); it must be absent", v)
	}
	want := []string{"hbwsort", "qvzmode"}
	if !reflect.DeepEqual(conf.FindByQueryNotFilled, want) {
		t.Errorf("FindByQueryNotFilled = %v, want %v", conf.FindByQueryNotFilled, want)
	}
}

func TestFindByQuerySuppliedByFieldMappingIsStillSent(t *testing.T) {
	ci := findByScopeCall(t, apiaction.FindBy)
	ci.FieldMapping = []getter.FieldMappingItem{{InQuery: "qvzmode", InCustomResource: "spec.qvzmode"}}
	conf := BuildCallConfig(context.Background(), ci, findByScopeCR(), nil, nil)

	if got := conf.Query["qvzmode"]; got != "mode-1" {
		t.Errorf("explicitly mapped findby query qvzmode = %q, want %q", got, "mode-1")
	}
	if _, ok := conf.Query["hbwsort"]; ok {
		t.Error("the unmapped sibling hbwsort must stay absent")
	}
	// A mapped parameter is not "not filled": the report must name only what is really missing.
	if want := []string{"hbwsort"}; !reflect.DeepEqual(conf.FindByQueryNotFilled, want) {
		t.Errorf("FindByQueryNotFilled = %v, want %v", conf.FindByQueryNotFilled, want)
	}
}

// SCOPE GUARD: a findby PATH parameter is identity and stays auto-filled.
func TestFindByPathParameterIsStillAutoFilled(t *testing.T) {
	ci := findByScopeCall(t, apiaction.FindBy)
	conf := BuildCallConfig(context.Background(), ci, findByScopeCR(), nil, nil)

	if got := conf.Parameters["pkrefid"]; got != "org-1" {
		t.Errorf("findby path parameter pkrefid = %q, want %q: the change must not reach path parameters", got, "org-1")
	}
}

// SCOPE GUARD: a non-findby verb keeps its query auto-fill.
func TestNonFindByQueryIsStillAutoFilled(t *testing.T) {
	ci := findByScopeCall(t, apiaction.Get)
	if !ci.ReqParams.Query.Contains("jxqlevel") {
		t.Fatal("fixture does not declare the get query parameter")
	}
	conf := BuildCallConfig(context.Background(), ci, findByScopeCR(), nil, nil)

	if got := conf.Query["jxqlevel"]; got != "lvl-1" {
		t.Errorf("get query jxqlevel = %q, want %q: the change must not reach other verbs", got, "lvl-1")
	}
	if got := conf.Parameters["thingid"]; got != "t-1" {
		t.Errorf("get path parameter thingid = %q, want %q", got, "t-1")
	}
	if len(conf.FindByQueryNotFilled) != 0 {
		t.Errorf("a non-findby verb reported %v as not filled", conf.FindByQueryNotFilled)
	}
}
