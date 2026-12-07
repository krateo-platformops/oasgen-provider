package oas2jsonschema

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1219. A findby is a recovery route only on POSITIVE evidence of identity: it binds a spec field no
// update carries AND it can recognise the object by a declared identifier no update carries. A findby whose
// only uncarried bindings are ordering or filter parameters therefore is not one. Every arm is a named verdict
// below; none asks what a query parameter means.

// widgetGen: create POST /widgets; get GET /widgets/{name} (name auto-filled from spec); update PUT
// /widgets/{name} whose body carries name and label but NOT serial; findby GET /widgets/search returns items
// carrying id, name and serial.
func widgetGen(identifiers []string, findBy *Verb, mutate func(*ResourceConfig)) *OASSchemaGenerator {
	items := arr(obj(prop("id", scalar("string")), prop("name", scalar("string")), prop("serial", scalar("string"))))
	one := obj(prop("id", scalar("string")), prop("name", scalar("string")), prop("serial", scalar("string")))
	ok := func(s *Schema) map[int]ResponseInfo {
		return map[int]ResponseInfo{200: {Content: map[string]*Schema{"application/json": s}}}
	}
	create := obj(prop("name", scalar("string")), prop("label", scalar("string")), prop("serial", scalar("string")),
		prop("sort", scalar("string")), prop("direction", scalar("string")))
	doc := &mockOASDocument{Paths: map[string]*mockPathItem{
		"/widgets": {Ops: map[string]Operation{"post": &mockOperation{
			RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": create}}}}},
		"/widgets/{name}": {Ops: map[string]Operation{
			"get": &mockOperation{Parameters: []ParameterInfo{pparam("name")}, Responses: ok(one)},
			"put": &mockOperation{Parameters: []ParameterInfo{pparam("name")}, Responses: ok(one),
				RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": obj(
					prop("name", scalar("string")), prop("label", scalar("string")))}}},
		}},
		"/widgets/search": {Ops: map[string]Operation{"get": &mockOperation{
			Parameters: []ParameterInfo{qparam("sort"), qparam("direction"), qparam("serial")}, Responses: ok(items)}}},
	}}
	rc := &ResourceConfig{
		Identifiers: identifiers,
		Verbs: []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/widgets"},
			{Action: ActionGet, Method: "GET", Path: "/widgets/{name}"},
			{Action: ActionUpdate, Method: "PUT", Path: "/widgets/{name}"},
		},
	}
	if findBy != nil {
		rc.Verbs = append(rc.Verbs, *findBy)
	}
	if mutate != nil {
		mutate(rc)
	}
	return &OASSchemaGenerator{generatorConfig: DefaultGeneratorConfig(), resourceConfig: rc, docs: NewDocumentSet(doc)}
}

func widgetFindBy(policy string, maps ...FieldMappingEntry) *Verb {
	return &Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets/search", IdentifiersMatchPolicy: policy, FieldMapping: maps}
}

func qmap(param, source string) FieldMappingEntry {
	return FieldMappingEntry{InQuery: param, InCustomResource: source}
}

func orderingOnly() []FieldMappingEntry {
	return []FieldMappingEntry{qmap("sort", "spec.sort"), qmap("direction", "spec.direction")}
}

func dropAction(action string) func(*ResourceConfig) {
	return func(rc *ResourceConfig) {
		var keep []Verb
		for _, v := range rc.Verbs {
			if v.Action != action {
				keep = append(keep, v)
			}
		}
		rc.Verbs = keep
	}
}

type recoveryArm struct {
	name  string
	gen   func() *OASSchemaGenerator
	warns bool
	// wasWarning is the verdict the pre-1219 predicate gave this same fixture, measured by running this
	// table against it. An arm with warns != wasWarning changed verdict.
	wasWarning bool
}

func recoveryArms() []recoveryArm {
	return []recoveryArm{
		// New positive arms: silent before, warn now.
		{"ordering-only findby, identifier carried by update", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", orderingOnly()...), nil)
		}, true, false},
		{"ordering-only findby, no identifiers declared", func() *OASSchemaGenerator {
			return widgetGen(nil, widgetFindBy("", orderingOnly()...), nil)
		}, true, false},
		{"ordering-only findby, stable identifier declared", func() *OASSchemaGenerator {
			return widgetGen([]string{"serial"}, widgetFindBy("", orderingOnly()...), nil)
		}, false, false},
		{"filter on an uncarried key, identifier carried by update", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", qmap("serial", "spec.serial")), nil)
		}, true, false},
		{"AND policy, one identifier carried by update", func() *OASSchemaGenerator {
			return widgetGen([]string{"serial", "name"}, widgetFindBy("AND", qmap("serial", "spec.serial")), nil)
		}, true, false},
		{"stable identifier absent from the findby response", func() *OASSchemaGenerator {
			return widgetGen([]string{"warranty"}, widgetFindBy("", qmap("serial", "spec.serial")), nil)
		}, true, false},

		// Genuine recovery routes: must stay silent.
		{"findby on a stable key with a stable identifier", func() *OASSchemaGenerator {
			return widgetGen([]string{"serial"}, widgetFindBy("", qmap("serial", "spec.serial")), nil)
		}, false, false},
		{"stable key plus ordering, stable identifier", func() *OASSchemaGenerator {
			return widgetGen([]string{"serial"}, widgetFindBy("", append([]FieldMappingEntry{qmap("serial", "spec.serial")}, orderingOnly()...)...), nil)
		}, false, false},
		{"OR policy, one identifier stable", func() *OASSchemaGenerator {
			return widgetGen([]string{"serial", "name"}, widgetFindBy("OR", qmap("serial", "spec.serial")), nil)
		}, false, false},

		// A route that was never a recovery route: still warns.
		{"findby keyed on a carried field, identifier carried", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", qmap("serial", "spec.name")), nil)
		}, true, true},

		// The silences that are still correct (the brief's controls 1-6; 4 is its own test below).
		{"control 1: findby key behind a resolver", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", FieldMappingEntry{InQuery: "serial", InCustomResource: "spec.serial", ResolverType: "dependentLookup"}), nil)
		}, false, false},
		{"control 1b: findby key behind jq", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", FieldMappingEntry{InQuery: "serial", InCustomResource: "spec.serial", ValueMappingType: "jq"}), nil)
		}, false, false},
		{"control 2: findby matched by identifiers only, no spec binding", func() *OASSchemaGenerator {
			return widgetGen([]string{"serial"}, widgetFindBy(""), nil)
		}, false, false},
		{"control 3: route not addressed by spec", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", orderingOnly()...), func(rc *ResourceConfig) {
				rc.ExcludedSpecFields = []string{"name"}
			})
		}, false, false},
		{"control 5a: no create verb", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", orderingOnly()...), dropAction(ActionCreate))
		}, false, false},
		{"control 5b: no update verb", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", orderingOnly()...), dropAction(ActionUpdate))
		}, false, false},
		{"control 5c: no get verb and no findby verb", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, nil, dropAction(ActionGet))
		}, false, false},
		{"control 6a: observation delegated", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", orderingOnly()...), func(rc *ResourceConfig) { rc.ObserveDelegated = true })
		}, false, false},
		{"control 6b: a dispatch verb is declared", func() *OASSchemaGenerator {
			return widgetGen([]string{"name"}, widgetFindBy("", orderingOnly()...), func(rc *ResourceConfig) {
				rc.Verbs = append(rc.Verbs, Verb{Action: ActionDispatch, Method: "POST", Path: "/widgets/{name}"})
			})
		}, false, false},
	}
}

// TestRecoveryRouteNeedsPositiveEvidenceOfIdentity asserts every arm's verdict by name, and reports which
// arms changed verdict against the pre-1219 predicate in each direction.
func TestRecoveryRouteNeedsPositiveEvidenceOfIdentity(t *testing.T) {
	var gained, lost []string
	for _, a := range recoveryArms() {
		t.Run(a.name, func(t *testing.T) {
			assert.Equal(t, a.warns, len(recoveryWarnings(t, a.gen())) > 0)
		})
		switch {
		case a.warns && !a.wasWarning:
			gained = append(gained, a.name)
		case !a.warns && a.wasWarning:
			lost = append(lost, a.name)
		}
	}
	sort.Strings(gained)
	sort.Strings(lost)
	t.Logf("denominator %d arms; gained a warning: %d %v; lost a warning: %d %v",
		len(recoveryArms()), len(gained), gained, len(lost), lost)
	require.Empty(t, lost, "this change is a tightening: it must not remove a warning")
}
