package config

import (
	"os"
	"strings"
	"testing"
)

// The docs say the hosted gate is closed exactly while sealedModeComplete is false: a client
// capability is never claimed before the gate opens, and the claim is dropped when it does.
func TestDocsStateTheHostedGateWhileItIsClosed(t *testing.T) {
	for _, f := range []string{"../../docs/CLIENTS.md", "../../docs/CLAIMS-REGISTER.md"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		doc := strings.ToLower(string(b))
		closed := strings.Contains(doc, "hosted gate is closed")
		if closed == sealedModeComplete {
			t.Errorf("%s says the hosted gate is closed: %t, but sealedModeComplete is %t", f, closed, sealedModeComplete)
		}
		if !sealedModeComplete && !strings.Contains(doc, "in progress") {
			t.Errorf("%s does not say the hosted web client is in progress", f)
		}
	}
}
