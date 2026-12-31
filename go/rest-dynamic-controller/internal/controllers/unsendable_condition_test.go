//go:build unit

package restResources

import (
	"context"
	"testing"

	"github.com/pb33f/libopenapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// ISSUE 1213. A top-level spec field in no destination of the update request is never assembled, so the
// prune (which owns only keys nested under an assembled one) cannot see it. RequestBodyAddressable says so.
//
// The fixtures are the two shapes the report must tell apart. Both have the SAME create schema, which
// declares [metadata, properties]; only the update schema differs.

// unsendableDocOmitting declares an update whose body lists ONLY metadata: `properties` has no destination.
// `id` is a path parameter and `region` a query parameter, so each has a destination that is not the body.
const unsendableDocOmitting = `
openapi: 3.0.3
info: {title: things, version: "1"}
paths:
  /things/{id}:
    put:
      parameters:
        - {name: id, in: path, required: true, schema: {type: string}}
        - {name: region, in: query, schema: {type: string}}
        - {name: X-Trace, in: header, schema: {type: string}}
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                metadata:
                  type: object
                  properties:
                    name: {type: string}
      responses: {"200": {description: ok}}
`

// unsendableDocDeclaring declares `properties` on the update too, but lists only one leaf of it, so a second
// leaf the CR carries is dropped by the PRUNE. The existing report owns that; this one must stay silent.
const unsendableDocDeclaring = `
openapi: 3.0.3
info: {title: things, version: "1"}
paths:
  /things/{id}:
    put:
      parameters:
        - {name: id, in: path, required: true, schema: {type: string}}
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                metadata:
                  type: object
                  properties:
                    name: {type: string}
                properties:
                  type: object
                  properties:
                    keep: {type: string}
      responses: {"200": {description: ok}}
`

func unsendableCallInfo(t *testing.T, doc string, mappings []getter.FieldMappingItem) *builder.CallInfo {
	t.Helper()
	d, err := libopenapi.NewDocument([]byte(doc))
	require.NoError(t, err)
	model, errs := d.BuildV3Model()
	require.Empty(t, errs)
	info := &getter.Info{Resource: getter.Resource{
		Kind: "Widget",
		VerbsDescription: []getter.VerbsDescription{
			{Action: string(apiaction.Update), Method: "PUT", Path: "/things/{id}", FieldMapping: mappings},
		},
	}}
	_, ci, err := builder.APICallBuilder(&restclient.UnstructuredClient{DocScheme: model}, info, apiaction.Update)
	require.NoError(t, err)
	require.NotNil(t, ci)
	return ci
}

// unsendableSpec is what the create schema lets a CR carry: metadata and properties, plus the path param,
// a query param, a header param and the configurationRef pointer every authenticating kind has.
func unsendableSpec() map[string]interface{} {
	return map[string]interface{}{
		"metadata":         map[string]interface{}{"name": "n"},
		"properties":       map[string]interface{}{"keep": "k", "dropped": "d"},
		"id":               "abc",
		"region":           "r1",
		"X-Trace":          "t",
		"configurationRef": map[string]interface{}{"name": "cfg", "namespace": "default"},
	}
}

// persisted writes mg's status through the handler's fake apiserver and reads it BACK, so the assertion is on
// what the server holds and not on the map the code wrote.
func persisted(t *testing.T, h *handler, mg *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	ctx := context.Background()
	res := h.dynamicClient.Resource(widgetGVR).Namespace(mg.GetNamespace())
	_, err := res.UpdateStatus(ctx, mg, metav1.UpdateOptions{})
	require.NoError(t, err)
	got, err := res.Get(ctx, mg.GetName(), metav1.GetOptions{})
	require.NoError(t, err)
	return got
}

func conditionOfType(mg *unstructured.Unstructured, typ string) (metav1.Condition, bool) {
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == typ {
			return c, true
		}
	}
	return metav1.Condition{}, false
}

// ARM 1: the update schema omits `properties`. The report fires and names it, with N of M.
func TestUnsendableFiresForATopLevelObjectTheUpdateSchemaOmits(t *testing.T) {
	t.Attr("okf-feature", "unfixable-drift")
	ci := unsendableCallInfo(t, unsendableDocOmitting, nil)
	mg := pruneMG(unsendableSpec())
	h, _ := latchedHandler(t, mg)
	conf := confFor(t, ci, mg)

	// SETUP: properties really is absent from the body that was assembled, and the control fields really
	// have a destination. Without these a vacuous fixture would pass on arm 2's silence alone.
	body := conf.Body.(map[string]interface{})
	require.NotContains(t, body, "properties", "SETUP: properties must be absent from the assembled body")
	require.Contains(t, body, "metadata", "SETUP: metadata must be assembled")
	require.Equal(t, "abc", conf.Parameters["id"], "SETUP: the path param is filled from spec")

	require.Equal(t, []string{"properties"}, conf.Unsendable.Fields)
	// metadata, properties, id, region, X-Trace; configurationRef is plumbing and not counted.
	require.Equal(t, 5, conf.Unsendable.Inspected)

	announceTo(t, h, mg, conf)
	announceUnsendable(mg, conf, logging.NewNopLogger())
	got := persisted(t, h, mg)
	c, ok := conditionOfType(got, customcondition.TypeRequestBodyAddressable)
	require.True(t, ok, "the condition must be on the object the server holds")
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, customcondition.ReasonSpecFieldNotSendable, c.Reason)
	assert.Contains(t, c.Message, `"properties"`)
	assert.Contains(t, c.Message, "1 of 5 top-level spec fields")
	assert.NotContains(t, c.Message, `"id"`, "a path parameter has a destination and must not be named")
	assert.NotContains(t, c.Message, "configurationRef")

	// NEVER Ready: no Ready condition is produced by this report.
	_, hasReady := conditionOfType(got, "Ready")
	assert.False(t, hasReady, "the report must not write or alter Ready")
	assert.NotEqual(t, "Ready", customcondition.TypeRequestBodyAddressable)
}

// ARM 2, THE NEGATIVE CONTROL: the update schema DECLARES `properties`; one leaf inside it is dropped by the
// prune. The new report stays silent, and the existing UpdateBodyComplete report reads exactly as it did.
func TestUnsendableStaysSilentWhenTheUpdateSchemaDeclaresTheObject(t *testing.T) {
	ci := unsendableCallInfo(t, unsendableDocDeclaring, nil)
	// This document declares no region or header parameter, so the shared spec's region and X-Trace would be
	// legitimately reported. The control CR carries only what the create schema and this update declare.
	spec := unsendableSpec()
	delete(spec, "region")
	delete(spec, "X-Trace")
	mg := pruneMG(spec)
	h, _ := latchedHandler(t, mg)
	conf := confFor(t, ci, mg)

	body := conf.Body.(map[string]interface{})
	require.Contains(t, body, "properties", "SETUP: properties must be assembled on this arm")
	require.Equal(t, []string{"properties.dropped"}, conf.Pruned.Removed, "SETUP: the leaf is dropped by the prune")
	// metadata, properties, id: 3 examined, 0 unsendable. A zero here would mean it looked at nothing.
	require.Equal(t, 3, conf.Unsendable.Inspected, "SETUP: the check must have examined the fields, or silence means nothing")
	assert.Empty(t, conf.Unsendable.Fields)

	// The production order: the prune announcement first (it rebinds *mg), then this one. The opposite order
	// would drop the new condition and make the silence below vacuous.
	announceTo(t, h, mg, conf)
	announceUnsendable(mg, conf, logging.NewNopLogger())

	got := persisted(t, h, mg)
	_, found := conditionOfType(got, customcondition.TypeRequestBodyAddressable)
	assert.False(t, found, "no RequestBodyAddressable condition when the update declares the object")

	// The existing report is unchanged: byte-identical to what the prune alone renders.
	want := customcondition.UpdateBodyPruned(conf.Pruned.RemovedPaths(), conf.Pruned.Emptied, conf.Pruned.Inspected)
	c, ok := conditionOfType(got, customcondition.TypeUpdateBodyComplete)
	require.True(t, ok)
	assert.Equal(t, want.Message, c.Message)
	assert.Equal(t, want.Reason, c.Reason)
	assert.Equal(t, want.Status, c.Status)
	assert.Contains(t, c.Message, "properties.dropped")
}

// THE CONTROL THAT IS NOT A PATH PARAM. Every destination other than the body must keep its field out of the
// report: path, query, header, cookie. Mutating hasDestination to drop any of them makes this fail.
func TestUnsendableNeverNamesAFieldWithAnotherDestination(t *testing.T) {
	ci := unsendableCallInfo(t, unsendableDocOmitting, nil)
	for _, field := range []string{"id", "region", "X-Trace"} {
		rep := unsendableOnly(ci, map[string]interface{}{field: objVal()})
		assert.Equal(t, 1, rep.Inspected, "%s must be examined (N of M denominator)", field)
		assert.Empty(t, rep.Fields, "%s has a destination and must not be reported", field)
	}
	// A cookie parameter, which the fixture document does not declare, via the same set.
	ci.ReqParams.Cookies = map[string]struct{}{"sid": {}}
	rep := unsendableOnly(ci, map[string]interface{}{"sid": objVal()})
	assert.Equal(t, 1, rep.Inspected)
	assert.Empty(t, rep.Fields, "a cookie parameter has a destination")

	// And the field with none IS reported, alone among the same five: N of M, 1 of 5.
	all := unsendableOnly(ci, map[string]interface{}{"id": objVal(), "region": objVal(), "X-Trace": objVal(), "sid": objVal(), "properties": objVal()})
	assert.Equal(t, []string{"properties"}, all.Fields)
	assert.Equal(t, 5, all.Inspected)
}

// A field a request-direction mapping reads reaches the request by explicit instruction, so it is not
// "never sent".
func TestUnsendableIgnoresAFieldAnInBodyMappingReads(t *testing.T) {
	ci := unsendableCallInfo(t, unsendableDocOmitting, []getter.FieldMappingItem{
		{InBody: "metadata.name", InCustomResource: "spec.properties.keep"},
	})
	mg := pruneMG(unsendableSpec())
	conf := confFor(t, ci, mg)
	assert.Empty(t, conf.Unsendable.Fields, "properties is read by an inBody mapping")
	assert.NotZero(t, conf.Unsendable.Inspected)
}

// An update that models no body has no allowlist to fall outside of: silence, and Inspected 0 says it
// examined nothing rather than that it found nothing.
func TestUnsendableExaminesNothingForABodylessUpdate(t *testing.T) {
	const doc = `
openapi: 3.0.3
info: {title: things, version: "1"}
paths:
  /things/{id}:
    put:
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses: {"200": {description: ok}}
`
	ci := unsendableCallInfo(t, doc, nil)
	conf := confFor(t, ci, pruneMG(unsendableSpec()))
	assert.Empty(t, conf.Unsendable.Fields)
	assert.Zero(t, conf.Unsendable.Inspected)
	_, set := unsendableConditionFor(conf.Unsendable)
	assert.False(t, set)
}

// A False condition does not outlive the state: once an update finds nothing unsendable it is removed, and
// the other conditions are left alone.
func TestUnsendableConditionIsRemovedWhenTheFieldIsGone(t *testing.T) {
	ci := unsendableCallInfo(t, unsendableDocOmitting, nil)
	mg := pruneMG(unsendableSpec())
	h, _ := latchedHandler(t, mg)
	require.NoError(t, unstructuredtools.SetConditions(mg, customcondition.UpdateBodyComplete(3)))
	announceUnsendable(mg, confFor(t, ci, mg), logging.NewNopLogger())
	_, ok := conditionOfType(persisted(t, h, mg), customcondition.TypeRequestBodyAddressable)
	require.True(t, ok, "SETUP: the condition is set")

	spec := unsendableSpec()
	delete(spec, "properties")
	mg.Object["spec"] = spec
	announceUnsendable(mg, confFor(t, ci, mg), logging.NewNopLogger())

	got := persisted(t, h, mg)
	_, ok = conditionOfType(got, customcondition.TypeRequestBodyAddressable)
	assert.False(t, ok)
	_, ok = conditionOfType(got, customcondition.TypeUpdateBodyComplete)
	assert.True(t, ok, "an unrelated condition survives the removal")
}

func TestUnsendableMessageListIsCapped(t *testing.T) {
	var fields []string
	for i := 0; i < customcondition.MaxUnsendableFieldsListed+5; i++ {
		fields = append(fields, "f")
	}
	c := customcondition.SpecFieldNotSendable(fields, 100)
	assert.Contains(t, c.Message, "25 of 100 top-level spec fields")
	assert.Contains(t, c.Message, "+5 more")
	assert.Less(t, len(c.Message), 32768)
}

// A field another verb or an identifier consumes lives on the CR to ADDRESS the object, not to be updated, so
// the update having no destination for it is correct. Here `org` is a path parameter of the get only, and
// `serial` is an identifier, both object-valued so the guard is REACHED (a scalar would be silent anyway); `properties` is the control that is still reported, from the same spec.
func TestUnsendableIgnoresFieldsAnotherVerbOrAnIdentifierConsumes(t *testing.T) {
	const doc = `
openapi: 3.0.3
info: {title: things, version: "1"}
paths:
  /orgs/{org}/things/{id}:
    get:
      parameters:
        - {name: org, in: path, required: true, schema: {type: string}}
        - {name: id, in: path, required: true, schema: {type: string}}
      responses: {"200": {description: ok}}
  /things/{id}:
    put:
      parameters:
        - {name: id, in: path, required: true, schema: {type: string}}
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                metadata:
                  type: object
                  properties:
                    name: {type: string}
      responses: {"200": {description: ok}}
`
	d, err := libopenapi.NewDocument([]byte(doc))
	require.NoError(t, err)
	model, errs := d.BuildV3Model()
	require.Empty(t, errs)
	info := &getter.Info{Resource: getter.Resource{
		Kind:        "Widget",
		Identifiers: []string{"serial"},
		VerbsDescription: []getter.VerbsDescription{
			{Action: string(apiaction.Get), Method: "GET", Path: "/orgs/{org}/things/{id}"},
			{Action: string(apiaction.Update), Method: "PUT", Path: "/things/{id}"},
		},
	}}
	_, ci, err := builder.APICallBuilder(&restclient.UnstructuredClient{DocScheme: model}, info, apiaction.Update)
	require.NoError(t, err)

	spec := map[string]interface{}{
		"metadata": map[string]interface{}{"name": "n"}, "id": "1", "org": objVal(), "serial": objVal(),
		"properties": map[string]interface{}{"keep": "k"},
	}
	rep := builder.BuildCallConfig(context.Background(), ci, pruneMG(spec), nil, nil).Unsendable
	assert.Equal(t, []string{"properties"}, rep.Fields, "org (get path param) and serial (identifier) are addressing, not state")
	assert.Equal(t, 5, rep.Inspected)
}

func objVal() map[string]interface{} { return map[string]interface{}{"k": "v"} }

// OBJECTS ONLY. A create-only scalar is a create-time instruction, and "never sent again" is correct for it:
// no report. The same spec with an object in the same position is reported (the control).
func TestUnsendableIgnoresScalarsAndEmptyObjects(t *testing.T) {
	ci := unsendableCallInfo(t, unsendableDocOmitting, nil)
	rep := unsendableOnly(ci, map[string]interface{}{
		"auto_init": true, "template": "go", "count": int64(3), "nothing": nil, "emptyObj": map[string]interface{}{}, "list": []interface{}{"a"},
	})
	assert.Equal(t, 6, rep.Inspected, "DENOMINATOR: all six were examined")
	assert.Empty(t, rep.Fields)

	rep = unsendableOnly(ci, map[string]interface{}{"auto_init": true, "properties": objVal()})
	assert.Equal(t, []string{"properties"}, rep.Fields, "control: the object beside the scalar is reported, 1 of 2")
	assert.Equal(t, 2, rep.Inspected)
}

// unsendableOnly runs the production build for a spec of exactly these fields.
func unsendableOnly(ci *builder.CallInfo, spec map[string]interface{}) restclient.UnsendableReport {
	return builder.BuildCallConfig(context.Background(), ci, pruneMG(spec), nil, nil).Unsendable
}
