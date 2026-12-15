package auth

import "testing"

// The format, as an app implements it from the API description: worked out
// with Python's hmac, not with this code.
func TestProofKnownAnswer(t *testing.T) {
	for revoked, want := range map[bool]string{
		false: "9f8BnUFzOjegj53bdfhfsXBT6ey1LiYK618Db0UWHEo",
		true:  "5aV9YOLOSS_e8-TD4eHq3s57QquSv-Aox-bZV7qZKts",
	} {
		if got := ProofFor("frd_ada", "srv-1", "dev-1", "192.168.1.20:8080", "BwcHBwcHBwcHBwcHBwcHBw", revoked); got != want {
			t.Errorf("revoked %v: proof %s, want %s", revoked, got, want)
		}
	}
}
