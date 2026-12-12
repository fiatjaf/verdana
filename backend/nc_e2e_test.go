package backend

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"fiatjaf.com/nostr/nip46"
	"github.com/rs/zerolog"
)

// TestNCDebugE2E drives the whole QR login with this process acting as the
// phone signer for a THROWAWAY nostr account: publish the connect response,
// answer get_public_key, assert the launcher logs in as the throwaway
// identity and persists the session, then assert a restart-style resume
// without a new scan. Network-dependent (live relays).
func TestNCDebugE2E(t *testing.T) {
	// live-relay test: skipped unless explicitly requested, so the standard
	// suite stays hermetic. Run: VERDANA_NC_E2E=1 go test -run TestNCDebugE2E
	if os.Getenv("VERDANA_NC_E2E") == "" {
		t.Skip("live-relay QR login E2E — set VERDANA_NC_E2E=1 to run")
	}
	log = zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr}).With().Timestamp().Logger()

	closeSys, err := initSystem(t.TempDir())
	if err != nil {
		t.Fatalf("initSystem: %v", err)
	}
	t.Cleanup(func() { closeSys(); sys = nil })
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	acctSk := nostr.Generate()
	acctPk := nostr.GetPublicKey(acctSk)
	t.Logf("throwaway account: %s", acctPk.Hex())

	signerSk := nostr.Generate()
	signerPk := nostr.GetPublicKey(signerSk)

	StartNostrConnect(NostrConnectRelayCandidates())
	ncMu.Lock()
	if ncSession == nil {
		ncMu.Unlock()
		t.Fatal("no session after StartNostrConnect")
	}
	clientPk := ncSession.pk
	secret := ncSession.secret
	relays := ncSession.relays
	ncMu.Unlock()
	t.Logf("candidate relays: %v", relays)

	// persistent signer connections: dial once per candidate relay, reuse
	// for every publish (dial-per-publish bursts trip relay rate limits)
	var signerConns []*nostr.Relay
	for _, relayURL := range relays {
		pctx, pcancel := context.WithTimeout(context.Background(), 20*time.Second)
		rl, err := nostr.RelayConnect(pctx, relayURL, nostr.RelayOptions{})
		pcancel()
		if err != nil {
			t.Logf("signer dial %s failed: %v", relayURL, err)
			continue
		}
		signerConns = append(signerConns, rl)
	}
	if len(signerConns) == 0 {
		t.Fatal("no candidate relay connected for the fake signer")
	}
	t.Logf("fake signer connected to %d relays", len(signerConns))

	var pubMu sync.Mutex
	var lastPub time.Time
	publish := func(evt nostr.Event) {
		pubMu.Lock()
		if since := time.Since(lastPub); since < 3*time.Second {
			time.Sleep(3*time.Second - since)
		}
		lastPub = time.Now()
		pubMu.Unlock()
		for _, rl := range signerConns {
			pctx, pcancel := context.WithTimeout(context.Background(), 15*time.Second)
			pubErr := rl.Publish(pctx, evt)
			pcancel()
			if pubErr == nil {
				t.Logf("publish OK via %s", rl.URL)
				return
			}
			t.Logf("publish via %s failed: %v", rl.URL, pubErr)
		}
		t.Logf("publish failed on every relay for event %s", evt.ID.Hex())
	}

	// fake bunker server: answer get_public_key (and sign_event) as the
	// throwaway account, listening on every candidate relay
	bunkerCtx, cancelBunker := context.WithCancel(ctx)
	defer cancelBunker()
	for _, relayURL := range relays {
		requests := bunkerPoolSubscribe(bunkerCtx, relayURL, signerPk)
		go func(relay string, requests <-chan nostr.RelayEvent) {
			for ie := range requests {
				sess := nip46.Session{
					PublicKey:       signerPk,
					ConversationKey: mustCK(t, ie.PubKey, signerSk),
				}
				req, err := sess.ParseRequest(ie.Event)
				if err != nil {
					continue
				}
				var result string
				switch req.Method {
				case "get_public_key":
					result = acctPk.Hex()
				case "sign_event":
					if len(req.Params) > 0 {
						var evtToSign nostr.Event
						if jerr := json.Unmarshal([]byte(req.Params[0]), &evtToSign); jerr == nil {
							evtToSign.PubKey = acctPk
							if serr := evtToSign.Sign(acctSk); serr == nil {
								if b, merr := json.Marshal(evtToSign); merr == nil {
									result = string(b)
								}
							}
						}
					}
				}
				_, respEvt, mkErr := sess.MakeResponse(req.ID, ie.PubKey, result, nil)
				if mkErr != nil {
					continue
				}
				respEvt.PubKey = signerPk
				if serr := respEvt.Sign(signerSk); serr != nil {
					continue
				}
				go publish(respEvt)
			}
		}(relayURL, requests)
	}

	// the scan: publish the encrypted connect response on every candidate
	// relay (what a signer does)
	resp := nip46.Response{ID: "e2e-connect", Result: secret}
	ck, ckErr := nip44.GenerateConversationKey(clientPk, signerSk)
	if ckErr != nil {
		t.Fatalf("conversation key: %v", ckErr)
	}
	content, err := nip44.Encrypt(resp.String(), ck)
	if err != nil {
		t.Fatalf("nip44 encrypt: %v", err)
	}
	connectEvt := nostr.Event{
		PubKey:    signerPk,
		CreatedAt: nostr.Now(),
		Kind:      nostr.KindNostrConnect,
		Tags:      nostr.Tags{nostr.Tag{"p", clientPk.Hex()}},
		Content:   content,
	}
	connectEvt.Sign(signerSk)
	time.Sleep(3 * time.Second) // let the launcher's relay streams open
	t.Log("scan: publishing the connect response")
	publish(connectEvt)

	// wait for the launcher to log in as the throwaway account
	deadline := time.Now().Add(75 * time.Second)
	for time.Now().Before(deadline) {
		if LoggedIn() && UserPubkey() == acctPk.Hex() {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !LoggedIn() || UserPubkey() != acctPk.Hex() {
		t.Fatalf("login did not complete: loggedIn=%v pubkey=%q err=%q",
			LoggedIn(), UserPubkey(), Snapshot().LoginErr)
	}
	t.Logf("LOGGED IN as throwaway %s", UserPubkey())

	if !storedNostrConnect() {
		t.Fatal("a completed QR login must persist its session")
	}

	// simulate an app restart: drop the in-memory login and run the startup
	// resume path Start() uses
	setLoggedInKeyer(nil, nostr.PubKey{})
	clearSessionCancel(nil)
	ncMu.Lock()
	ncSession = nil
	ncAttempt++
	ncMu.Unlock()
	go resumeNostrConnect()
	resumeDeadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(resumeDeadline) {
		if LoggedIn() && UserPubkey() == acctPk.Hex() {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !LoggedIn() || UserPubkey() != acctPk.Hex() {
		t.Fatalf("resume after simulated restart failed: loggedIn=%v pubkey=%q",
			LoggedIn(), UserPubkey())
	}
	t.Log("RESUMED after simulated restart — no new scan")
	CancelNostrConnect()
}

func bunkerPoolSubscribe(ctx context.Context, relayURL string, signerPk nostr.PubKey) <-chan nostr.RelayEvent {
	pool := nostr.NewPool()
	return pool.SubscribeMany(ctx, []string{relayURL}, nostr.Filter{
		Kinds:     []nostr.Kind{nostr.KindNostrConnect},
		Tags:      nostr.TagMap{"p": []string{signerPk.Hex()}},
		Since:     nostr.Now(),
		LimitZero: true,
	}, nostr.SubscriptionOptions{Label: "fake-bunker"})
}
