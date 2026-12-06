package main

import "testing"

// F-15: the native transport under __bridge_rpc is host-wide — every frame
// and every document in the window can postMessage it. rpcBound must refuse
// anything that does not carry the per-window capability secret.
func TestRpcBoundRejectsMissingToken(t *testing.T) {
	rpcSecret = "testsecret"
	navViolated.Store(false)
	got := rpcBound("", "nostrdb.query", `{"filters":{"kinds":[0,3,4]}}`)
	if got == "" || !containsBridgeError(got, "unauthorized") {
		t.Fatalf("empty token accepted: %q", got)
	}
}

func TestRpcBoundRejectsWrongToken(t *testing.T) {
	rpcSecret = "testsecret"
	navViolated.Store(false)
	got := rpcBound("00000000000000000000000000000000", "nostrdb.query", `{"filters":{"kinds":[0,3,4]}}`)
	if got == "" || !containsBridgeError(got, "unauthorized") {
		t.Fatalf("wrong token accepted: %q", got)
	}
}

func TestRpcBoundRefusesAfterOriginViolation(t *testing.T) {
	navViolated.Store(false)
	defer func() {
		navViolated.Store(false)
		rpcSecret = ""
	}()
	rpcSecret = "testsecret"
	navViolation() // no live launcher pipe in tests: the report is a no-op
	if !navViolated.Load() {
		t.Fatal("navViolation did not latch navViolated")
	}
	if got := rpcBound("testsecret", "nostrdb.query", "{}"); !containsBridgeError(got, "origin") {
		t.Fatalf("post-violation RPC accepted: %q", got)
	}
}

func containsBridgeError(resp, want string) bool {
	return len(resp) > 0 && (contains(resp, want))
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
