package gh

import (
	"fmt"
	"strings"
	"testing"
)

func TestFailureExcerpt(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&b, "build %d\n", i)
	}
	b.WriteString("##[error]Process completed with exit code 1.\n")
	b.WriteString("Post job cleanup.\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "cleanup %d\n", i)
	}
	got := FailureExcerpt(b.String(), 20)
	if !strings.Contains(got, "##[error]") || !strings.Contains(got, "build 99") {
		t.Errorf("error context missing:\n%s", got)
	}
	if strings.Contains(got, "cleanup 50") {
		t.Errorf("cleanup noise included:\n%s", got)
	}
	noErr := FailureExcerpt("a\nb\nPost job cleanup.\nc\n", 5)
	if strings.Contains(noErr, "\nc") || !strings.Contains(noErr, "b") {
		t.Errorf("no-marker case: %q", noErr)
	}
}
