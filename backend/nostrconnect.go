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
	"fiatjaf.com/nostr/nip44"
	"fiatjaf.com/nostr/nip46"
)

// nostrConnectTimeout bounds one QR login attempt: after it the QR is dead
// and a new one must be generated.
const nostrConnectTimeout = 120 * time.Second

// defaultNostrConnectRelays are the connect relays used when the caller does
// not name any: public wss relays a phone signer also reads.
// probed 2026-12-09/10 from the owner's network: primal/damus/snort allow
// kind-24133; relay.nsec.app was unreachable throughout (dropped).
var defaultNostrConnectRelays = []string{"wss://relay.primal.net", "wss://relay.damus.io", "wss://relay.snort.social"}

// nostrConnectFilter is the SSRF filter applied to the connect relays. It is
// a package variable so tests can run the session lifecycle hermetically.
var nostrConnectFilter = filterAllowedRelayURLs

// nostrConnectSession is one QR login attempt. The handshake secret is
// single-use (wiped the moment the signer's response is accepted) and the
// ephemeral client key lives only as long as the session — required in
// memory for the NIP-46 RPCs — wiped on cancel, timeout, error and logout.
// On success the session is PERSISTED to state.json (NCClientKey et al.,
// owner decision 2026-12-10) so an app restart resumes it without a new
// scan; Logout drops the persisted copy.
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

// nostrConnectHandshake fans the response listen out to one independent
// stream per relay (a dead relay can never stall the others), reports the
// expiry when the shared deadline passes, and ignores noise and
// spoofed/foreign responses (listening continues).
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

// NostrConnectRelayCandidates are the relays the desktop's QR login tries,
// wss-normalized and deduped, in priority order:
//
//  1. wss://relay.primal.net — probed reachable and kind-24133-allowing
//     (2026-12-09/10), leads the list so the signer's first publish lands;
//  2. the hardcoded defaults (nsec.app, damus.io — availability varies);
//  3. the launcher's own configured relays (relay.nostrapps.com blocks
//     kind-24133, so it only ever costs a failed publish, tolerated by the
//     per-relay streams).
//
// StartNostrConnect's own defaults still apply when the result is empty.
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
	add("wss://relay.primal.net")
	add("wss://relay.damus.io")
	add("wss://relay.snort.social")
	// the launcher's own relays join the tail — except the ones probed bad
	// for nostrconnect: relay.nostrapps.com kind-blocks 24133 (publish is
	// refused: "blocked: kind unallowed") and relay.nsec.app was
	// unreachable from the owner's network all night.
	for _, raw := range Relays() {
		host := ""
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil {
			host = strings.ToLower(u.Hostname())
		}
		if host == "relay.nostrapps.com" || host == "relay.nsec.app" {
			continue
		}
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

	// select, not range: a dead relay's channel may never close, so
	// cancellation must come from ctx.Done
	for {
		select {
		case <-ctx.Done():
			log.Debug().Uint64("attempt", att).Str("relay", relay).Msg("nostrconnect response stream closed")
			return
		case ie, ok := <-events:
			if !ok {
				log.Debug().Uint64("attempt", att).Str("relay", relay).Msg("nostrconnect response stream closed")
				return
			}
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
	}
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
// active QR login is torn down (secret and ephemeral key wiped, persisted
// session dropped) the moment another login path takes over or the session
// ends.
func cancelNostrConnectForLogin() {
	cancelNostrConnect("superseded by another login action")
	stateMu.Lock()
	had := state.NCClientKey != (nostr.SecretKey{})
	state.NCClientKey = nostr.SecretKey{}
	state.NCSignerKey = ""
	state.NCRelays = nil
	write := had && dataDir != ""
	stateMu.Unlock()
	if write {
		saveState()
	}
}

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
	// retire the pending attempt: the deadline goroutine must not fire over
	// the now-live session, and other streams' late responses must be ignored
	ncSession = nil
	ncAttempt++
	prev := ncCancel
	ncCancel = nil
	ncMu.Unlock()
	if prev != nil {
		prev()
	}

	setNostrConnectPanel("", 0) // the QR is consumed

	// the bunker session ctx lives until logout: the handshake ctx dies here
	// but this one must not (see the sessionCancel note in login.go).
	sessionCtx, cancelSession := context.WithCancel(context.Background())
	setSessionCancel(cancelSession)
	client, err := newNCClient(sessionCtx, sk, signerPk, relays, sys.Pool)
	if err != nil {
		// ncSession is already retired here: canceling the QR attempt now
		// would kill a NEWER one the user may have started while this
		// get_public_key call hung — only unwire this session and surface
		// the error
		clearSessionCancel(cancelSession)
		setLoginErr(err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(sessionCtx, 60*time.Second)
	defer cancel()
	userPkHex, err := client.call(ctx, "get_public_key", nil)
	if err != nil {
		clearSessionCancel(cancelSession)
		setLoginErr(keyerErr(err).Error())
		return
	}
	userPk, err := nostr.PubKeyFromHex(userPkHex)
	if err != nil {
		clearSessionCancel(cancelSession)
		setLoginErr(err.Error())
		return
	}
	setLoggedInKeyer(ncKeyer{c: client, userPk: userPk}, userPk)
	log.Info().Str("signer", signerPk.Hex()).Str("pubkey", userPk.Hex()).Msg("nostrconnect login successful")

	// owner decision 2026-12-10: persist the session so an app restart
	// resumes it without a new scan. state.json is 0600 in a 0700 dir; the
	// key is the NIP-46 *client* key — its signing power is bounded by the
	// signer's permission mode (manual-approve = every signature confirmed
	// on the phone).
	stateMu.Lock()
	state.NCClientKey = sk
	state.NCSignerKey = signerPk.Hex()
	state.NCRelays = relays
	saveState()
	stateMu.Unlock()

	setProfileFromUser(ctx, userPk)
}

// storedNostrConnect says whether a persisted nostrconnect session can be
// resumed.
func storedNostrConnect() bool {
	stateMu.Lock()
	defer stateMu.Unlock()
	return state.NCClientKey != (nostr.SecretKey{}) && state.NCSignerKey != "" && len(state.NCRelays) > 0
}

// nostrConnectResumeTimeout bounds the get_public_key round-trip of a
// session resume. A var so tests can shorten it.
var nostrConnectResumeTimeout = 60 * time.Second

// resumeNostrConnect reconnects a persisted nostrconnect session after an
// app restart: same ephemeral client key, same signer, no scan. If the
// signer is gone (revoked in Amber, unreachable past the deadline) the
// persisted session is dropped and the user is asked to log in again.
func resumeNostrConnect() {
	stateMu.Lock()
	sk := state.NCClientKey
	signerPkHex := state.NCSignerKey
	relays := append([]string(nil), state.NCRelays...)
	stateMu.Unlock()
	if sk == (nostr.SecretKey{}) {
		clearNostrConnectPersisted()
		setLoginErr("stored nostrconnect session is incomplete — log in again")
		return
	}
	if sys.Pool == nil {
		setLoginErr("no relay pool for the stored nostrconnect session")
		return
	}
	signerPk, err := nostr.PubKeyFromHex(signerPkHex)
	if err != nil {
		clearNostrConnectPersisted()
		setLoginErr("stored nostrconnect session is unreadable — log in again")
		return
	}
	log.Info().Msg("resuming a nostrconnect session")
	sessionCtx, cancelSession := context.WithCancel(context.Background())
	setSessionCancel(cancelSession)
	client, err := newNCClient(sessionCtx, sk, signerPk, relays, sys.Pool)
	if err != nil {
		clearSessionCancel(cancelSession)
		clearNostrConnectPersisted()
		setLoginErr(err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(sessionCtx, nostrConnectResumeTimeout)
	defer cancel()
	userPkHex, err := client.call(ctx, "get_public_key", nil)
	if err != nil {
		clearSessionCancel(cancelSession)
		clearNostrConnectPersisted()
		setLoginErr("your signer did not answer — the connection may have been revoked; log in again")
		return
	}
	userPk, err := nostr.PubKeyFromHex(userPkHex)
	if err != nil {
		clearSessionCancel(cancelSession)
		clearNostrConnectPersisted()
		setLoginErr("your signer returned an unreadable pubkey")
		return
	}
	setLoggedInKeyer(ncKeyer{c: client, userPk: userPk}, userPk)
	log.Info().Str("pubkey", userPk.Hex()).Msg("nostrconnect session resumed")
	setProfileFromUser(ctx, userPk)
}

// clearNostrConnectPersisted drops a persisted nostrconnect session from
// state.json (a no-op when nothing was stored and there is no data dir).
func clearNostrConnectPersisted() {
	stateMu.Lock()
	had := state.NCClientKey != (nostr.SecretKey{})
	state.NCClientKey = nostr.SecretKey{}
	state.NCSignerKey = ""
	state.NCRelays = nil
	write := had && dataDir != ""
	stateMu.Unlock()
	if write {
		saveState()
	}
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
