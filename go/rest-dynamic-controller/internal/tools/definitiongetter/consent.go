package getter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Cross-namespace consent for spec.configurationRef (issue 1371).
//
// A resource may name a Configuration in ANY namespace and the controller follows it, resolving the
// credential with its OWN rights. Whoever may create one resource can therefore use any Configuration the
// provider can read. This file asks Kubernetes whether the resource's namespace is allowed to use that one
// Configuration, before anything of the Configuration is read.
//
// WHY THE RIGHT IS CHECKED AND NOT A FIELD ON THE Configuration. A consent field has to be READ, so
// "no such Configuration" and "it exists but has not consented" arrive on different code paths and the
// obvious implementation answers them differently -- which tells a caller whether a Configuration they may
// not use exists. A SubjectAccessReview never reads the object, so that cannot happen by construction
// rather than by discipline. Agreed with the consumer who raised the requirement.
//
// WHY A NAMESPACE AND NOT A PERSON. Nearly every such resource is created by Krateo's own machinery, not by
// a person, so "may its creator use this?" would be asking about a service account that holds broad rights
// -- the same confused deputy one level up. The namespace is the only subject present on every path. The
// consequence is deliberate and documented: the grant covers EVERY service account of that namespace, and
// two people in one namespace are not told apart. That is a stated non-goal, not an oversight.
const (
	// ConsentEnabledEnv switches the check on. ABSENT OR UNPARSEABLE MEANS OFF, so an existing install that
	// has never heard of this behaves exactly as before. The default is NOT derived from `.Release.IsUpgrade`:
	// that is false under `helm template` and under GitOps rendering, which would switch it ON for precisely
	// the installs it is meant to spare.
	ConsentEnabledEnv = "CROSS_NAMESPACE_CONFIGURATION_CONSENT"

	// ConsentVerb is the verb a Role must grant on the Configuration for the consuming namespace.
	ConsentVerb = "use"
)

var sarGVR = schema.GroupVersionResource{
	Group:    "authorization.k8s.io",
	Version:  "v1",
	Resource: "subjectaccessreviews",
}

// ErrConfigurationConsentDenied is returned when the consuming namespace has no `use` grant.
//
// ITS WORDING IS PART OF THE FEATURE. It names neither the Configuration's name nor its namespace, and it
// is identical whether the Configuration is absent, present-without-consent, or present-with-consent-for
// somebody else. A message that distinguished those would hand back exactly the fact the check exists to
// withhold. The operator's own `kubectl auth can-i` answers the question for a namespace they do administer.
var ErrConfigurationConsentDenied = errors.New("this resource may not use a configuration in that namespace")

// consentEnabled reports whether the check is switched on.
func consentEnabled() bool {
	v, err := strconv.ParseBool(os.Getenv(ConsentEnabledEnv))
	return err == nil && v
}

// checkConfigurationConsent asks the API server whether every service account of consumerNS may `use` the
// named Configuration in cfgNamespace.
//
// IT FAILS CLOSED. If the review itself cannot be made -- no right to create one, the API server
// unreachable -- the reference is refused rather than allowed. A consent check that opens on its own error
// is not a consent check: the cheapest way past it would be to break it. The cost of this direction is that
// switching the feature on WITHOUT the accompanying grant refuses every cross-namespace reference, which is
// why the grant ships in the same change and why the error says which review failed.
func checkConfigurationConsent(ctx context.Context, dyn dynamic.Interface, consumerNS string, cfgGVR schema.GroupVersionResource, cfgName, cfgNamespace string) error {
	review := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SubjectAccessReview",
		"spec": map[string]interface{}{
			// The subject is the namespace, expressed as the group every one of its service accounts
			// belongs to. A Role granting `use` on this Configuration, bound to this group, is the grant.
			"groups": []interface{}{"system:serviceaccounts:" + consumerNS},
			"resourceAttributes": map[string]interface{}{
				"verb":      ConsentVerb,
				"group":     cfgGVR.Group,
				"resource":  cfgGVR.Resource,
				"name":      cfgName,
				"namespace": cfgNamespace,
			},
		},
	}}

	out, err := dyn.Resource(sarGVR).Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		// Deliberately wrapped and not swallowed: this is the one case an operator must be able to tell
		// apart from a refusal, because the fix is a missing grant on the CONTROLLER, not on the namespace.
		return fmt.Errorf("could not ask whether namespace %q may %s this configuration: %w", consumerNS, ConsentVerb, err)
	}

	allowed, found, err := unstructured.NestedBool(out.Object, "status", "allowed")
	if err != nil || !found {
		// An answer we cannot read is not an allowance. Same reasoning as the error path above.
		return fmt.Errorf("the authorization answer for namespace %q could not be read: %w", consumerNS, ErrConfigurationConsentDenied)
	}
	if !allowed {
		return ErrConfigurationConsentDenied
	}
	return nil
}
