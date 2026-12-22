package restResources

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// truncatedMarker is what errorBodySnippet appends when it cut the body at its cap.
const truncatedMarker = " [truncated]"

// conflictBodyShowsNotCreated reports whether the verb's declared conflictNotCreated matchers say a 409
// body means NOTHING WAS CREATED (issue 1013).
//
// THIS IS THE ONLY PLACE A 409 CAN BECOME "refused without creating", and it is opt-in per verb. See
// createRefusedWithoutCreating for why 409 is excluded by default: some vendors answer 409 BECAUSE the
// resource now exists, so classifying it from the status code alone would retry a create that already
// landed. The body can tell the two apart; the status code cannot.
//
// THE 409 GATE IS HERE, IN CODE, NOT IN THE SCHEMA. Any other status returns false before the body is
// looked at, so no declaration can widen this to a 5xx, where the vendor may have committed and lost the
// acknowledgement -- the case the recovery exists for.
//
// EXACTNESS IS THE SAFETY ARGUMENT. Each matcher is a property path and a list of exact strings. There
// is no prefix, substring or regex, so a value matches only what it names. The measured vendor answers
// 409 with FeedNotReleasedException (nothing created) and FeedNameAlreadyExistsException or
// EnvironmentExistsException (it EXISTS) under the same status and the same `typeKey`; a pattern that
// caught the first would catch the others.
//
// EVERY FAILURE TO READ IS "NO MATCH", the direction that costs one existence check instead of a
// duplicate. That covers a body that is not JSON, one that errorBodySnippet truncated (a cut document
// could not be trusted to carry the whole value), a path that does not resolve, and a value that is not
// a string. Each is logged at DEBUG so an author can tell "did not match" from "could not parse".
//
// The snippet has been whitespace-collapsed by errorBodySnippet (strings.Fields), which also collapses
// runs inside JSON string values. That is harmless for a code value such as a typeKey and is the reason
// this matcher is for identifiers, not prose.
func conflictBodyShowsNotCreated(matchers []getter.ConflictNotCreatedMatcher, code int, err error, log logging.Logger) bool {
	if code != http.StatusConflict || len(matchers) == 0 {
		return false
	}
	body, ok := decodeConflictBody(err, "conflictNotCreated", log)
	if !ok {
		return false
	}
	for _, m := range matchers {
		v, ok := stringAtPath(body, m.Path)
		if !ok {
			continue
		}
		for _, want := range m.Equals {
			if v == want {
				return true
			}
		}
	}
	log.Debug("conflictNotCreated is declared but no entry matched the 409 body; leaving it unclassified")
	return false
}

// decodeConflictBody reads the vendor's 409 body as ONE JSON document, for either form of declaration.
// Every failure to read is "no document" -- the direction that costs one existence check instead of a
// duplicate: no body, a body errorBodySnippet truncated (a cut document is not trusted to carry the
// whole value), and anything that is not exactly one JSON document. label names the declared field in
// the DEBUG line, so an author can tell "did not match" from "could not parse".
func decodeConflictBody(err error, label string, log logging.Logger) (interface{}, bool) {
	snippet := restclient.VendorBodySnippet(err)
	if snippet == "" {
		log.Debug(label + " is declared but the 409 carried no body; leaving it unclassified")
		return nil, false
	}
	if strings.HasSuffix(snippet, truncatedMarker) {
		log.Debug(label + " is declared but the 409 body was truncated; a cut document is not " +
			"trusted, leaving it unclassified")
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(snippet)))
	var body interface{}
	if derr := dec.Decode(&body); derr != nil || dec.More() {
		log.Debug(label + " is declared but the 409 body is not a single JSON document; " +
			"leaving it unclassified")
		return nil, false
	}
	return body, true
}

// conflictPredicateShowsNotCreated reports whether the verb's conflictNotCreatedBody predicate says a 409
// body means NOTHING WAS CREATED (issue 1317). It is the pattern-capable counterpart of the exact
// matchers above, for vendors whose 409 cannot be named by one exact string: a fault encoded as JSON
// inside a string property (reachable with `fromjson`), or a message that embeds an identifier
// (reachable with `test`/`startswith`).
//
// The same 409 gate and the same reading rules apply: any other status, and any body that is not one
// JSON document, is "no match" before the program runs. The predicate adds no vendor knowledge of its
// own; what it accepts is exactly what the author wrote.
//
// A PREDICATE THAT FAILS IS "NO MATCH", unlike notFoundBody, where a failure is a reconcile error. Here
// the alternative to classifying is the existence check the controller already performs, so a program
// that errors, or returns anything but true, leaves the 409 unclassified -- and says so at WARN, because
// unlike a non-match it means the declaration is broken.
func conflictPredicateShowsNotCreated(ctx context.Context, prog *getter.JQProgram, code int, err error, log logging.Logger) bool {
	if code != http.StatusConflict || prog == nil {
		return false
	}
	body, ok := decodeConflictBody(err, "conflictNotCreatedBody", log)
	if !ok {
		return false
	}
	matched, perr := evalBoolPredicate(ctx, prog, body, "conflictNotCreatedBody")
	if perr != nil {
		log.Warn("conflictNotCreatedBody could not be evaluated against the 409 body; leaving it unclassified",
			"error", perr.Error())
		return false
	}
	if !matched {
		log.Debug("conflictNotCreatedBody is declared and returned false for the 409 body; leaving it unclassified")
	}
	return matched
}

// stringAtPath walks a dotted property path (".a.b") through decoded JSON and returns the string found.
// Property names only: no indexes, wildcards or expressions, which is what the CRD pattern admits.
func stringAtPath(doc interface{}, path string) (string, bool) {
	if !strings.HasPrefix(path, ".") {
		return "", false
	}
	cur := doc
	for _, seg := range strings.Split(path[1:], ".") {
		obj, ok := cur.(map[string]interface{})
		if !ok || seg == "" {
			return "", false
		}
		if cur, ok = obj[seg]; !ok {
			return "", false
		}
	}
	s, ok := cur.(string)
	return s, ok
}

// verbConflictMatchers returns the ConflictNotCreated matchers declared on the verb matching action.
func verbConflictMatchers(verbs []getter.VerbsDescription, action string) []getter.ConflictNotCreatedMatcher {
	for _, v := range verbs {
		if strings.EqualFold(v.Action, action) {
			return v.ConflictNotCreated
		}
	}
	return nil
}

// verbConflictPredicate returns the ConflictNotCreatedBody predicate declared on the verb matching action.
func verbConflictPredicate(verbs []getter.VerbsDescription, action string) *getter.JQProgram {
	for _, v := range verbs {
		if strings.EqualFold(v.Action, action) {
			return v.ConflictNotCreatedBody
		}
	}
	return nil
}

// createNotCommitted decides whether a failed create or dispatch is definitely-not-committed: the status
// is one the vendor answers having rejected the request, or it is a 409 the verb's own declaration --
// exact matchers or a body predicate, either is enough -- narrows to "nothing was created". Both create
// paths call this, so they cannot disagree about it.
//
// An UNCLASSIFIED 409 is the one place an author can act, so it says where. The vendor body is already
// logged on the preceding line (logVendorBody), which is where the operator reads the value to list. The
// text here is ours alone and never echoes the vendor's.
func createNotCommitted(ctx context.Context, verbs []getter.VerbsDescription, action string, code int, err error, mg *unstructured.Unstructured, log logging.Logger) bool {
	if createRefusedWithoutCreating(code) {
		return true
	}
	if code != http.StatusConflict {
		return false
	}
	if conflictBodyShowsNotCreated(verbConflictMatchers(verbs, action), code, err, log) {
		return true
	}
	if conflictPredicateShowsNotCreated(ctx, verbConflictPredicate(verbs, action), code, err, log) {
		return true
	}
	log.Info("The create was answered 409 and is left unclassified, so it is confirmed with an existence "+
		"check. If the vendor documents a body value that means nothing was created, declare it on this "+
		"verb's conflictNotCreated (exact values) or conflictNotCreatedBody (a jq predicate); see docs/api.md",
		"kind", mg.GetKind(), "name", mg.GetName(), "verb", action)
	return false
}
