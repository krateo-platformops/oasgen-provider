package deploy

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrRBACUnrenderable reports that the probe could not even BUILD the set it wanted to look for, so it
// learned nothing about the cluster either way.
//
// It exists because the two failures underneath this probe must not be answered alike. Reading the cluster
// can fail transiently (an API blip), and treating that as "missing" would manufacture the very state the
// probe detects. Rendering can fail because the YAML assets are not readable at all -- a controller whose
// image or asset path is wrong. That is not a fact about the cluster's RBAC, so it must not change what
// Observe concludes; it must leave the surrounding branch exactly as it found it.
//
// Measured, not reasoned: wiring this probe in with a single error path broke
// TestObserveReportsAnUnreadyControllerAsExisting, an OLDER test whose fixture ships no RBAC assets. The
// probe turned a readable Observe into a failing one. A diagnostic that can break the path it reports on
// is worse than no diagnostic.
var ErrRBACUnrenderable = errors.New("the RBAC set could not be rendered, so its presence is unknown")

// RenderedRBACObjects returns the RBAC objects Deploy would install, AS RENDERED, with their names and
// namespaces already set by the templates.
//
// IT RENDERS THEM RATHER THAN NAMING THEM. The names live in the YAML assets, not in Go, and this file is
// one directory from the comment that records what happens when a Go string and a template are both
// trusted to say the same thing: the agreement check "compared the Go format string with the YAML
// template's text, and both read <resource>-<apiGroup>-<apiVersion> -- the same WORDS bound to different
// VALUES". A probe that rebuilt the names here would be a third derivation able to disagree with the two
// that already exist, and it would disagree SILENTLY -- reporting a healthy set as missing, or a missing
// set as healthy, depending on which way the drift went.
//
// So the probe and the installer read the same render. There is nothing left for them to disagree about.
func RenderedRBACObjects(opts DeployOptions) ([]client.Object, error) {
	sa, clusterrole, clusterrolebinding, role, rolebinding, err := createRBACResources(
		opts.GVR, opts.NamespacedName, opts.ConfigurationGVR, opts.RBACFolderPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRBACUnrenderable, err)
	}
	return []client.Object{&sa, &clusterrole, &clusterrolebinding, &role, &rolebinding}, nil
}

// RenderedRBACMissing reports the rendered RBAC objects that are NOT in the cluster, by their kind and
// name, and whether any are missing at all.
//
// WHY THIS EXISTS, and why it is an existence check and not another digest: issue 1394, which is the THIRD
// instance of one shape in a single Observe function. #473 was "a Role deleted by hand left this check
// satisfied and Update unreachable". DigestKeySecretMissing in this same package records the second, and
// its comment states the reason both failed: "a digest of what an object was BUILT FROM cannot express
// whether the object EXISTS". A render digest is unchanged by somebody deleting the rendered object, so
// every check derived from one is blind to deletion by construction.
//
// Plain Get, never a dry run: the question is about the cluster, not about a render.
//
// A read failure is NOT absence, exactly as in DigestKeySecretMissing. Reporting one as missing would turn
// an API blip into a redeploy of five objects on a controller that is merely starting.
func RenderedRBACMissing(ctx context.Context, kube client.Client, opts DeployOptions) ([]string, error) {
	objs, err := RenderedRBACObjects(opts)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, o := range objs {
		kind := fmt.Sprintf("%T", o)
		switch err := kube.Get(ctx, client.ObjectKeyFromObject(o), o); {
		case err == nil:
		case apierrors.IsNotFound(err):
			missing = append(missing, fmt.Sprintf("%s %s", kind, client.ObjectKeyFromObject(o)))
		default:
			return nil, fmt.Errorf("reading the rendered RBAC object %s %s: %w", kind, client.ObjectKeyFromObject(o), err)
		}
	}
	return missing, nil
}
