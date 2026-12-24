package restResources

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/fieldmapping"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// statusResolvedResolversDigest is the status key this controller writes.
//
// oasgen-provider DECLARES it (oas2jsonschema.StatusResolvedResolversDigest). It is a separate Go
// module in this same repository and that constant lives under internal/, so the two cannot share a
// definition -- `testdata/resolver-digest-contract.json` pins them against each other instead. If
// they ever disagree, the apiserver prunes every write this controller makes, the write exits 0, and
// the rotation stays undetected: issue 598's own defect arriving through its fix. See
// shared_resolver_digest_test.go.
const statusResolvedResolversDigest = "resolvedResolversDigest"

var secretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// resolverDigestVersionPrefix tags every digest this controller computes.
//
// WHY A TAG AT ALL: the recorded digest is the only state that survives a controller upgrade, and two
// incompatible schemes now exist for it -- the unkeyed resourceVersion fingerprint this controller used
// to write, and the keyed value fingerprint it writes now. They are both 64 hex characters, so without a
// tag the two are indistinguishable, and a scheme change would read as a rotation on every resource at
// once: one vendor write per CR, each re-sending a value nobody changed. For the kinds where the
// referenced Secret holds a credential, that write is the defect in issue 1365, multiplied by the whole
// install.
//
// The tag is a PREFIX rather than a separate status field because a separate field would be pruned by
// exactly the CRDs that predate the feature, leaving a keyed digest with no way to say it was keyed.
const resolverDigestVersionPrefix = "v2:"

// errDigestKeyUnavailable marks an error as being about THIS CONTROLLER'S OWN KEY.
//
// resolverDigestNow fails for three different reasons -- the sources could not be resolved, a
// REFERENCED Secret could not be read, or the key could not be read -- and only the third is a key
// problem. Without this marker the condition reported "this controller cannot read Secret <the key>"
// for all three, naming the wrong Secret and the wrong cause on a resource whose actual problem is its
// own credential. A false diagnosis written onto the resource is worse than the silence it replaced.
//
// Found by checking a claim azuredevops-provider-kog made about the cache, rather than by the claim
// itself. The other two keep logging only, which is right: a referenced Secret that cannot be read
// breaks resolution and fails the next create or update visibly.
//
// MARKED WHERE IT ARISES, inside resolverDigestKey, and not at a call site. The first attempt marked it
// in resolverDigestNow, which is unreachable for a key failure: fingerprintSource reads the key for
// every source before that branch, so the error had already surfaced unmarked and the condition could
// never appear at all. Same reviewer, next pass.
//
// WHEN BOTH ARE BROKEN -- a referenced Secret unreadable AND the key missing -- the referenced one
// surfaces first, so the operator gets the log line and no key condition until that is repaired, after
// which the key condition follows. Deliberate: the referenced Secret is the one that also breaks writes.
var errDigestKeyUnavailable = errors.New("the resolver digest key is unavailable")

// resolverDigestKeyIDLen is how many hex characters of the key's own id a digest carries.
//
// 16 rather than 8: the id only has to make two DIFFERENT keys produce different ids, and 64 bits of a
// MAC makes an accidental collision -- which would read as "same key", and so as a real rotation across
// the install -- not worth thinking about again.
const resolverDigestKeyIDLen = 16

// keyedDigestShape matches a digest this controller wrote: tag, key id, digest.
//
// THE KEY ID CLOSES A DEFECT keycloak-provider-kog found by reading the first build. Without it a digest
// says which SCHEME wrote it but not which KEY. The key Secret is created create-if-absent, which
// protects the scheduled case -- no reconcile re-rolls it -- and not the case that actually happens:
// somebody deletes the Secret, or a restore brings the CRs back with their status and not this Secret.
// The provider then creates a NEW key, and after the controller's next start (the old one is cached until
// then) every recorded digest fails to match, is not legacy-shaped, and reads as a ROTATION: one vendor
// write per CR across the whole install, at a pod restart possibly days later, with nothing connecting
// the two events. That is issue 1365's own defect at install scale, arriving through its fix.
//
// With the id in the digest a key change is DISTINGUISHABLE from a value change: a different id means the
// values cannot be compared and are adopted; the same id with a different digest is a real rotation.
// Issue 1365 recorded the opposite expectation -- "rotating is a bootstrap" -- which was wrong about this
// build, because a tagged digest is not empty and so never reached the bootstrap branch.
//
// BUILT FROM THE CONSTANTS, never spelled out. A literal `{16}` here would silently disagree with
// resolverDigestKeyIDLen the moment anyone changed it: digestKeyID would emit a shorter id,
// every digest this controller writes would stop matching its own shape, every comparison would
// fall through to `rotated`, and the install would push every credential it has. The one thing
// this whole change exists to prevent, reachable by editing a number.
var keyedDigestShape = regexp.MustCompile(
	fmt.Sprintf(`^%s([0-9a-f]{%d}):[0-9a-f]{64}$`,
		regexp.QuoteMeta(resolverDigestVersionPrefix), resolverDigestKeyIDLen))

// digestKeyID derives the key's public id: a MAC of a fixed label under the key itself.
//
// It reveals nothing about the key -- it is a MAC output, not a prefix of the key material -- and it is
// stable for that key's life, which is what makes "same key" answerable without putting the key anywhere
// a reader of the CR can reach.
func digestKeyID(key []byte) string {
	m := hmac.New(sha256.New, key)
	// A FIXED LABEL, different from anything fingerprintSource feeds the same key, so an id can never
	// coincide with a value fingerprint.
	m.Write([]byte("key-id"))
	return hex.EncodeToString(m.Sum(nil))[:resolverDigestKeyIDLen]
}

// keyedDigestUnderAnotherKey reports whether `recorded` is a well-formed digest of this scheme written
// under a DIFFERENT key than `computed` was.
//
// BOTH must be well formed. A malformed recorded value is not "another key's digest" -- it is something a
// person wrote, and it must keep pushing.
func keyedDigestUnderAnotherKey(recorded, computed string) bool {
	r := keyedDigestShape.FindStringSubmatch(recorded)
	c := keyedDigestShape.FindStringSubmatch(computed)
	if r == nil || c == nil {
		return false
	}
	return r[1] != c[1]
}

// legacyUnkeyedDigest matches a digest written by the pre-keyed scheme: exactly 64 lowercase hex
// characters, no prefix. That is `hex.EncodeToString` of a SHA-256 sum and nothing else.
//
// THE SHAPE IS THE TEST, and it is anchored at both ends deliberately. Anything that is not this exact
// shape -- a `v2:` digest that does not match, a hand-written sentinel, 63 or 65 characters, uppercase
// hex, junk -- is NOT adopted. It falls through to rotated, so the operator practice of clearing or
// overwriting the field to force a push keeps working. Adopting on a loose match would silently disable
// that, and the operator would have no way to tell a push that was adopted from one that was never seen.
var legacyUnkeyedDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// isLegacyUnkeyedDigest reports whether a recorded digest came from the unkeyed scheme.
func isLegacyUnkeyedDigest(recorded string) bool {
	return legacyUnkeyedDigest.MatchString(recorded)
}

// digestVersionTag names the scheme a recorded digest was written by, for a log field.
//
// "untagged" is the answer for everything the unkeyed scheme produced, which is every value this feature
// adopts today. The function is written generally anyway so that a later scheme adopting from `v2:`
// reports something true rather than this function's one hard-coded answer.
func digestVersionTag(recorded string) string {
	if i := strings.Index(recorded, ":"); i > 0 {
		return recorded[:i+1]
	}
	return "untagged"
}

// digestKeySource locates the HMAC key this controller fingerprints referenced Secret values with.
//
// GIVEN, NOT DERIVED -- the same rule the generated Deployment states for the ownership Lease name, and
// for the same reason it states there: a controller that computes a name its own Role does not grant
// cannot read the object, and the failure arrives at runtime on a consumer's cluster rather than at
// render time. The generated Deployment passes the name; this controller never builds it.
type digestKeySource struct {
	// Namespace is the controller's OWN namespace (POD_NAMESPACE), not the watched one, which is empty
	// for a cluster-wide watch.
	Namespace string
	// Name is the key Secret's name, as the generated Deployment supplies it.
	Name string
	// Key is the entry inside that Secret holding the HMAC key.
	Key string
}

// updateScopedSecretRefMapping returns the UPDATE verb's field-mapping entries, which are the only
// ones whose secretRef resolvers may contribute to the digest.
//
// THE SCOPE RULE, and it is a correctness constraint rather than a narrowing for economy. A digest
// difference's only remedy is an update. A resolver the update verb does not send is one whose
// rotation an update cannot push, so a difference in it can never be retired: Observe would report
// drift, Update would issue a request that does not carry the value, the next Observe would see the
// same difference, and so on -- one vendor write per poll, per CR, forever.
//
// This controller already applies exactly this principle to ordinary drift a few hundred lines up
// ("No update verb, or one without a JSON body, means nothing about this resource is fixable by an
// update -- so nothing should be reported as drift"). A digest is drift arriving by another channel
// and it takes the same rule.
//
// Returning nothing when there is no update verb is therefore the right answer and not a degenerate
// case: such a resource has no remedy for anything, so it reports no drift of any kind.
func updateScopedSecretRefMapping(r *getter.Resource) []getter.FieldMappingItem {
	if r == nil {
		return nil
	}
	for _, v := range r.VerbsDescription {
		if !strings.EqualFold(v.Action, string(apiaction.Update)) {
			continue
		}
		return v.FieldMapping
	}
	return nil
}

// resolverDigestSources collects the update-scoped secretRef sources for this CR instance. No I/O.
func resolverDigestSources(r *getter.Resource, mg *unstructured.Unstructured) ([]fieldmapping.SecretRefSource, error) {
	mapping := updateScopedSecretRefMapping(r)
	if len(mapping) == 0 {
		return nil, nil
	}
	return fieldmapping.CollectSecretRefSources(mapping, mg)
}

// resolverDigest computes the digest over a set of already-fingerprinted sources.
//
// The input strings are pre-sorted by CollectSecretRefSources and each is "<source>\x00<fingerprint>",
// so the digest is stable under reordering of the mapping and changes if any source is added,
// removed, repointed or refingerprinted.
func resolverDigest(keyID string, parts []string) string {
	h := sha256.New()
	for _, p := range parts {
		// Length-prefixed, so no combination of source and fingerprint can be re-split differently
		// and collide with another set (a "a\x00bc" / "ab\x00c" pair digests identically otherwise).
		fmt.Fprintf(h, "%d:%s\n", len(p), p)
	}
	// TAGGED WITH THE SCHEME AND THE KEY, so a recorded digest says both which scheme wrote it and which
	// key. See resolverDigestVersionPrefix and keyedDigestShape.
	return resolverDigestVersionPrefix + keyID + ":" + hex.EncodeToString(h.Sum(nil))
}

// DefaultDigestKeySecretEntry is the entry, inside the key Secret, that holds the HMAC key.
//
// A CONSTANT RATHER THAN A FLAG, unlike the Secret's name. The name has to be given because the provider
// chooses it per RestDefinition and the Role grants it by name; the entry inside a Secret this provider
// creates itself is not a consumer's choice, and a flag for it would be a parameter with exactly one
// correct value. The field on digestKeySource stays, so a test and the way-back script have one place to
// read it from rather than a literal each.
const DefaultDigestKeySecretEntry = "key"

// SetResolverDigestKeySource wires the location of the secretRef resolver digest's HMAC key.
//
// A SETTER RATHER THAN A CONSTRUCTOR PARAMETER, following SetCreateRefusalReportAfter and
// SetEventRecorder for the reason given there. The cost of a setter is that a caller which forgets it
// gets the feature silently off, so main.go's call is asserted by a test rather than assumed -- an
// uncalled setter is invisible to the build, to the unit tests and to a live cluster alike.
//
// An empty entry name defaults to DefaultDigestKeySecretEntry. An empty namespace or name does NOT
// default to anything: it leaves the digest disabled, which resolverDigestKey reports.
// SetResolverDigestKeyGrace sets how long the key may be unreadable before the resource is told.
// A non-positive value reports on the first failure.
func (h *handler) SetResolverDigestKeyGrace(d time.Duration) {
	h.digestKeyMu.Lock()
	defer h.digestKeyMu.Unlock()
	h.digestKeyGrace = d
}

// digestKeySecretName is the name the provider gave this controller, for the operator-facing message.
func (h *handler) digestKeySecretName() string {
	h.digestKeyMu.Lock()
	defer h.digestKeyMu.Unlock()
	return h.digestKeySrc.Name
}

// recordedDigestConditionReason returns the reason currently on TypeResolverDigestRecorded, or "".
func recordedDigestConditionReason(mg *unstructured.Unstructured) string {
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == customcondition.TypeResolverDigestRecorded {
			return c.Reason
		}
	}
	return ""
}

// noteDigestKeyFailure starts or continues the grace clock and reports whether the resource should now
// be told. False means the failure is still inside the grace window.
func (h *handler) noteDigestKeyFailure(now time.Time) bool {
	h.digestKeyMu.Lock()
	defer h.digestKeyMu.Unlock()
	if h.digestKeyFirstFailureAt.IsZero() {
		h.digestKeyFirstFailureAt = now
	}
	return now.Sub(h.digestKeyFirstFailureAt) >= h.digestKeyGrace
}

// noteDigestKeySuccess stops the grace clock. Idempotent, and called on every successful pass, so a
// single good read ends the window rather than merely pausing it.
func (h *handler) noteDigestKeySuccess() {
	h.digestKeyMu.Lock()
	defer h.digestKeyMu.Unlock()
	h.digestKeyFirstFailureAt = time.Time{}
}

func (h *handler) SetResolverDigestKeySource(namespace, name, entry string) {
	if entry == "" {
		entry = DefaultDigestKeySecretEntry
	}
	h.digestKeySrc = digestKeySource{Namespace: namespace, Name: name, Key: entry}
}

// resolverDigestKey returns the HMAC key, reading it at most once per process on success.
//
// CACHED ONLY ON SUCCESS, which is the whole of the caching policy and the part worth stating. The key
// Secret is created by the provider alongside this controller's Deployment, so a controller can start
// before the Secret exists; caching a failure would make that ordering window permanent for the life of
// the pod, and the detector would stay off until something restarted it. Caching a success is safe
// because the key is created once and never rotated -- rotating it would make every recorded digest
// incomparable, which is the mass-write case the version prefix exists to avoid.
//
// CHECKED AT START, THEN KEPT. This is the contract, and it was not stated until azuredevops-provider-kog
// read the cache and pointed out that three things written elsewhere did not fit it:
//
//   - After the first successful read, NO key error can occur again in this process. Losing the Secret
//     or the grant while the controller RUNS changes nothing: detection continues on the cached key, and
//     nothing is reported, because nothing is wrong for this process.
//   - So the key-unavailable condition can only ever appear in a process that has NEVER read the key,
//     and the grace window is in practice a window at startup.
//   - A key REPLACED with a new value takes effect only at the next restart, and then every resource
//     adopts once, through the different-key-id path.
//
// That is intended rather than tolerated: re-reading per reconcile would be one Secret read per resource
// per pass for a value that does not change, and a revoked grant stopping detection mid-life would be
// strictly worse than carrying on with a key this process already holds.
func (h *handler) resolverDigestKey(ctx context.Context) ([]byte, error) {
	h.digestKeyMu.Lock()
	defer h.digestKeyMu.Unlock()
	if len(h.digestKeyCached) > 0 {
		return h.digestKeyCached, nil
	}
	src := h.digestKeySrc
	if src.Name == "" || src.Namespace == "" || src.Key == "" {
		// NOT a silent fallback to the unkeyed scheme. Falling back would reinstate issue 1365 on every
		// resource whose key is missing, and it would do so invisibly: the digest would still be written,
		// still be 64 hex characters, and still look exactly like a working detector.
		return nil, fmt.Errorf("%w: no key source is configured (namespace=%q secret=%q key=%q); "+
			"the generated Deployment supplies all three", errDigestKeyUnavailable, src.Namespace, src.Name, src.Key)
	}
	sec, err := h.dynamicClient.Resource(secretGVR).Namespace(src.Namespace).
		Get(ctx, src.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: reading it from secret %s/%s: %w", errDigestKeyUnavailable, src.Namespace, src.Name, err)
	}
	// `data` reaches a dynamic client as base64 TEXT, because that is the wire form of a Secret. Decoding
	// it means the key is the bytes an operator sees with `-o jsonpath | base64 -d`, so anything that has
	// to recompute a digest outside this process arrives at the same answer.
	enc, found, derr := unstructured.NestedString(sec.Object, "data", src.Key)
	if derr != nil || !found || enc == "" {
		return nil, fmt.Errorf("%w: secret %s/%s carries no %q entry", errDigestKeyUnavailable, src.Namespace, src.Name, src.Key)
	}
	key, b64err := base64.StdEncoding.DecodeString(enc)
	if b64err != nil || len(key) == 0 {
		return nil, fmt.Errorf("%w: the %q entry of secret %s/%s is not usable", errDigestKeyUnavailable, src.Key, src.Namespace, src.Name)
	}
	h.digestKeyCached = key
	return h.digestKeyCached, nil
}

// fingerprintSource returns the per-source value fed into the digest.
//
// THIS IS THE ONE CHOICE-DEPENDENT FUNCTION in the feature, and it is isolated here deliberately.
//
// It returns a KEYED fingerprint of the referenced value: HMAC-SHA256 under a key held in a Secret the
// CR's own readers were not granted. It used to return the Secret's RESOURCE VERSION instead, and the
// comment that stood here claimed the cost of that was "one idempotent vendor write ... it cannot
// corrupt anything". THAT CLAIM IS FALSE AND WAS MEASURED FALSE (issue 1365): for a vendor whose update
// verb carries a credential, re-sending an unchanged value is not idempotent at the vendor -- it
// OVERWRITES a password the user had since chosen, with `Ready=True` throughout. A consumer reproduced
// it on two chart versions: intact at +61s, reset at +91s, and a five-minute control with no write to
// the Secret sent nothing. A label-only write to a Secret was enough to trigger it, because a label
// moves the resourceVersion and does not touch the value.
//
// WHY A KEY, rather than a bare digest of the value -- which is what issue 598 proposed and rejected,
// correctly. A bare value digest in a readable status field is a password-cracking oracle. Salting it
// with the resource's UID does not help, because the UID is readable by the same `get` that reads the
// digest. Measured, single-threaded: a 6-digit PIN falls out of a UID-salted SHA-256 value digest in
// 0.25 seconds, and eight lowercase letters in about ten seconds on one mid-range GPU. An HMAC key that
// the CR's readers cannot read removes the oracle while keeping the value as the thing fingerprinted,
// which is what makes "the value did not change" answerable at all.
//
// THE COST of keying: the key is one more object that must exist, and a controller that cannot read it
// computes nothing rather than falling back. That is deliberate -- see resolverDigestKey.
//
// THE KEY'S PRESENCE stays part of the fingerprint, below, for the reason it always was: a Secret that
// stops carrying the key is a change the vendor needs to hear about.
func (h *handler) fingerprintSource(ctx context.Context, src fieldmapping.SecretRefSource) (string, error) {
	sec, err := h.dynamicClient.Resource(secretGVR).Namespace(src.Namespace).
		Get(ctx, src.Name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading secret %s/%s for the resolver digest: %w", src.Namespace, src.Name, err)
	}
	// The KEY's presence is part of the fingerprint: a Secret that stops carrying the key is a change
	// the vendor needs to hear about, and reporting it as "unchanged" would hide it.
	data, _, derr := unstructured.NestedMap(sec.Object, "data")
	if derr != nil {
		return "", fmt.Errorf("reading data of secret %s/%s: %w", src.Namespace, src.Name, derr)
	}
	present := "absent"
	value := ""
	if raw, ok := data[src.Key]; ok {
		present = "present"
		// Fingerprinted as the base64 TEXT the apiserver returns, not as decoded bytes. base64 is
		// injective, so the two detect exactly the same set of changes, and keeping the text avoids a
		// decode error path on a value this controller otherwise never has to interpret. A non-string
		// `data` entry cannot occur through the apiserver; if one ever did, it would read as an empty
		// value, which the presence marker still distinguishes from an absent key.
		if str, isStr := raw.(string); isStr {
			value = str
		}
	}
	key, kerr := h.resolverDigestKey(ctx)
	if kerr != nil {
		return "", kerr
	}
	mac := hmac.New(sha256.New, key)
	// Length-prefixed for the same reason resolverDigest length-prefixes its parts: without it a value
	// ending in the separator and a shorter value plus a marker could produce the same input.
	fmt.Fprintf(mac, "%d:%s\n%d:%s\n", len(value), value, len(present), present)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// resolverDigestNow computes this instance's current digest.
//
// inScope is false when the resource has no update-scoped secretRef resolver at all, which is the
// common case: the caller must then do nothing, not compare against an empty digest.
func (h *handler) resolverDigestNow(ctx context.Context, r *getter.Resource, mg *unstructured.Unstructured) (digest string, inScope bool, err error) {
	sources, err := resolverDigestSources(r, mg)
	if err != nil {
		return "", true, err
	}
	if len(sources) == 0 {
		return "", false, nil
	}
	parts := make([]string, 0, len(sources))
	for _, src := range sources {
		fp, ferr := h.fingerprintSource(ctx, src)
		if ferr != nil {
			return "", true, ferr
		}
		parts = append(parts, src.String()+"\x00"+fp)
	}
	// The key is already cached by the fingerprinting above, so this costs no further read -- AND THAT
	// SENTENCE IS ALSO A PROOF THAT THIS BRANCH CANNOT FAIL, which is how a mark placed here came to be
	// dead code. fingerprintSource reads the key for every source first, so a key failure has already
	// surfaced from the loop above; by the time control reaches here the key is cached and no error is
	// possible. The marking now happens inside resolverDigestKey, where the failure arises, so every
	// caller carries it -- including fingerprintSource, and including any caller added later.
	key, kerr := h.resolverDigestKey(ctx)
	if kerr != nil {
		return "", true, kerr
	}
	return resolverDigest(digestKeyID(key), parts), true, nil
}

// recordedResolverDigest reads the digest last recorded on the CR. An absent, null or non-string
// value reads as "" -- which the caller must treat as "never recorded", NOT as "differs from
// everything". See the bootstrap branch at the call site for why that distinction is what keeps a
// pruned field from becoming an update loop.
func recordedResolverDigest(mg *unstructured.Unstructured) string {
	v, found, err := unstructured.NestedString(mg.Object, "status", statusResolvedResolversDigest)
	if err != nil || !found {
		return ""
	}
	return v
}

// setResolverDigest sets the digest on the in-memory object. It does NOT write to the apiserver; the
// caller's existing status write carries it, which is also what makes the read-back free.
func setResolverDigest(mg *unstructured.Unstructured, digest string) error {
	return unstructured.SetNestedField(mg.Object, digest, "status", statusResolvedResolversDigest)
}

// resolverDigestWasStored reports whether a status write actually persisted the digest.
//
// THE READ-BACK, and it is the only thing that distinguishes "written" from "accepted and
// discarded". The generated status is a CLOSED schema: its properties are declared by
// oasgen-provider and there is no x-kubernetes-preserve-unknown-fields. A CRD generated before the
// field existed therefore PRUNES it -- the UpdateStatus call succeeds, returns no error, and the
// digest simply is not there. Two consumers hit that exact trap on other fields in one day, both
// exiting 0.
//
// `stored` must be the object the apiserver RETURNED from the write, not the one that was sent.
// tools.UpdateStatus returns the server's copy, so the caller already has it.
func resolverDigestWasStored(stored *unstructured.Unstructured, want string) bool {
	if stored == nil {
		return false
	}
	return recordedResolverDigest(stored) == want && want != ""
}

// resolverDigestVerdict is what Observe must do about the resolver digest on one pass.
//
// IT IS A SEPARATE, PURE FUNCTION BECAUSE THE INTERESTING CASE IS THE ONE THAT DOES NOTHING.
// Observe's branches are reachable only from the integration suite, which provisions a kind cluster
// and so does not run locally -- and the branch that matters most to most consumers is the one where
// a resource has no secretRef resolver at all and must therefore produce NO digest and NO condition.
// A consumer pointed out that if the bootstrap branch ran before that check, every resource that uses
// no secrets would grow a frightening false `DigestFieldAbsent`; by their census that is 38 of 38
// definitions today. The code was already correct. Nothing asserted it, so it was one edit away from
// not being.
type resolverDigestVerdict int

const (
	// digestNotApplicable: there is no update-scoped secretRef resolver on this resource, or no
	// digest could be computed. NOTHING may be written -- not the digest, and not the condition.
	// This is the common case: most kinds reference no Secret.
	digestNotApplicable resolverDigestVerdict = iota
	// digestUnchanged: the referenced Secrets are as they were when this resource was last written.
	digestUnchanged
	// digestRotated: a referenced Secret changed. Report drift and write NOTHING -- Update's success
	// path records the new digest, because only it knows the value reached the API.
	digestRotated
	// digestNeedsBootstrap: nothing is recorded yet. Adopt the current fingerprints, report no drift.
	digestNeedsBootstrap
	// digestAdoptedWithoutComparison: the recorded digest was written by the unkeyed scheme, so it
	// cannot be compared with a keyed one. Adopt the current fingerprints, report NO drift, and say so
	// in a condition.
	//
	// WHY NOT ROTATED, which is the reading that looks more careful. "Rotated" means "push the current
	// value", and at an upgrade every resource in the install is in this state at once -- so it would
	// mean one vendor write per CR, each re-sending a value nobody changed. That write is the defect
	// this feature exists to stop, and performing it on the whole install as the fix's own first act
	// would be the fix reinstating the bug at maximum blast radius.
	//
	// WHY NOT SILENTLY, which is what a bare bootstrap would do. Adoption without comparison means
	// exactly one rotation can be missed: one performed while the old controller was running and never
	// pushed. That is a real gap, it is unknowable from here, and the only honest thing is to record
	// that it was adopted rather than compared -- which is what the condition is for.
	digestAdoptedWithoutComparison
)

func (v resolverDigestVerdict) String() string {
	switch v {
	case digestNotApplicable:
		return "NotApplicable"
	case digestUnchanged:
		return "Unchanged"
	case digestRotated:
		return "Rotated"
	case digestNeedsBootstrap:
		return "NeedsBootstrap"
	case digestAdoptedWithoutComparison:
		return "AdoptedWithoutComparison"
	}
	return "unknown"
}

// resolverDigestDecision maps (in scope, recorded, computed) to the one action Observe takes.
//
// TWO GUARDS, AND BOTH ARE THE DIFFERENCE BETWEEN A NO-OP AND AN UNBOUNDED WRITE LOOP.
//
// `!inScope` short-circuits before anything else, so a resource with no secretRef resolver is
// untouched -- see the type's comment for why that case is the one worth asserting.
//
// An EMPTY `computed` is also not applicable, even when inScope says otherwise. If it were compared,
// a resource with a recorded digest and an empty computed one would read as rotated on every pass:
// drift, update, drift, update, forever, pushing nothing. `resolverDigestNow` should never return
// that pair, which is exactly why it is guarded here rather than assumed -- an invariant worth one
// branch is worth it most when something else is responsible for maintaining it.
//
// `recorded == ""` is a BOOTSTRAP, not a difference. That is what makes a pruned field degrade to
// today's behaviour instead of to an update every poll on every consumer with an older CRD.
func resolverDigestDecision(inScope bool, recorded, computed string) resolverDigestVerdict {
	if !inScope || computed == "" {
		return digestNotApplicable
	}
	switch {
	case recorded == computed:
		return digestUnchanged
	case recorded == "":
		return digestNeedsBootstrap
	case isLegacyUnkeyedDigest(recorded):
		// A digest from the scheme this one replaces. `computed` always carries the version prefix, so
		// it can never equal a bare 64-hex value and this branch is never reachable for an equal pair.
		return digestAdoptedWithoutComparison
	case keyedDigestUnderAnotherKey(recorded, computed):
		// THIS SCHEME, ANOTHER KEY: the key was lost and recreated, or restored away. The values cannot
		// be compared under a key that no longer exists, so they are adopted exactly as a pre-upgrade
		// digest is -- same verdict, same condition, same event, same log line. Calling it a rotation
		// would push every credential in the install at the next pod restart.
		return digestAdoptedWithoutComparison
	default:
		// EVERYTHING ELSE IS A ROTATION, and that is what keeps the operator's push working. A value
		// written into this field by hand to force an update -- a sentinel, a cleared-and-retyped
		// string, a `v2:` digest from another resource -- is not the shape the old scheme produced, so
		// it is not adopted. It differs from `computed`, so it pushes, which is what the operator asked
		// for. The one case this does not cover is a hand-written value that happens to be exactly 64
		// lowercase hex characters; that is adopted, and the condition says it was.
		return digestRotated
	}
}
