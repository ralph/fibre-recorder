package auth

import "testing"

// The format, as an app implements it from the API description: worked out
// with Python's hmac, not with this code.
func TestProofKnownAnswer(t *testing.T) {
	got := ProofFor("frd_ada", "srv-1", "dev-1", "192.168.1.20:8080", "BwcHBwcHBwcHBwcHBwcHBw")
	if want := "W1cFX1IDDQRLJ7YEE6Qk2p7PDXbtFpTTbtAntnerVeM"; got != want {
		t.Errorf("proof %s, want %s", got, want)
	}
}
