package main

import (
	"strings"
	"testing"
)

func TestStorageSequenceCommandRequiresExplicitRecovery(t *testing.T) {
	for _, args := range [][]string{nil, {"-org", "org-a"}, {"-past", "5"}, {"-org", "org-a", "-past", "-1"}, {"-org", "org-a", "-past", "9223372036854775807"}, {"-org", "org-a", "-past", "1", "extra"},
		{"-all", "-org", "org-a"}, {"-all", "-past", "5"}, {"-all", "-org", "org-a", "-past", "5"}, {"-all", "extra"}, {"-all=false"}} {
		if err := runAdvanceStorageSequence(args); err == nil || !strings.HasPrefix(err.Error(), "usage: ") {
			t.Fatalf("accepted invalid operator recovery: %v", args)
		}
	}
}
