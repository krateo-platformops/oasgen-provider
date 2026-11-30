package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The call site is the feature, and the DEFAULT is the other half of it: the bound must reach the builder
// unconditionally, and an unset flag must be ZERO (the runtime applies its own 15m), never a copied number.
func TestMainPassesTheCreateOutcomeBoundToTheBuilder(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)

	const call = "builder.WithCreateOutcomeUnresolvedAfter(*createOutcomeUnresolvedAfter)"
	if strings.Count(text, call) != 1 {
		t.Fatalf("main.go must pass the parsed flag to the builder exactly once via %s", call)
	}
	// Unconditional: the call must sit in the opts literal, not under an if.
	idx := strings.Index(text, call)
	line := text[strings.LastIndex(text[:idx], "\n")+1 : idx]
	if strings.TrimSpace(line) != "" {
		t.Fatalf("the call must start its own line in the options literal (unconditional), got prefix %q", line)
	}

	decl := regexp.MustCompile(`createOutcomeUnresolvedAfter := flag\.Duration\("create-outcome-unresolved-after",\s*env\.Duration\("REST_CONTROLLER_CREATE_OUTCOME_UNRESOLVED_AFTER", ([^)]*)\)`).FindStringSubmatch(text)
	if decl == nil {
		t.Fatal("the flag must be create-outcome-unresolved-after, read by env.Duration from REST_CONTROLLER_CREATE_OUTCOME_UNRESOLVED_AFTER")
	}
	if strings.TrimSpace(decl[1]) != "0" {
		t.Fatalf("unset must be passed as zero so the runtime applies its own default, got default %q", decl[1])
	}
	if strings.Contains(text, "WithCreateOutcomeUnresolvedAfter(15") || strings.Contains(text, "WithCreateOutcomeUnresolvedAfter(time.") {
		t.Fatal("a literal bound is a copied number")
	}
	if !strings.Contains(text, `WithValues("createOutcomeUnresolvedAfter", *createOutcomeUnresolvedAfter)`) {
		t.Fatal(`the "Starting." line must carry the bound`)
	}
}
