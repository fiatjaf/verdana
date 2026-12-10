package backend

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip44"
	"fiatjaf.com/nostr/nip46"
)

// nostrConnectTimeout bounds one QR login attempt: after it the QR is dead
// and a new one must be generated.
const nostrConnectTimeout = 120 * time.Second

// defaultNostrConnectRelays are the connect relays used when the caller does
// not name any: public wss relays a phone signer also reads.
var defaultNostrConnectRelays = []string{"wss://relay.nsec.app", "wss://relay.damus.io"}

// nostrConnectFilter is the SSRF filter applied to the connect relays. It is
// a package variable so tests can run the session lifecycle hermetically.
var nostrConnectFilter = filterAllowedRelayURLs

// nostrConnectSession is one in-memory QR login attempt. Nothing in it is
// ever persisted: the handshake secret is single-use (wiped the moment the
// signer's response is accepted), and the ephemeral client key lives only as
// long as the session — required in memory for the NIP-46 RPCs — wiped on
// cancel, timeout, error and logout.
type nostrConnectSession struct {
	attempt  uint64
	sk       nostr.SecretKey
	pk       nostr.PubKey
	secret   string
	uri      string
	relays   []string
	signerPk nostr.PubKey
	expiry   int64
}

var (
	ncMu      sync.Mutex
	ncAttempt uint64
	ncCancel  context.CancelFunc
	ncSession *nostrConnectSession

	// ncWG tracks the live handshake listener goroutine so tests (and any
	// future teardown path) can wait for it to observe cancellation.
	ncWG sync.WaitGroup
)

// StartNostrConnect begins a QR login: generate the ephemeral client key and
// handshake secret, build the nostrconnect:// URI, put it on the launcher
// state for the UI to render as a QR, and listen (for nostrConnectTimeout)
// for the signer's encrypted response on the given relays. Non-blocking:
// failures land on the login state as LoginErr. Supersedes any prior attempt.
func StartNostrConnect(relays []string) {
	wssOnly, err := normalizeNostrConnectRelays(relays)
	if err != nil {
		setLoginErr(err.Error())
		return
	}
	vctx, vcancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer vcancel()
	// the scheme was pinned to wss above; this drops loopback, link-local /
	// cloud-metadata and other forbidden hosts: a caller-supplied relay must
	// not aim the launcher inwards.
	valid := nostrConnectFilter(vctx, wssOnly)
	if len(valid) == 0 {
		setLoginErr("no usable nostrconnect relays")
		return
	}

	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		setLoginErr("could not generate the login secret")
		return
	}
	secret := hex.EncodeToString(raw)
	uri := buildNostrConnectURI(pk.Hex(), secret, valid)
	expiry := time.Now().Add(nostrConnectTimeout)

	ncMu.Lock()
	ncAttempt++
	att := ncAttempt
	prev := ncCancel
	old := ncSession
	// the listen phase shares one 120 s deadline; a dead relay must not
	// out-stall the others (each relay stream is independent, see
	// ncRelayListen)
	htctx, htCancel := context.WithTimeout(context.Background(), nostrConnectTimeout)
	ncCancel = htCancel
	ncSession = &nostrConnectSession{
		attempt: att,
		sk:      sk,
		pk:      pk,
		secret:  secret,
		uri:     uri,
		relays:  valid,
		expiry:  expiry.Unix(),
	}
	ncMu.Unlock()
	if old != nil {
		old.secret = ""
		old.sk = nostr.SecretKey{}
	}
	if prev != nil {
		prev()
	}
	setNostrConnectPanel(uri, expiry.Unix())
	log.Info().Uint64("attempt", att).Msg("nostrconnect qr login started")

	// non-blocking: StartNostrConnect returns immediately; the handshake
	// (and its expiry reporting) runs in the background
	ncWG.Add(1)
	go func() {
		defer ncWG.Done()
		nostrConnectHandshake(htctx, att, sk, pk, secret, valid, time.Now())
	}()
}

// CancelNostrConnect cancels an active QR login from the UI's Cancel button:
// the session (secret and ephemeral key included) is wiped and the panel
// cleared. A no-op when no attempt is active.
func CancelNostrConnect() { cancelNostrConnect("canceled") }

// cancelNostrConnect tears down the active attempt (if any): wipe, close the
// listener, clear the panel. Login() and Logout() call it so another login
// path or a logout can never leave a live QR session behind.
func cancelNostrConnect(reason string) {
	ncMu.Lock()
	if ncSession == nil && ncCancel == nil {
		ncMu.Unlock()
		return
	}
	att := ncAttempt
	old := ncSession
	prev := ncCancel
	ncSession = nil
	ncCancel = nil
	ncMu.Unlock()
	if old != nil {
		old.secret = ""
		old.sk = nostr.SecretKey{}
	}
	if prev != nil {
		prev()
	}
	setNostrConnectPanel("", 0)
	log.Info().Uint64("attempt", att).Str("reason", reason).Msg("nostrconnect login ended")
}

// normalizeNostrConnectRelays applies the nostrconnect relay policy: fall
// back to the defaults when nothing was named, and require every relay to be
// a well-formed wss:// URL (cleartext ws:// and other schemes are refused
// here; the SSRF host filter runs separately, with network access).
func normalizeNostrConnectRelays(relays []string) ([]string, error) {
	if len(relays) == 0 {
		relays = defaultNostrConnectRelays
	}
	out := make([]string, 0, len(relays))
	for _, raw := range relays {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Host == "" || !strings.EqualFold(u.Scheme, "wss") {
			continue
		}
		out = append(out, strings.TrimSpace(raw))
	}
	if len(out) == 0 {
		return nil, errors.New("no usable wss:// nostrconnect relays")
	}
	return out, nil
}

// buildNostrConnectURI builds the nostrconnect:// URI a phone signer scans:
// nostrconnect://<client-pubkey>?relay=<wss>&…&secret=<32-hex>&name=Verdana
// (NIP-46; no perms — the signer prompts the user natively, like bunker://).
func buildNostrConnectURI(clientPkHex, secretHex string, relays []string) string {
	params := url.Values{}
	for _, relay := range relays {
		params.Add("relay", relay)
	}
	params.Set("secret", secretHex)
	params.Set("name", "Verdana")
	return "nostrconnect://" + clientPkHex + "?" + params.Encode()
}

// validateNostrConnectResponse checks one kind-24133 event as a nostrconnect
// handshake response: signature, freshness (clock skew ≥ -60 s), NIP-44
// decryption against the ephemeral client key, and the constant-time
// handshake-secret comparison. On success it returns the signer's pubkey —
// which is NOT the user's pubkey: multi-key bunkers sign from their own key.
func validateNostrConnectResponse(evt nostr.Event, clientSk nostr.SecretKey, expectedSecret string, minCreatedAt nostr.Timestamp) (nostr.PubKey, error) {
	if evt.Kind != nostr.KindNostrConnect {
		return nostr.PubKey{}, errors.New("not a nostrconnect response")
	}
	if !evt.VerifySignature() {
		return nostr.PubKey{}, errors.New("bad signature")
	}
	if evt.CreatedAt < minCreatedAt {
		return nostr.PubKey{}, errors.New("stale response")
	}
	ck, err := nip44.GenerateConversationKey(evt.PubKey, clientSk)
	if err != nil {
		return nostr.PubKey{}, errors.New("bad conversation key")
	}
	plain, err := nip44.Decrypt(evt.Content, ck)
	if err != nil {
		return nostr.PubKey{}, errors.New("undecryptable response")
	}
	var resp nip46.Response
	if err := json.Unmarshal([]byte(plain), &resp); err != nil {
		return nostr.PubKey{}, errors.New("malformed response")
	}
	if resp.Result == "" || subtle.ConstantTimeCompare([]byte(resp.Result), []byte(expectedSecret)) != 1 {
		return nostr.PubKey{}, errors.New("secret mismatch")
	}
	return evt.PubKey, nil
}

// nostrConnectHandshake listens for the signer's response until it matches,
// the attempt is superseded/canceled, or the timeout fires. Noise and
// spoofed/foreign responses are ignored (listening continues).
// nostrConnectHandshake fans the response listen out to one independent
// stream per relay (a dead relay can then never stall the others) and
// reports the expiry when the shared deadline passes.
func nostrConnectHandshake(ctx context.Context, att uint64, sk nostr.SecretKey, clientPk nostr.PubKey, secret string, relays []string, started time.Time) {
	if sys.Pool == nil {
		// fail closed: no relay pool means nothing can be listened on
		finishNostrConnectTimeout(att)
		return
	}
	minCreated := nostr.Timestamp(started.Add(-60 * time.Second).Unix())
	for _, relay := range relays {
		ncWG.Add(1)
		go func(relay string) {
			defer ncWG.Done()
			ncRelayListen(ctx, att, sk, clientPk, secret, relay, minCreated)
		}(relay)
	}
	// the parent goroutine reports the expiry when the shared deadline passes
	<-ctx.Done()
	if ctx.Err() == context.DeadlineExceeded {
		finishNostrConnectTimeout(att)
	}
}

// currentNostrConnectAttempt returns the active attempt id, 0 when none.
func currentNostrConnectAttempt() uint64 {
	ncMu.Lock()
	defer ncMu.Unlock()
	if ncSession == nil {
		return 0
	}
	return ncSession.attempt
}

// NostrConnectRelayCandidates are the launcher's own configured discovery
// relays plus the standard nostrconnect defaults, wss-normalized and
// deduped — the widest set of relays this user plausibly reaches, so one
// dead or kind-blocked relay can never stall a QR login. The desktop hands
// these to StartNostrConnect; StartNostrConnect's own hardcoded defaults
// apply only when the result is empty.
func NostrConnectRelayCandidates() []string {
	out := make([]string, 0, 8)
	seen := make(map[string]bool)
	add := func(raw string) {
		r := strings.TrimSpace(raw)
		if r == "" {
			return
		}
		if !strings.Contains(r, "://") {
			r = "wss://" + r
		}
		u, err := url.Parse(r)
		if err != nil || u.Host == "" {
			return
		}
		if seen[r] {
			return
		}
		seen[r] = true
		out = append(out, r)
	}
	for _, raw := range defaultNostrConnectRelays {
		add(raw)
	}
	for _, raw := range Relays() {
		add(raw)
	}
	return out
}

// ncRelayListen is ONE relay's independent response stream. Whichever relay
// stream sees the signed response first completes the handshake; noise and
// spoofed/foreign responses are ignored (listening continues, at Debug
// level: enough to diagnose a dead scan, never any secret material).
func ncRelayListen(ctx context.Context, att uint64, sk nostr.SecretKey, clientPk nostr.PubKey, secret string, relay string, minCreated nostr.Timestamp) {
	events := sys.Pool.SubscribeMany(ctx, []string{relay}, nostr.Filter{
		Tags:      nostr.TagMap{"p": []string{clientPk.Hex()}},
		Kinds:     []nostr.Kind{nostr.KindNostrConnect},
		Since:     minCreated,
		LimitZero: true,
	}, nostr.SubscriptionOptions{Label: "nostrconnect-qr"})
	log.Debug().Uint64("attempt", att).Str("relay", relay).Msg("nostrconnect response stream open")

	for ie := range events {
		if currentNostrConnectAttempt() != att {
			return // superseded or canceled: late events are ignored
		}
		log.Debug().Uint64("attempt", att).Str("relay", relay).Str("from", ie.PubKey.Hex()).Msg("nostrconnect: response candidate received")
		signerPk, err := validateNostrConnectResponse(ie.Event, sk, secret, minCreated)
		if err != nil {
			log.Debug().Uint64("attempt", att).Str("relay", relay).Str("reason", err.Error()).Msg("nostrconnect: response rejected")
			continue
		}
		if markNostrConnectResponse(att, signerPk) {
			establishNostrConnect(att)
			return
		}
	}
	log.Debug().Uint64("attempt", att).Str("relay", relay).Msg("nostrconnect response stream closed")
}

// markNostrConnectResponse records the validated signer for attempt att and
// wipes the single-use handshake secret. ok is false when the attempt was
// superseded, canceled, or already accepted via another relay stream.
func markNostrConnectResponse(att uint64, signerPk nostr.PubKey) bool {
	ncMu.Lock()
	defer ncMu.Unlock()
	if ncSession == nil || ncSession.attempt != att {
		return false // superseded or canceled: ignore this late response
	}
	if ncSession.signerPk != (nostr.PubKey{}) {
		return false // already accepted via another relay stream
	}
	ncSession.signerPk = signerPk
	ncSession.secret = "" // single-use: never redeemable again
	return true
}

// cancelNostrConnectForLogin is the hook Login() and Logout() call so an
// active QR login is torn down (secret and ephemeral key wiped) the moment
// another login path takes over or the session ends.
func cancelNostrConnectForLogin() { cancelNostrConnect("superseded by another login action") }

// establishNostrConnect turns an accepted handshake into a logged-in bunker
// session: bind the NIP-46 client to the ephemeral key and the validated
// signer, resolve the USER's pubkey via get_public_key (never assume the
// signer's key is the user's), and take the same login tail as bunker://.
func establishNostrConnect(att uint64) {
	ncMu.Lock()
	if ncSession == nil || ncSession.attempt != att {
		ncMu.Unlock()
		return // superseded mid-handshake
	}
	sk := ncSession.sk
	signerPk := ncSession.signerPk
	relays := ncSession.relays
	ncMu.Unlock()

	setNostrConnectPanel("", 0) // the QR is consumed

	// the bunker session ctx lives until logout: the handshake ctx dies here
	// but this one must not (see the sessionCancel note in login.go).
	sessionCtx, cancelSession := context.WithCancel(context.Background())
	setSessionCancel(cancelSession)
	bunker := nip46.NewBunker(sessionCtx, sk, signerPk, relays, sys.Pool, func(authURL string) {
		log.Info().Msg("bunker auth requested")
	})

	ctx, cancel := context.WithTimeout(sessionCtx, 60*time.Second)
	defer cancel()
	userPk, err := bunker.GetPublicKey(ctx)
	if err != nil {
		clearSessionCancel(cancelSession)
		cancelNostrConnect("signer did not answer after scanning")
		setLoginErr(keyerErr(err).Error())
		return
	}
	setLoggedInKeyer(keyer.NewBunkerSignerFromBunkerClient(bunker), userPk)
	log.Info().Str("signer", signerPk.Hex()).Str("pubkey", userPk.Hex()).Msg("nostrconnect login successful")

	// a nostrconnect session is not resumable next launch: the ephemeral
	// client key is memory-only (loginIsResumable stays false for it).
	setProfileFromUser(ctx, userPk)
}

// finishNostrConnectTimeout expires attempt att: wipe, close the listener,
// clear the panel and tell the user why.
func finishNostrConnectTimeout(att uint64) {
	ncMu.Lock()
	if ncSession == nil || ncSession.attempt != att {
		ncMu.Unlock()
		return
	}
	old := ncSession
	prev := ncCancel
	ncSession = nil
	ncCancel = nil
	ncMu.Unlock()
	old.secret = ""
	old.sk = nostr.SecretKey{}
	if prev != nil {
		prev()
	}
	setNostrConnectPanel("", 0)
	setLoginErr("QR login expired — generate a new one")
	log.Info().Uint64("attempt", att).Msg("nostrconnect qr login expired")
}
