package backend

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"fiatjaf.com/nostr/nip46"
)

func TestBuildNostrConnectURI(t *testing.T) {
	secret := "00112233445566778899aabbccddeeff"
	relays := []string{"wss://relay.nsec.app", "wss://relay.damus.io"}
	pk := "3bf0c63fcb93463407af97a5e5ee64fa883d107ef9e558472c4eb9aaaefa459d"

	uri := buildNostrConnectURI(pk, secret, relays)
	again := buildNostrConnectURI(pk, secret, relays)
	if uri != again {
		t.Fatalf("URI construction is not deterministic:\n%s\n%s", uri, again)
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatalf("URI does not parse: %v", err)
	}
	if u.Scheme != "nostrconnect" || u.Host != pk {
		t.Fatalf("wrong scheme/host: %s", u.Redacted())
	}
	q := u.Query()
	if got := q["relay"]; len(got) != 2 || got[0] != relays[0] || got[1] != relays[1] {
		t.Fatalf("relay params lost or reordered: %v", got)
	}
	if q.Get("secret") != secret {
		t.Fatalf("secret param wrong: %q", q.Get("secret"))
	}
	if q.Get("name") != "Verdana" {
		t.Fatalf("name param wrong: %q", q.Get("name"))
	}
	if _, hasPerms := q["perms"]; hasPerms {
		t.Fatalf("perms must be omitted so the signer prompts natively")
	}
}

func TestNormalizeNostrConnectRelays(t *testing.T) {
	def, err := normalizeNostrConnectRelays(nil)
	if err != nil {
		t.Fatalf("empty relays must fall back to defaults: %v", err)
	}
	if len(def) != len(defaultNostrConnectRelays) {
		t.Fatalf("default fallback wrong: %v", def)
	}
	for i, r := range defaultNostrConnectRelays {
		if def[i] != r {
			t.Fatalf("default[%d] = %s, want %s", i, def[i], r)
		}
	}

	got, err := normalizeNostrConnectRelays([]string{
		"ws://insecure.example", "http://nope.example", "garbage", "wss://good.example",
	})
	if err != nil {
		t.Fatalf("mixed list rejected outright: %v", err)
	}
	if len(got) != 1 || got[0] != "wss://good.example" {
		t.Fatalf("wss-only filter wrong: %v", got)
	}

	if _, err := normalizeNostrConnectRelays([]string{"ws://only.insecure"}); err == nil {
		t.Fatal("a list with only non-wss relays must fail")
	}
}

func TestStartNostrConnectSSRFRefusal(t *testing.T) {
	// all loopback / link-local / metadata targets: refused by policy without
	// any network, and the launcher must fail closed.
	StartNostrConnect([]string{
		"wss://127.0.0.1:8080",
		"wss://169.254.169.254",
		"wss://localhost:9000",
	})
	if ncSession != nil {
		t.Fatal("an SSRF-refused attempt must not leave a session behind")
	}
	snap := Snapshot()
	if snap.NostrConnectURI != "" {
		t.Fatalf("SSRF-refused attempt published a URI: %q", snap.NostrConnectURI)
	}
	if snap.LoginErr == "" {
		t.Fatal("SSRF refusal must surface on LoginErr")
	}
}

func signNostrConnectResponse(t *testing.T, signerSk nostr.SecretKey, clientPk nostr.PubKey, result string, createdAt nostr.Timestamp) nostr.Event {
	t.Helper()
	resp := nip46.Response{ID: "resp-1", Result: result}
	ck, err := nip44.GenerateConversationKey(clientPk, signerSk)
	if err != nil {
		t.Fatalf("conversation key: %v", err)
	}
	content, err := nip44.Encrypt(resp.String(), ck)
	if err != nil {
		t.Fatalf("nip44 encrypt: %v", err)
	}
	evt := nostr.Event{
		PubKey:    nostr.GetPublicKey(signerSk),
		CreatedAt: createdAt,
		Kind:      nostr.KindNostrConnect,
		Tags:      nostr.Tags{nostr.Tag{"p", clientPk.Hex()}},
		Content:   content,
	}
	if err := evt.Sign(signerSk); err != nil {
		t.Fatalf("sign: %v", err)
	}
	return evt
}

func TestValidateNostrConnectResponse(t *testing.T) {
	clientSk := nostr.Generate()
	clientPk := nostr.GetPublicKey(clientSk)
	signerSk := nostr.Generate()
	secret := "a1b2c3d4e5f6a7b8a1b2c3d4e5f6a7b8"
	minCreated := nostr.Timestamp(time.Now().Add(-time.Minute).Unix())

	valid := signNostrConnectResponse(t, signerSk, clientPk, secret, nostr.Now())
	signerPk, err := validateNostrConnectResponse(valid, clientSk, secret, minCreated)
	if err != nil {
		t.Fatalf("a valid response must be accepted: %v", err)
	}
	if want := nostr.GetPublicKey(signerSk); signerPk != want {
		t.Fatalf("signer pubkey mismatch: got %s want %s", signerPk.Hex(), want.Hex())
	}

	wrong := signNostrConnectResponse(t, signerSk, clientPk, "99999999999999999999999999999999", nostr.Now())
	if _, err := validateNostrConnectResponse(wrong, clientSk, secret, minCreated); err == nil {
		t.Fatal("a wrong secret must be rejected")
	}

	empty := signNostrConnectResponse(t, signerSk, clientPk, "", nostr.Now())
	if _, err := validateNostrConnectResponse(empty, clientSk, secret, minCreated); err == nil {
		t.Fatal("an empty result must be rejected")
	}

	stale := signNostrConnectResponse(t, signerSk, clientPk, secret, minCreated-10)
	if _, err := validateNostrConnectResponse(stale, clientSk, secret, minCreated); err == nil {
		t.Fatal("a stale response must be rejected")
	}

	tampered := signNostrConnectResponse(t, signerSk, clientPk, secret, nostr.Now())
	for i := 0; i < len(tampered.Sig); i++ {
		if tampered.Sig[i] != 0xaa {
			tampered.Sig[i] = 0xaa
			break
		}
	}
	if _, err := validateNostrConnectResponse(tampered, clientSk, secret, minCreated); err == nil {
		t.Fatal("a tampered signature must be rejected")
	}
}

func TestNostrConnectSessionLifecycle(t *testing.T) {
	// hermetic lifecycle: stub the SSRF filter (the wss-only policy runs in
	// normalizeNostrConnectRelays) so no DNS or relay dial happens, and run
	// on a real system like the other backend tests so the handshake
	// goroutine has a pool to sit on (its dead relay stays undialed/until
	// the test cancels it).
	closeSys, err := initSystem(t.TempDir())
	if err != nil {
		t.Fatalf("initSystem: %v", err)
	}
	t.Cleanup(func() { closeSys(); sys = nil })
	origFilter := nostrConnectFilter
	nostrConnectFilter = func(ctx context.Context, urls []string) []string { return urls }
	t.Cleanup(func() {
		// wait for the last handshake goroutine to observe cancellation
		// before unstubbing the filter (it reads package state in flight)
		ncWG.Wait()
		nostrConnectFilter = origFilter
	})

	StartNostrConnect([]string{"wss://relay.invalid.example"})
	snap := Snapshot()
	if !strings.HasPrefix(snap.NostrConnectURI, "nostrconnect://") {
		t.Fatalf("active session must publish the URI, got %q", snap.NostrConnectURI)
	}
	if snap.NostrConnectExpiry <= time.Now().Unix() {
		t.Fatalf("expiry must be in the future: %d", snap.NostrConnectExpiry)
	}
	ncMu.Lock()
	att := ncSession.attempt
	ncMu.Unlock()

	// superseding attempt: the old attempt id must stop working
	StartNostrConnect([]string{"wss://relay.invalid.example"})
	ncMu.Lock()
	newAtt := ncSession.attempt
	sessSk := ncSession.sk
	sessPk := ncSession.pk
	sessSecret := ncSession.secret
	ncMu.Unlock()
	if newAtt == att {
		t.Fatal("a superseding start must bump the attempt id")
	}
	if markNostrConnectResponse(att, nostr.GetPublicKey(nostr.Generate())) {
		t.Fatal("a superseded attempt must not accept late responses")
	}

	// accept the live attempt with a real signed response: the single-use
	// secret must be wiped and the signer recorded
	signerSk := nostr.Generate()
	valid := signNostrConnectResponse(t, signerSk, sessPk, sessSecret, nostr.Now())
	minCreated := nostr.Timestamp(time.Now().Add(-time.Minute).Unix())
	validatedSigner, err := validateNostrConnectResponse(valid, sessSk, sessSecret, minCreated)
	if err != nil {
		t.Fatalf("a valid live response must validate: %v", err)
	}
	if !markNostrConnectResponse(newAtt, validatedSigner) {
		t.Fatal("a valid live response must be accepted")
	}
	ncMu.Lock()
	wiped := ncSession.secret == ""
	recorded := ncSession.signerPk == nostr.GetPublicKey(signerSk)
	skStillLive := ncSession.sk == sessSk // sk stays for the session's RPCs
	ncMu.Unlock()
	if !wiped {
		t.Fatal("the handshake secret must be wiped once a response is accepted")
	}
	if !recorded {
		t.Fatal("the validated signer pubkey must be recorded")
	}
	if !skStillLive {
		t.Fatal("the ephemeral client key must stay in memory for the session's RPCs")
	}

	// cancel: everything must be gone, and late redemptions must fail
	CancelNostrConnect()
	if snap := Snapshot(); snap.NostrConnectURI != "" || snap.NostrConnectExpiry != 0 {
		t.Fatal("cancel must clear the panel state")
	}
	ncMu.Lock()
	gone := ncSession == nil && ncCancel == nil
	ncMu.Unlock()
	if !gone {
		t.Fatal("cancel must wipe the session")
	}
	CancelNostrConnect() // no-op, must not panic

	// logout-path wipe: a fresh session torn down the way Logout does
	StartNostrConnect([]string{"wss://relay.invalid.example"})
	cancelNostrConnectForLogin()
	ncMu.Lock()
	gone = ncSession == nil && ncCancel == nil
	ncMu.Unlock()
	if !gone {
		t.Fatal("the logout hook must wipe an active nostrconnect session")
	}
	if Snapshot().NostrConnectURI != "" {
		t.Fatal("the logout hook must clear the panel state")
	}
}

func TestNostrConnectPersistedSession(t *testing.T) {
	closeSys, err := initSystem(t.TempDir())
	if err != nil {
		t.Fatalf("initSystem: %v", err)
	}
	t.Cleanup(func() { closeSys(); sys = nil })
	origResume := nostrConnectResumeTimeout
	nostrConnectResumeTimeout = 2 * time.Second
	defer func() { nostrConnectResumeTimeout = origResume }()

	// store + the login-hook drop semantics
	stateMu.Lock()
	state.NCClientKey = nostr.Generate()
	state.NCSignerKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	state.NCRelays = []string{"wss://relay.invalid.example"}
	stateMu.Unlock()
	if !storedNostrConnect() {
		t.Fatal("a stored session must be visible to the resume check")
	}
	cancelNostrConnectForLogin()
	if storedNostrConnect() {
		t.Fatal("the login hook must drop a persisted nostrconnect session")
	}

	// resume with a dead signer: the attempt must time out, drop the
	// persisted session and surface a clear error — starting from
	// PhaseLoading like Start() does, so the real PhaseLoading → PhaseLogin
	// transition is what gets tested
	setPhase(PhaseLoading)
	stateMu.Lock()
	state.NCClientKey = nostr.Generate()
	state.NCSignerKey = nostr.GetPublicKey(nostr.Generate()).Hex()
	state.NCRelays = []string{"wss://relay.invalid.example"}
	stateMu.Unlock()
	resumeNostrConnect()
	if storedNostrConnect() {
		t.Fatal("a dead signer's session must be dropped after resume fails")
	}
	stateMu.Lock()
	cleared := state.NCClientKey == (nostr.SecretKey{})
	stateMu.Unlock()
	if !cleared {
		t.Fatal("persisted key material must be wiped after a failed resume")
	}
	if Snapshot().LoginErr == "" {
		t.Fatal("a failed resume must tell the user to log in again")
	}
	if Snapshot().Phase != PhaseLogin {
		t.Fatalf("a failed resume must land back on the login screen, got phase %q", Snapshot().Phase)
	}
}
