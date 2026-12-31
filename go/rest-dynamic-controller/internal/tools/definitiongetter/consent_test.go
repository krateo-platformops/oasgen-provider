package getter

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
)

// Issue 1371: a resource may name a Configuration in any namespace and the controller follows it with its
// own rights. These tests pin the two properties that make the check worth having -- it is asked BEFORE the
// Configuration is read, and a refusal performs no read at all -- rather than only that a denial denies.

var cfgGVRForConsent = schema.GroupVersionResource{Group: "test.io", Version: "v1alpha1", Resource: "feedconfigurations"}

// consentFixture builds a getter whose client records the ORDER of the calls that matter, and answers the
// review with `allowed`. A nil allowed means "make the review itself fail".
func consentFixture(t *testing.T, allowed *bool, cfg *unstructured.Unstructured) (*dynamicGetter, *[]string) {
	t.Helper()
	objs := []runtime.Object{}
	if cfg != nil {
		objs = append(objs, cfg)
	}
	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme,
		map[schema.GroupVersionResource]string{
			cfgGVRForConsent: "FeedConfigurationList",
			sarGVR:           "SubjectAccessReviewList",
		}, objs...)

	var calls []string
	client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		calls = append(calls, "review")
		if allowed == nil {
			return true, nil, errors.New("forbidden: cannot create subjectaccessreviews")
		}
		obj := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		_ = unstructured.SetNestedField(obj.Object, *allowed, "status", "allowed")
		return true, obj, nil
	})
	client.PrependReactor("get", "feedconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		calls = append(calls, "read-configuration")
		return false, nil, nil // fall through to the tracker
	})
	return &dynamicGetter{dynamicClient: client, pluralizer: fixedPluralizer{}}, &calls
}

func feedCR(ownNS, refNS, refName string) *unstructured.Unstructured {
	ref := map[string]interface{}{"name": refName}
	if refNS != "" {
		ref["namespace"] = refNS
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "test.io/v1",
		"kind":       "Feed",
		"metadata":   map[string]interface{}{"name": "f", "namespace": ownNS},
		"spec":       map[string]interface{}{"configurationRef": ref},
	}}
}

func feedConfig(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "test.io/v1alpha1",
		"kind":       "FeedConfiguration",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec":       map[string]interface{}{"configuration": map[string]interface{}{}},
	}}
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

// OFF IS THE DEFAULT, and only an explicit true switches it on. A typo must not enable a check that can
// refuse live traffic, and an absent variable -- an older asset against a newer binary -- must read as off.
func TestConsentIsOffUnlessTheVariableSaysTrue(t *testing.T) {
	t.Attr("okf-feature", "configuration-consent")
	for _, tc := range []struct {
		set  bool
		val  string
		want bool
	}{
		{false, "", false}, // absent
		{true, "", false},  // present but empty
		{true, "false", false},
		{true, "maybe", false}, // unparseable is OFF, not on
		{true, "TRUE", true},
		{true, "1", true},
		{true, "true", true},
	} {
		if tc.set {
			t.Setenv(ConsentEnabledEnv, tc.val)
		} else {
			t.Setenv(ConsentEnabledEnv, "")
			_ = os.Unsetenv(ConsentEnabledEnv)
		}
		if got := consentEnabled(); got != tc.want {
			t.Errorf("value %q (set=%v): consentEnabled()=%v, want %v", tc.val, tc.set, got, tc.want)
		}
	}
}

// THE SUBJECT IS THE NAMESPACE AND THE OBJECT IS ONE CONFIGURATION. A review that asked about the resource
// kind, or omitted the name, would grant a namespace every Configuration at once.
func TestTheReviewAsksAboutTheNamespaceAndOneNamedConfiguration(t *testing.T) {
	t.Attr("okf-feature", "configuration-consent")
	g, _ := consentFixture(t, yes(), nil)
	var seen *unstructured.Unstructured
	g.dynamicClient.(*fake.FakeDynamicClient).PrependReactor("create", "subjectaccessreviews",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			seen = action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
			out := seen.DeepCopy()
			_ = unstructured.SetNestedField(out.Object, true, "status", "allowed")
			return true, out, nil
		})

	if err := checkConfigurationConsent(context.Background(), g.dynamicClient, "consumer-ns", cfgGVRForConsent, "shared", "krateo-system"); err != nil {
		t.Fatalf("an allowed review must not error: %v", err)
	}
	if seen == nil {
		t.Fatal("no review was created at all")
	}
	groups, _, _ := unstructured.NestedStringSlice(seen.Object, "spec", "groups")
	if len(groups) != 1 || groups[0] != "system:serviceaccounts:consumer-ns" {
		t.Errorf("subject must be the consuming namespace's service accounts, got %v", groups)
	}
	for field, want := range map[string]string{
		"verb": "use", "resource": "feedconfigurations", "name": "shared", "namespace": "krateo-system", "group": "test.io",
	} {
		got, _, _ := unstructured.NestedString(seen.Object, "spec", "resourceAttributes", field)
		if got != want {
			t.Errorf("resourceAttributes.%s = %q, want %q", field, got, want)
		}
	}
}

// IT FAILS CLOSED. A check that opens when it cannot be made would be bypassed by breaking it.
func TestConsentFailsClosedWhenTheReviewCannotBeMade(t *testing.T) {
	t.Attr("okf-feature", "configuration-consent")
	g, _ := consentFixture(t, nil, nil) // nil => the review itself errors
	err := checkConfigurationConsent(context.Background(), g.dynamicClient, "consumer-ns", cfgGVRForConsent, "shared", "krateo-system")
	if err == nil {
		t.Fatal("an unanswerable review must refuse, not allow")
	}
	// It must be distinguishable from a refusal: the fix is a grant on the CONTROLLER, not on the namespace.
	if errors.Is(err, ErrConfigurationConsentDenied) {
		t.Errorf("a broken review must not look like a namespace refusal: %v", err)
	}
}

// A REFUSAL SAYS NOTHING ABOUT THE CONFIGURATION. The message is the channel a caller reads, so it must not
// carry the name or the namespace they were not allowed to reach.
func TestARefusalNamesNeitherTheConfigurationNorItsNamespace(t *testing.T) {
	g, _ := consentFixture(t, no(), nil)
	err := checkConfigurationConsent(context.Background(), g.dynamicClient, "consumer-ns", cfgGVRForConsent, "secret-name", "hidden-namespace")
	if !errors.Is(err, ErrConfigurationConsentDenied) {
		t.Fatalf("a denied review must return the refusal, got %v", err)
	}
	for _, leak := range []string{"secret-name", "hidden-namespace", "feedconfigurations"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the refusal leaks %q: %s", leak, err.Error())
		}
	}
}

// THE ORDER IS THE PROPERTY. On a refusal the Configuration must not be read at all -- otherwise the Get's
// own NotFound answers the question the refusal exists to withhold.
func TestNothingIsReadWhenConsentIsRefused(t *testing.T) {
	t.Attr("okf-feature", "configuration-consent")
	t.Setenv(ConsentEnabledEnv, "true")
	g, calls := consentFixture(t, no(), feedConfig("krateo-system", "shared"))

	err := g.processConfigurationRef(feedCR("consumer-ns", "krateo-system", "shared"), &Info{})
	if !errors.Is(err, ErrConfigurationConsentDenied) {
		t.Fatalf("want a refusal, got %v", err)
	}
	if got := strings.Join(*calls, ","); got != "review" {
		t.Errorf("a refusal must ask and stop; calls were [%s]", got)
	}
}

func TestTheReviewPrecedesTheRead(t *testing.T) {
	t.Setenv(ConsentEnabledEnv, "true")
	g, calls := consentFixture(t, yes(), feedConfig("krateo-system", "shared"))

	if err := g.processConfigurationRef(feedCR("consumer-ns", "krateo-system", "shared"), &Info{}); err != nil {
		t.Fatalf("an allowed reference must resolve: %v", err)
	}
	if got := strings.Join(*calls, ","); got != "review,read-configuration" {
		t.Errorf("the review must come first; calls were [%s]", got)
	}
}

// AN OWN-NAMESPACE REFERENCE IS THE ORDINARY CASE and is not reviewed -- with the check ON, so this pins the
// condition rather than the switch. The same holds for an explicitly empty namespace, which the Get treats as
// a cluster-scoped request rather than as "any namespace".
func TestAnOwnNamespaceReferenceIsNotReviewed(t *testing.T) {
	t.Attr("okf-feature", "configuration-consent")
	t.Setenv(ConsentEnabledEnv, "true")
	for _, tc := range []struct{ name, refNS string }{
		{"omitted", ""},
		{"stated but identical", "consumer-ns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, calls := consentFixture(t, no(), feedConfig("consumer-ns", "shared")) // would REFUSE if asked
			if err := g.processConfigurationRef(feedCR("consumer-ns", tc.refNS, "shared"), &Info{}); err != nil {
				t.Fatalf("an own-namespace reference must resolve: %v", err)
			}
			if got := strings.Join(*calls, ","); got != "read-configuration" {
				t.Errorf("no review may be made; calls were [%s]", got)
			}
		})
	}
}

// THE SWITCH ACTUALLY GATES IT: with the check off, a foreign reference resolves exactly as before. Without
// this, every test above would pass on a build that always refuses or always asks.
func TestWithTheCheckOffAForeignReferenceIsNotReviewed(t *testing.T) {
	t.Attr("okf-feature", "configuration-consent")
	t.Setenv(ConsentEnabledEnv, "false")
	g, calls := consentFixture(t, no(), feedConfig("krateo-system", "shared"))

	if err := g.processConfigurationRef(feedCR("consumer-ns", "krateo-system", "shared"), &Info{}); err != nil {
		t.Fatalf("with the check off a foreign reference must resolve: %v", err)
	}
	if got := strings.Join(*calls, ","); got != "read-configuration" {
		t.Errorf("no review may be made when switched off; calls were [%s]", got)
	}
}
