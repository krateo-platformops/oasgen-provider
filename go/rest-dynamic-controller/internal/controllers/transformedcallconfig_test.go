package restResources

import (
	"context"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/text"
	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/builder"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestNoBodySendingCallSiteBypassesTheHelper encodes the invariant issue 718 is actually about.
//
// The bug was not a missing line. It was that build-and-transform were TWO steps, copied into three
// places, so a fourth call path could do the first half and look complete. A test asserting "dispatch
// applies the transform" would pass today and say nothing about the fifth caller.
//
// So the assertion is on the SHAPE: builder.BuildCallConfig is called from exactly one place that sends
// a body -- buildTransformedCallConfig -- and every other occurrence must be at a call that sends none.
// Those are enumerated below BY INTENT rather than by count, so a new one has to be justified here
// instead of bumping a number.
func TestNoBodySendingCallSiteBypassesTheHelper(t *testing.T) {
	// Counted across the whole package, because the point is that no file gets to be special.
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading the package directory: %v", err)
	}

	call := regexp.MustCompile(`builder\.BuildCallConfig\(`)
	type site struct {
		file string
		line int
		text string
	}
	var sites []site
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, rerr := os.ReadFile(name)
		if rerr != nil {
			t.Fatalf("reading %s: %v", name, rerr)
		}
		for i, l := range strings.Split(string(raw), "\n") {
			if call.MatchString(l) {
				sites = append(sites, site{file: name, line: i + 1, text: strings.TrimSpace(l)})
			}
		}
	}

	// POSITIVE CONTROL. If the regexp, the directory walk or the file filter is broken, `sites` is empty
	// and every assertion below passes by vacuity -- which is exactly the failure this whole test exists
	// to prevent in the production code.
	if len(sites) == 0 {
		t.Fatal("found no builder.BuildCallConfig call sites at all. The call exists in this package, so " +
			"this means the scan is broken and the assertions below would pass over anything")
	}

	// The ONLY body-sending caller. Create, Update, Delete (both its build and its rebuild) and the
	// dispatch verb all go through it.
	const helper = "transformedcallconfig.go"

	// THE BODY-LESS CALLERS, ENUMERATED. Every one builds for apiaction.Get or apiaction.FindBy: a read
	// assembles no body, so there is nothing for a whole-document program to run over. builder.go says as
	// much on the RequestTransform field itself.
	//
	// THIS LIST USED TO SAY "and passes nil for `resolved`", AND THAT WAS THE PROBLEM (issue 1296). The nil
	// was incidental -- nobody chose it -- but stated beside a reason that IS deliberate, it read as part of
	// the same decision. It is not: `resolved` carries dependent lookups and resolvers, which a read needs
	// exactly as much as a write, and passing nil meant every Resolver-backed mapping on a get or a findby
	// was silently dropped. The two observe paths now resolve first, via resolvedcallconfig.go. The rest of
	// this list still passes nil and is still wrong to; see issue 1296 for the audit.
	//
	// This list is the audit that found the fix complete. Issue 718 was reported against ONE path; writing
	// this test enumerated every call site against the contract instead of against the symptom, and all
	// nine others turned out to be reads. That is the result -- not an assumption -- and it is why the fix
	// is one call site rather than an unknown number.
	//
	// A NEW FILE MUST JOIN THIS LIST WITH ITS REASON, or the test fails. That is the point: a site added
	// without a reason is exactly how dispatch came to exist.
	bodyless := map[string]string{
		"async_handler.go":     "apiaction.Get -- polls the async operation",
		"async_requeue.go":     "apiaction.Get -- polls the async operation (two sites)",
		"dispatch.go":          "apiaction.FindBy -- observeDispatch's correlation walk. The DISPATCH call itself goes through the helper; TestDispatchGoesThroughTheHelper pins that separately",
		"mutate_restaction.go": "apiaction.Get -- reads before mutating a RestAction",
		"resolvedcallconfig.go": "apiaction.Get and apiaction.FindBy -- the four IDENTITY-DETERMINING reads, moved here by " +
			"issue 1296: the observe's get and findby, the existence probe, and the delete-identifier " +
			"recovery. They send no body, so the reason they bypass the transform helper is unchanged; what " +
			"changed is that they now RESOLVE the verb's dependent lookups and resolvers first instead of " +
			"passing a literal nil. The line is drawn at IDENTITY: these four decide WHICH object is read, " +
			"created against or deleted, so a dropped filter changes the subject rather than the detail. " +
			"The paths still below -- the partial read, the async polls, the dispatch correlation walk -- " +
			"read an object already identified. They are still wrong to pass nil; see issue 1296. " +
			"TestTheIdentityReadsGoThroughTheResolvingHelper pins that these four no longer call " +
			"builder.BuildCallConfig directly",
	}

	for _, s := range sites {
		if s.file == helper {
			continue
		}
		reason, ok := bodyless[s.file]
		if !ok {
			t.Errorf("%s:%d calls builder.BuildCallConfig outside %s:\n\t%s\n"+
				"If this call sends a BODY it must go through buildTransformedCallConfig, or a "+
				"requestTransform declared on its verb is accepted and silently dropped -- issue 718. "+
				"If it sends no body, add this file to the bodyless map above with the reason.",
				s.file, s.line, helper, s.text)
			continue
		}
		_ = reason
	}

	// And the helper must actually be the thing that transforms, or the indirection above proves nothing.
	raw, rerr := os.ReadFile(helper)
	if rerr != nil {
		t.Fatalf("reading %s: %v", helper, rerr)
	}
	body := string(raw)
	for _, want := range []string{"builder.BuildCallConfig(", "fieldmapping.ApplyRequestTransform("} {
		if !strings.Contains(body, want) {
			t.Errorf("%s does not contain %s. The helper every body-sending caller routes through must do "+
				"BOTH halves; without this, routing them through it is worse than the duplication it replaced.",
				helper, want)
		}
	}
}

// TestDispatchGoesThroughTheHelper is the narrow companion to the shape test above: it pins the specific
// regression, so a failure says "dispatch lost its transform again" rather than "the shape changed".
//
// Kept separate on purpose. The shape test would still pass if dispatch stopped calling the helper
// altogether and built its own config some other way; this one would not.
func TestDispatchGoesThroughTheHelper(t *testing.T) {
	raw, err := os.ReadFile("dispatch.go")
	if err != nil {
		t.Fatalf("reading dispatch.go: %v", err)
	}

	// Scoped to createDispatch's own body. The file also holds observeDispatch, whose correlation walk is
	// a findby and legitimately calls builder.BuildCallConfig -- asserting over the whole file would make
	// this test fail for a correct reason and teach the next reader to relax it.
	const marker = "func (h *handler) createDispatch("
	whole := string(raw)
	start := strings.Index(whole, marker)
	if start < 0 {
		t.Fatalf("dispatch.go no longer declares %s. If it was renamed, this test must follow it: it is the "+
			"only thing pinning the specific regression of issue 718", marker)
	}
	rest := whole[start+len(marker):]
	end := strings.Index(rest, "\nfunc ")
	if end < 0 {
		end = len(rest)
	}
	s := rest[:end]

	if !strings.Contains(s, "buildTransformedCallConfig(") {
		t.Error("dispatch.go does not call buildTransformedCallConfig. A requestTransform declared on an " +
			"action: dispatch verb is then parsed, validated, admitted, plumbed to the call and dropped -- " +
			"and the vendor may ACCEPT the untransformed body, filing a record that carries no correlation " +
			"token and can never be observed again (issue 718)")
	}
	if strings.Contains(s, "builder.BuildCallConfig(") {
		t.Error("dispatch.go calls builder.BuildCallConfig directly again, which is how it lost the " +
			"transform in the first place")
	}
}

// TestBuildTransformedCallConfigEmptyBody pins the caller's half of issue 1130. BuildCallConfig gives every
// verb an initialised empty map, so the helper must tell a body-taking verb (transform runs, it may inject
// required-but-nullable members) from one that takes none (a DELETE must not acquire a body).
func TestBuildTransformedCallConfigEmptyBody(t *testing.T) {
	prog := &getter.JQProgram{Inline: `. + {required_status_checks: null, enforce_admins: null}`}
	mg := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}
	build := func(method string, body text.StringSet) *restclient.RequestConfiguration {
		ci := &builder.CallInfo{
			Method:           method,
			ReqParams:        &builder.RequestedParams{Body: body},
			RequestTransform: prog,
		}
		conf, err := buildTransformedCallConfig(context.Background(), ci, mg, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return conf
	}

	for _, method := range []string{"PUT", "POST", "PATCH"} {
		conf := build(method, text.StringSet{})
		want := map[string]interface{}{"required_status_checks": nil, "enforce_admins": nil}
		if !reflect.DeepEqual(conf.Body, want) {
			t.Errorf("%s with an empty assembled body: transform did not run, got %#v want %#v", method, conf.Body, want)
		}
	}

	// A DELETE (no body slot, so ReqParams.Body is nil) with nothing assembled gets no body invented.
	conf := build("DELETE", nil)
	if m, ok := conf.Body.(map[string]interface{}); !ok || len(m) != 0 {
		t.Errorf("DELETE acquired a body from the requestTransform: %#v", conf.Body)
	}
}

// shippedConditionalNullProgram is a byte copy of the requestTransform a consumer ships on its
// branch-protection RestDefinition (the github-provider-kog session reported it, wrapper included).
//
// It is the has()-CONDITIONAL form, and that is deliberate: an unconditional `enforce_admins: null` would
// rewrite a user's explicit `enforce_admins: false` to null. TestBuildTransformedCallConfigEmptyBody above
// pins a different, unconditional program; both forms are legitimate, so do not "simplify" either fixture
// into the other. The unconditional fixture can never reach the branch where has() is false, and can never
// show an explicitly supplied value surviving.
//
// A consumer raised its chart's oasgen floor to >= 1.8.6 on this behaviour.
const shippedConditionalNullProgram = `. + {
  required_status_checks: (if has("required_status_checks") then .required_status_checks else null end),
  enforce_admins: (if has("enforce_admins") then .enforce_admins else null end),
  required_pull_request_reviews: (if has("required_pull_request_reviews") then .required_pull_request_reviews else null end),
  restrictions: (if has("restrictions") then .restrictions else null end)
}`

// TestBuildTransformedCallConfigConditionalNullForm exercises the shipped has()-conditional program through
// the real helper, on both the create (POST) and update (PUT, same endpoint shape) verbs, because the
// consumer applies the same program to both.
//
// How the assertions tell three states apart: each member is read with the two-value map lookup
// `v, present := m[key]`. "absent" is !present. "present with nil" is present && v == nil. "present with
// false" is present && v is a bool equal to false -- checked with a type assertion, never with a truthiness
// test or reflect.DeepEqual against a loosely typed map, so false, nil and a missing key cannot be confused.
func TestBuildTransformedCallConfigConditionalNullForm(t *testing.T) {
	members := []string{"required_status_checks", "enforce_admins", "required_pull_request_reviews", "restrictions"}
	prog := &getter.JQProgram{Inline: shippedConditionalNullProgram}

	build := func(t *testing.T, action apiaction.APIAction, method string, spec map[string]interface{}) map[string]interface{} {
		t.Helper()
		mg := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
		ci := &builder.CallInfo{
			Action: action,
			Method: method,
			ReqParams: &builder.RequestedParams{
				Body: text.NewStringSet(members...),
			},
			RequestTransform: prog,
		}
		conf, err := buildTransformedCallConfig(context.Background(), ci, mg, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		m, ok := conf.Body.(map[string]interface{})
		if !ok {
			t.Fatalf("%s: body is %T, want a map", method, conf.Body)
		}
		return m
	}
	requireNil := func(t *testing.T, m map[string]interface{}, key string) {
		t.Helper()
		v, present := m[key]
		if !present {
			t.Errorf("%s: key absent, want present with null", key)
		} else if v != nil {
			t.Errorf("%s: got %#v, want null", key, v)
		}
	}

	verbs := []struct {
		name   string
		action apiaction.APIAction
		method string
	}{
		{"create", apiaction.Create, "POST"},
		{"update", apiaction.Update, "PUT"},
	}
	for _, vb := range verbs {
		t.Run(vb.name+"/empty input: has() is false, all four are null", func(t *testing.T) {
			m := build(t, vb.action, vb.method, map[string]interface{}{})
			for _, k := range members {
				requireNil(t, m, k)
			}
		})

		t.Run(vb.name+"/explicit false survives, the other three are null", func(t *testing.T) {
			m := build(t, vb.action, vb.method, map[string]interface{}{"enforce_admins": false})
			v, present := m["enforce_admins"]
			if !present {
				t.Fatalf("enforce_admins: key absent, want present with false")
			}
			if v == nil {
				t.Fatalf("enforce_admins: is null, want false -- the program overwrote a user's explicit false")
			}
			b, isBool := v.(bool)
			if !isBool || b {
				t.Fatalf("enforce_admins: got %#v (%T), want bool false", v, v)
			}
			for _, k := range []string{"required_status_checks", "required_pull_request_reviews", "restrictions"} {
				requireNil(t, m, k)
			}
		})
	}
}
