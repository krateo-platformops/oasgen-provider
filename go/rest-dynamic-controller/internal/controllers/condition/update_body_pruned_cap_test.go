//go:build unit

package condition

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func elementPaths(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("spec.tags[%d].color", i)
	}
	return out
}

// listedPaths returns what the message names between the colon and the first full stop of the remedy.
func listedPaths(t *testing.T, msg string) []string {
	t.Helper()
	const marker = "does not list them: "
	i := strings.Index(msg, marker)
	if i < 0 {
		t.Fatalf("no list marker in %q", msg)
	}
	rest := msg[i+len(marker):]
	if j := strings.Index(rest, ". They were not sent"); j >= 0 {
		rest = rest[:j]
	}
	return strings.Split(rest, ", ")
}

var moreRE = regexp.MustCompile(`\+(\d+) more`)

// Issue 1160, the cap triggers. The literals 20 and 7 are deliberate: they are the DECIDED cap, so a
// mutant that changes the constant fails here rather than agreeing with itself.
func TestUpdateBodyPrunedCapTriggersAtTwentyAndCountsTheRest(t *testing.T) {
	msg := UpdateBodyPruned(elementPaths(27), nil, 100).Message
	if !strings.HasPrefix(msg, "27 of 100 request-body paths were pruned") {
		t.Fatalf("the true total must lead the message: %s", msg)
	}
	got := listedPaths(t, msg)
	paths := 0
	for _, p := range got {
		if strings.HasPrefix(p, "spec.tags[") {
			paths++
		}
	}
	if paths != 20 {
		t.Fatalf("listed %d element paths, want exactly 20: %s", paths, msg)
	}
	m := moreRE.FindStringSubmatch(msg)
	if m == nil {
		t.Fatalf("no `+N more` suffix: %s", msg)
	}
	if n, _ := strconv.Atoi(m[1]); n != 7 {
		t.Fatalf("+%d more, want +7 (27 - 20): %s", n, msg)
	}
	if !strings.Contains(msg, "spec.tags[19].color, +7 more") || strings.Contains(msg, "spec.tags[20].color") {
		t.Fatalf("the list must end at element 19: %s", msg)
	}
}

func TestUpdateBodyPrunedBelowTheCapListsEverythingWithNoSuffix(t *testing.T) {
	msg := UpdateBodyPruned(elementPaths(19), nil, 100).Message
	if strings.Contains(msg, "more") {
		t.Fatalf("19 paths must carry no `+N more` suffix: %s", msg)
	}
	if !strings.Contains(msg, "spec.tags[18].color") {
		t.Fatalf("every path must be listed: %s", msg)
	}
}

func TestUpdateBodyPrunedExactlyAtTheCapListsAllTwentyWithNoSuffix(t *testing.T) {
	msg := UpdateBodyPruned(elementPaths(20), nil, 100).Message
	if strings.Contains(msg, "more") {
		t.Fatalf("exactly 20 paths must carry no suffix: %s", msg)
	}
	if !strings.Contains(msg, "spec.tags[19].color") || !strings.HasPrefix(msg, "20 of 100") {
		t.Fatalf("all 20 must be listed under a total of 20: %s", msg)
	}
}

// The stated count is the number PRUNED, not the number LISTED, and listed + more adds back up to it.
func TestUpdateBodyPrunedTotalIsTheRealNumberNotTheListedNumber(t *testing.T) {
	const total = 1234
	msg := UpdateBodyPruned(elementPaths(total), nil, 5000).Message
	if !strings.HasPrefix(msg, "1234 of 5000 ") {
		t.Fatalf("stated total must be 1234: %s", msg[:80])
	}
	m := moreRE.FindStringSubmatch(msg)
	if m == nil {
		t.Fatalf("no suffix")
	}
	more, _ := strconv.Atoi(m[1])
	if more != total-20 {
		t.Fatalf("+%d more, want +%d", more, total-20)
	}
	if strings.Count(msg, "spec.tags[") != 20 {
		t.Fatalf("listed %d, want 20", strings.Count(msg, "spec.tags["))
	}
}
