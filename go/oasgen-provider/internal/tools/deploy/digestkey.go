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
// values under (issue 1365). A NEW key makes every digest already recorded on every CR incomparable:
// each recorded digest carries the `v2:` prefix, so it is not adopted, it simply fails to match -- which
// the controller reads as a rotation, and reports as drift, and an update then pushes. One vendor write
// per CR across the whole install, each re-sending a value nobody changed. For a kind whose update verb
// carries a credential that write is not idempotent at the vendor: a consumer measured it overwriting a
// user's self-chosen password, with Ready=True throughout. Re-rendering this object with a fresh random
// value on every reconcile would therefore do, on a schedule, the exact thing the feature prevents.
//
// It is also why the key is created HERE in Go rather than rendered as a chart asset beside the others:
// a template calling randAlphaNum produces a different value on every render by construction.
//
// NOT DELETED BY Undeploy, deliberately -- see the comment there.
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
