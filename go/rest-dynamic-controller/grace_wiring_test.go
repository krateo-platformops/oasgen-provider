package main

import (
	"os"
	"strings"
	"testing"
)

// The call site is the feature: a window computed and never passed is invisible to every other check.
// The option must be passed UNCONDITIONALLY, so an absent `after` reaches Build as zero (the runtime's own
// default) rather than the option being skipped or replaced by a literal.
func TestMainPassesTheRecoveryGracePeriodToTheBuilder(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	const call = "builder.WithExternalCreateRecoveryGracePeriod(createRecoveryGrace)"
	if strings.Count(text, call) != 1 {
		t.Fatalf("main.go must pass the value read from the RestDefinition exactly once via %s", call)
	}
	if !strings.Contains(text, "getter.RecoveryGracePeriod(ctx, swg, gvr)") {
		t.Fatal("the window must come from the RestDefinition via getter.RecoveryGracePeriod")
	}
	if strings.Contains(text, "WithExternalCreateRecoveryGracePeriod(2") || strings.Contains(text, "WithExternalCreateRecoveryGracePeriod(time.") {
		t.Fatal("a literal window is a guessed number")
	}
}
