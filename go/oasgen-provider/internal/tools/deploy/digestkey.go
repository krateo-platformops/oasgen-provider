package deploy

import (
	"context"
	"crypto/rand"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// DigestKeySecretSuffix is appended to the generated controller's own name, so the Secret is
	// `<restdefinition-name>-controller-digest-key`. The generated Deployment passes this name to the
	// controller and the generated Role grants it BY NAME; the controller never builds it.
	DigestKeySecretSuffix = "-digest-key"

	// DigestKeySecretEntry is the entry inside that Secret holding the key. It is mirrored by
	// restResources.DefaultDigestKeySecretEntry in the other module -- the two are separate Go modules,
	// so they cannot share a constant; digest_key_contract_test.go pins them against each other.
	DigestKeySecretEntry = "key"

	// digestKeyBytes is the HMAC key length. 32 bytes is SHA-256's block-independent full strength; a
	// longer key is hashed down by HMAC and buys nothing.
	digestKeyBytes = 32
)

// DigestKeySecretName returns the key Secret's name for a generated controller.
func DigestKeySecretName(restDefinitionName string) string {
	return restDefinitionName + ControllerResourceSuffix + DigestKeySecretSuffix
}

// EnsureDigestKeySecret creates the resolver-digest HMAC key if it does not exist, and otherwise leaves
// it exactly as it is.
//
// CREATE-IF-ABSENT, NEVER APPLY, AND THAT IS THE WHOLE POINT OF THIS FUNCTION EXISTING AT ALL.
//
// Every other object in this package is applied on every reconcile, which is right for a Deployment and
// catastrophic for this Secret. The key is what the generated controllers fingerprint referenced Secret
// values under (issue 1365). A NEW key makes every digest already recorded on every CR incomparable with
// the ones this controller now computes.
//
// WHAT THAT COSTS TODAY, and this paragraph was wrong until azuredevops-provider-kog read it: a digest
// written under a different key is ADOPTED, not pushed, because the key id in the digest identifies the
// key that wrote it. So a replaced key costs one adoption per CR and NO vendor write. The paragraph
// previously said a new key "simply fails to match", was read as a rotation, and pushed one vendor write
// per CR -- true before the key id existed, and it described the very defect the key id was added to fix.
// A comment that survives the fix to the thing it describes argues for the wrong design next time.
//
// It is STILL create-if-absent, for a reason that outlives that correction: an adoption is a baseline
// taken WITHOUT comparison, so for one pass per CR a real change to a referenced value cannot be
// distinguished from the key change and is not pushed. Re-rendering this Secret on every reconcile would
// put every resource permanently in that state -- never comparing anything, and never detecting the
// rotation this feature exists to detect.
//
// It is also why the key is created HERE in Go rather than rendered as a chart asset beside the others:
// a template calling randAlphaNum produces a different value on every render by construction.
//
// NOT DELETED BY Undeploy, deliberately: see the comment on the key Secret in Undeploy itself. One
// Secret named <restdefinition>-controller-digest-key is therefore left behind per deleted
// RestDefinition, which is documented rather than silent -- see go/oasgen-provider/docs/resolver-digest.md.

func EnsureDigestKeySecret(ctx context.Context, kube client.Client, nsName types.NamespacedName, labels map[string]string, dryRun bool) (string, error) {
	name := DigestKeySecretName(nsName.Name)
	key := types.NamespacedName{Namespace: nsName.Namespace, Name: name}

	var existing corev1.Secret
	err := kube.Get(ctx, key, &existing)
	switch {
	case err == nil:
		// PRESENT, SO NOTHING IS WRITTEN. Not even a label reconcile: a write to this Secret is
		// harmless to the key, but the controllers read it and a needless write is the habit this
		// feature exists to break.
		return name, nil
	case !apierrors.IsNotFound(err):
		return "", fmt.Errorf("reading the resolver digest key secret %s/%s: %w", key.Namespace, key.Name, err)
	}

	material := make([]byte, digestKeyBytes)
	if _, rerr := rand.Read(material); rerr != nil {
		// crypto/rand failing is not something to paper over with a weaker source.
		return "", fmt.Errorf("generating the resolver digest key for %s/%s: %w", key.Namespace, key.Name, rerr)
	}

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: key.Namespace,
			Labels:    labels,
		},
		Type: corev1.SecretTypeOpaque,
		// Data, not StringData: the bytes are random and not text.
		Data: map[string][]byte{DigestKeySecretEntry: material},
	}

	var createOpts []client.CreateOption
	if dryRun {
		createOpts = append(createOpts, client.DryRunAll)
	}
	if cerr := kube.Create(ctx, sec, createOpts...); cerr != nil {
		if apierrors.IsAlreadyExists(cerr) {
			// Another reconcile won the race. Its key is as good as this one and is already the one the
			// controllers will read, so this one is discarded rather than forced.
			return name, nil
		}
		return "", fmt.Errorf("creating the resolver digest key secret %s/%s: %w", key.Namespace, key.Name, cerr)
	}
	return name, nil
}

// DigestKeySecretMissing answers whether the key Secret is absent. It exists because
// EnsureDigestKeySecret CANNOT answer that question during Observe.
//
// FOUND ON A CLUSTER (issue 1365) by azuredevops-provider-kog, who deleted the Secret and watched it not
// come back. Observe calls Deploy with DryRunServer, so EnsureDigestKeySecret's Create carries
// client.DryRunAll: it reports success, creates nothing, and returns the name. The rendered Deployment is
// therefore byte-identical with the Secret present or absent, both digests match, no drift is reported,
// Update never runs -- and Update is the only path that really creates it. The Secret stays missing for
// good. A running controller does not notice, because it holds the key in memory for its process's life;
// the next restart has no key at all, and after the grace window every resource of that kind reports
// DigestKeyUnavailable pointing at a Secret nothing will ever recreate.
//
// EXACTLY THE SHAPE OF #473, in the same Observe function: "a Role deleted by hand left this check
// satisfied and Update unreachable", because a digest of what an object was BUILT FROM cannot express
// whether the object EXISTS. I read that comment while adding this feature and still reproduced it.
//
// Plain Get, never a dry run: the question is about the cluster, not about a render.
func DigestKeySecretMissing(ctx context.Context, kube client.Client, nsName types.NamespacedName) (bool, error) {
	key := types.NamespacedName{Namespace: nsName.Namespace, Name: DigestKeySecretName(nsName.Name)}
	var sec corev1.Secret
	switch err := kube.Get(ctx, key, &sec); {
	case err == nil:
		return false, nil
	case apierrors.IsNotFound(err):
		return true, nil
	default:
		// NOT "missing": a transient read failure must not be reported as absence, or every API blip
		// flaps a healthy resource into Creating.
		return false, fmt.Errorf("reading the resolver digest key secret %s/%s: %w", key.Namespace, key.Name, err)
	}
}
