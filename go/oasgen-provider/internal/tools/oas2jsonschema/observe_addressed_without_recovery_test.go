package oas2jsonschema

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Issue 1192. The detector warns when every get/findby route is addressed by a spec field an update body
// carries AND no findby is addressed by a different key the update does not carry. The two shipped examples
// are the fixtures, read from the real files rather than re-typed: one is the hazardous shape, one is not.

const repoRoot = "../../../../../"

type exampleDefinition struct {
	Spec struct {
		Resource struct {
			Identifiers            []string `yaml:"identifiers"`
			AdditionalStatusFields []string `yaml:"additionalStatusFields"`
			ExcludedSpecFields     []string `yaml:"excludedSpecFields"`
			VerbsDescription       []struct {
				Action string `yaml:"action"`
				Method string `yaml:"method"`
				Path   string `yaml:"path"`
			} `yaml:"verbsDescription"`
		} `yaml:"resource"`
	} `yaml:"spec"`
}

func readRepoFile(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(repoRoot + rel)
	require.NoError(t, err, "reading %s", rel)
	require.NotEmpty(t, b, "%s is empty", rel)
	return b
}

// exampleGen builds a generator from a shipped restdefinition.yaml and the OAS document it points at.
func exampleGen(t *testing.T, definitionPath string, oas []byte, mutate func(*ResourceConfig)) *OASSchemaGenerator {
	t.Helper()
	var def exampleDefinition
	require.NoError(t, yaml.Unmarshal(readRepoFile(t, definitionPath), &def))
	r := def.Spec.Resource
	require.NotEmpty(t, r.VerbsDescription, "premise: the example declares verbs")
	rc := &ResourceConfig{
		Identifiers:            r.Identifiers,
		AdditionalStatusFields: r.AdditionalStatusFields,
		ExcludedSpecFields:     r.ExcludedSpecFields,
	}
	for _, v := range r.VerbsDescription {
		rc.Verbs = append(rc.Verbs, Verb{Action: v.Action, Method: v.Method, Path: v.Path})
	}
	if mutate != nil {
		mutate(rc)
	}
	doc, err := NewLibOASParser().Parse(oas)
	require.NoError(t, err)
	return &OASSchemaGenerator{generatorConfig: DefaultGeneratorConfig(), resourceConfig: rc, docs: NewDocumentSet(doc)}
}

func githubRepoGen(t *testing.T, mutate func(*ResourceConfig)) *OASSchemaGenerator {
	return exampleGen(t, "examples/github-repo/restdefinition.yaml",
		readRepoFile(t, "go/oasgen-provider/samples/usage_guide/assets/repo.yaml"), mutate)
}

func rdcSampleGen(t *testing.T, mutate func(*ResourceConfig)) *OASSchemaGenerator {
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	require.NoError(t, yaml.Unmarshal(readRepoFile(t, "examples/rdc-sample-resource/oas-configmap.yaml"), &cm))
	oas := cm.Data["openapi.yaml"]
	require.NotEmpty(t, oas)
	return exampleGen(t, "examples/rdc-sample-resource/restdefinition.yaml", []byte(oas), mutate)
}

func warningsWithCode(t *testing.T, g *OASSchemaGenerator, code GenerationCode) []error {
	t.Helper()
	res, err := g.Generate()
	require.NoError(t, err)
	var out []error
	for _, w := range res.GenerationWarnings {
		if c, ok := CodeOf(w); ok && c == string(code) {
			out = append(out, w)
		}
	}
	return out
}

func recoveryWarnings(t *testing.T, g *OASSchemaGenerator) []error {
	return warningsWithCode(t, g, CodeObserveAddressedWithoutRecoveryRoute)
}

// FIRES: examples/github-repo. get GET /repos/{org}/{name}, update PATCH with `name` in the body, no findby.
// The message carries the remedy. Issue 1183 is silent on the same definition (its own-address exclusion),
// so the two warnings do not double-report.
func TestGithubRepoExampleWarnsWithRemedy(t *testing.T) {
	g := githubRepoGen(t, nil)
	ws := recoveryWarnings(t, g)
	require.Len(t, ws, 1)
	p, _ := PathOf(ws[0])
	assert.Equal(t, "spec.resource.verbsDescription", p) // issue 1256: the array, no index
	msg := ws[0].Error()
	assert.Contains(t, msg, "spec.name")
	assert.Contains(t, msg, "Add a findby on a stable key")
	assert.Contains(t, msg, "excludedSpecFields")
	assert.Contains(t, msg, "UNIQUELY", "the uniqueness precondition travels with the remedy")
	assert.Empty(t, warningsWithCode(t, githubRepoGen(t, nil), CodeObserveAddressedByUpdatedField),
		"premise: 1183 does not report the own-address shape, so this is not a duplicate")
}

// The remedy has a cost the warning must state: identifiers are immutable at admission in the shipped CRD, so
// on a deployed kind adding the findby's key is refused (issue 1201). The sentence must sit between the
// excludedSpecFields/additionalStatusFields remedy and the uniqueness precondition, both unchanged.
func TestWithoutRecoveryWarningStatesIdentifiersImmutableCost(t *testing.T) {
	ws := recoveryWarnings(t, githubRepoGen(t, nil))
	require.Len(t, ws, 1)
	msg := ws[0].Error()

	const before = "(additionalStatusFields) so later calls bind it from there. "
	const after = "The findby recovers the object only "
	const cost = "refused at admission because identifiers are immutable"
	assert.Contains(t, msg, cost)
	assert.Contains(t, msg, "tracked in issue 1201")

	b, a, c := strings.Index(msg, before), strings.Index(msg, after), strings.Index(msg, cost)
	require.GreaterOrEqual(t, b, 0, "the fragment before the insertion is intact")
	require.GreaterOrEqual(t, a, 0, "the fragment after the insertion is intact")
	assert.Less(t, b, c, "the cost sentence follows the remedy fragment")
	assert.Less(t, c, a, "the cost sentence precedes the uniqueness fragment")
	assert.True(t, strings.HasPrefix(msg[b+len(before):], "On a kind that is already deployed"),
		"the inserted sentence starts immediately after the before-fragment")
	assert.True(t, strings.HasSuffix(msg[:a], "tracked in issue 1201. "),
		"the inserted sentence ends immediately before the after-fragment")
}

// SILENT: examples/rdc-sample-resource. The get is addressed by {id}, which the example excludes from spec and
// binds from status.
func TestRdcSampleExampleIsSilent(t *testing.T) {
	g := rdcSampleGen(t, nil)
	res, err := g.Generate()
	require.NoError(t, err)
	require.NotContains(t, string(res.SpecSchema), `"id"`, "premise: id is excluded from spec")
	require.Contains(t, string(res.StatusSchema), `"id"`, "premise: id is in status")
	assert.Empty(t, recoveryWarnings(t, rdcSampleGen(t, nil)))
}

// The github fixture fires because it lacks a findby on a stable key. Adding a findby on a key no update body
// carries (license_template is create-only) is not enough on its own (issue 1219); one on a key the update
// DOES carry fires too.
//
// Issue 1223 made this example's findby matchable: the response's one array-valued property (topics) holds
// scalars, so it is a field of the repository and the object IS the item. This test used to depend on the
// opposite reading. It now asserts what it always meant to, with a kind that genuinely cannot be
// recognised: a declared identifier the findby response does not carry at all.
func TestGithubRepoWithAFindByWhoseResponseLacksTheIdentifierStillWarns(t *testing.T) {
	require.Len(t, recoveryWarnings(t, githubRepoGen(t, nil)), 1, "control: the unmodified example fires")

	// Every binding of the findby (its path parameters included, which now count as keys) reads `source`, so
	// the two arms differ in that one field.
	findByOn := func(identifier, source string) func(*ResourceConfig) {
		return func(rc *ResourceConfig) {
			rc.Identifiers = []string{identifier}
			rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/repos/{org}/{name}",
				FieldMapping: []FieldMappingEntry{
					{InPath: "org", InCustomResource: source},
					{InPath: "name", InCustomResource: source},
					{InQuery: "q", InCustomResource: source},
				}})
		}
	}
	findBy := func(source string) func(*ResourceConfig) { return findByOn("no_such_field", source) }
	// Control for the retarget: the SAME findby with an identifier the response DOES carry is matchable
	// (issue 1223), so it is a recovery route and silent. Without this the arms below could not be told
	// apart from a test that fires whatever the identifier is.
	assert.Empty(t, recoveryWarnings(t, githubRepoGen(t, findByOn("full_name", "spec.license_template"))),
		"control: a findby that can recognise the object by a stable identifier is a recovery route")
	// Issue 1219 changed this arm's verdict from silent to warning. The identifier is absent from the
	// response of /repos/{org}/{name} (matchability reports CannotMatch for it), so the findby has no positive evidence of identity and binding an
	// uncarried key is not enough. The genuine silent arm, a findby that can recognise the object by a stable
	// identifier, is in TestRecoveryRouteNeedsPositiveEvidenceOfIdentity.
	assert.Len(t, recoveryWarnings(t, githubRepoGen(t, findBy("spec.license_template"))), 1,
		"a findby on an uncarried key that cannot recognise the object is not a recovery route")
	assert.Len(t, recoveryWarnings(t, githubRepoGen(t, findBy("spec.name"))), 1,
		"a findby on the key the update carries is not a recovery route")
}

// The other silent shapes, each against the firing control.
func TestObserveWithoutRecoveryRouteExclusions(t *testing.T) {
	require.Len(t, recoveryWarnings(t, githubRepoGen(t, nil)), 1, "control: the unmodified example fires")
	cases := map[string]func(*ResourceConfig){
		"no update verb": func(rc *ResourceConfig) {
			var keep []Verb
			for _, v := range rc.Verbs {
				if v.Action != ActionUpdate {
					keep = append(keep, v)
				}
			}
			rc.Verbs = keep
		},
		"no create verb": func(rc *ResourceConfig) {
			var keep []Verb
			for _, v := range rc.Verbs {
				if v.Action != ActionCreate {
					keep = append(keep, v)
				}
			}
			rc.Verbs = keep
		},
		"delegated observe": func(rc *ResourceConfig) { rc.ObserveDelegated = true },
		"findby key behind a resolver": func(rc *ResourceConfig) {
			rc.Verbs = append(rc.Verbs, Verb{Action: ActionFindBy, Method: "GET", Path: "/repos/{org}/{name}",
				FieldMapping: []FieldMappingEntry{{InQuery: "q", InCustomResource: "spec.name", ResolverType: "dependentLookup"}}})
		},
		"get addressed by status": func(rc *ResourceConfig) {
			rc.ExcludedSpecFields = []string{"name"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, recoveryWarnings(t, githubRepoGen(t, mutate)))
		})
	}
}

// SILENT on the 1183 shape: there the update is addressed by a field the observe does not read, 1183 fires,
// and this one must not repeat it. The premise is asserted, so the test cannot pass because 1183 went quiet.
func TestIssue1183ShapeIsNotReportedTwice(t *testing.T) {
	g := updatedFieldGen(nil, nil)
	require.Len(t, updatedFieldWarnings(t, g), 1, "premise: 1183 fires on this shape")
	assert.Empty(t, recoveryWarnings(t, updatedFieldGen(nil, nil)))
}

// CALL SITE. Dead code passes every behavioural test that calls the function directly. The tests above go
// through Generate, which is the render path's entry; this one asserts the wiring on the source as well, so
// that deleting the call, or moving it behind a guard, is a visible decision.
func TestWithoutRecoveryRouteDetectorIsWiredIntoGenerate(t *testing.T) {
	src := readSourceFile(t, "generator.go")
	n := strings.Count(src, "g.warnObserveAddressedWithoutRecoveryRoute(specSchema)")
	assert.Equal(t, 1, n, "generator.go must call the detector exactly once; found %d", n)
	assert.Contains(t, src, "generationWarnings = append(generationWarnings, g.warnObserveAddressedWithoutRecoveryRoute(specSchema)...)")
}

// A findby addressed by a PATH parameter is judged by the same predicate as a query key. The two arms differ
// in one field only: whether the update body carries `ref`.
func pathKeyGen(updateCarriesRef bool) *OASSchemaGenerator {
	item := obj(prop("id", scalar("string")), prop("name", scalar("string")), prop("ref", scalar("string")))
	ok := map[int]ResponseInfo{200: {Content: map[string]*Schema{"application/json": item}}}
	body := obj(prop("name", scalar("string")))
	if updateCarriesRef {
		body = obj(prop("name", scalar("string")), prop("ref", scalar("string")))
	}
	doc := &mockOASDocument{Paths: map[string]*mockPathItem{
		"/things": {Ops: map[string]Operation{"post": &mockOperation{RequestBody: RequestBodyInfo{
			Content: map[string]*Schema{"application/json": obj(prop("name", scalar("string")), prop("ref", scalar("string")))}}}}},
		"/things/{name}": {Ops: map[string]Operation{
			"get": &mockOperation{Parameters: []ParameterInfo{pparam("name")}, Responses: ok},
			"put": &mockOperation{Parameters: []ParameterInfo{pparam("name")}, Responses: ok,
				RequestBody: RequestBodyInfo{Content: map[string]*Schema{"application/json": body}}},
		}},
		"/things/by/{ref}": {Ops: map[string]Operation{"get": &mockOperation{Parameters: []ParameterInfo{pparam("ref")}, Responses: ok}}},
	}}
	rc := &ResourceConfig{
		Identifiers: []string{"id"}, // stable and in the findby response (issue 1219 needs positive identity)
		Verbs: []Verb{
			{Action: ActionCreate, Method: "POST", Path: "/things"},
			{Action: ActionGet, Method: "GET", Path: "/things/{name}"},
			{Action: ActionFindBy, Method: "GET", Path: "/things/by/{ref}"},
			{Action: ActionUpdate, Method: "PUT", Path: "/things/{name}"},
		},
	}
	return &OASSchemaGenerator{generatorConfig: DefaultGeneratorConfig(), resourceConfig: rc, docs: NewDocumentSet(doc)}
}

func TestFindByPathKeyIsJudgedLikeAQueryKey(t *testing.T) {
	// The update carries ref: the path-keyed findby breaks on the same edit, so it is not a recovery route.
	assert.Len(t, recoveryWarnings(t, pathKeyGen(true)), 1)
	// The update does not carry ref: the path-keyed findby IS the recovery route.
	assert.Empty(t, recoveryWarnings(t, pathKeyGen(false)))
}
