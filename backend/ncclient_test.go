package backend

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"fiatjaf.com/nostr/nip46"
	"github.com/rs/zerolog"
)

// fakeTransport plays the signer: every published request is answered by
// onPublish's handler feeding the response back through handleResponse.
type fakeTransport struct {
	onPublish func(evt nostr.Event) error
}

func (f fakeTransport) Publish(ctx context.Context, evt nostr.Event) error {
	return f.onPublish(evt)
}

func (f fakeTransport) URL() string { return "fake://signer" }

func (f fakeTransport) Close() error { return nil }

func mustCK(t *testing.T, requester nostr.PubKey, signerSk nostr.SecretKey) [32]byte {
	t.Helper()
	ck, err := nip44.GenerateConversationKey(requester, signerSk)
	if err != nil {
		t.Fatalf("conversation key: %v", err)
	}
	return ck
}

func TestNCClientGetPublicKeyRoundTrip(t *testing.T) {
	log = zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr}).With().Timestamp().Logger()
	// a throwaway account (the user identity the fake signer controls)
	acctSk := nostr.Generate()
	acctPk := nostr.GetPublicKey(acctSk)
	// the ephemeral NIP-46 client keypair the QR login generated
	clientSk := nostr.Generate()
	clientPk := nostr.GetPublicKey(clientSk)
	// the fake signer's NIP-46 comm keypair
	signerSk := nostr.Generate()
	signerPk := nostr.GetPublicKey(signerSk)

	c := &ncClient{
		sk:       clientSk,
		pk:       clientPk,
		signerPk: signerPk,
		pending:  make(map[string]chan nip46.Response),
	}
	sess := nip46.Session{PublicKey: signerPk}
	sess.ConversationKey = mustCK(t, clientPk, signerSk)

	c.transports = []ncTransport{fakeTransport{onPublish: func(evt nostr.Event) error {
		req, err := sess.ParseRequest(evt)
		if err != nil {
			t.Logf("request parse failed: %v", err)
			return nil
		}
		t.Logf("request parsed: method=%s id=%s", req.Method, req.ID)
		if req.Method != "get_public_key" {
			t.Errorf("unexpected method: %s", req.Method)
			return nil
		}
		_, respEvt, mkErr := sess.MakeResponse(req.ID, clientPk, acctPk.Hex(), nil)
		if mkErr != nil {
			t.Errorf("make response: %v", mkErr)
			return nil
		}
		// a real signer sets its own pubkey and signs before publishing
		respEvt.PubKey = signerPk
		if serr := respEvt.Sign(signerSk); serr != nil {
			t.Errorf("sign response: %v", serr)
			return nil
		}
		c.handleResponse(respEvt)
		return nil
	}}}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := c.call(ctx, "get_public_key", nil)
	if err != nil {
		t.Fatalf("get_public_key round-trip: %v", err)
	}
	if got != acctPk.Hex() {
		t.Fatalf("get_public_key returned %q, want the throwaway account %q", got, acctPk.Hex())
	}
}

func TestNCClientCallFailsClosedWithoutTransports(t *testing.T) {
	c := &ncClient{
		sk:       nostr.Generate(),
		pk:       nostr.GetPublicKey(nostr.Generate()),
		signerPk: nostr.GetPublicKey(nostr.Generate()),
		pending:  make(map[string]chan nip46.Response),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.call(ctx, "get_public_key", nil); err == nil {
		t.Fatal("a client with no transports must fail closed")
	}
}

func TestNCClientHandleResponseRejectsForeignAndBadSig(t *testing.T) {
	clientSk := nostr.Generate()
	clientPk := nostr.GetPublicKey(clientSk)
	signerSk := nostr.Generate()
	signerPk := nostr.GetPublicKey(signerSk)
	foreignSk := nostr.Generate()

	c := &ncClient{
		sk:       clientSk,
		pk:       clientPk,
		signerPk: signerPk,
		pending:  make(map[string]chan nip46.Response),
	}
	ch := make(chan nip46.Response, 1)
	c.pending["t1"] = ch

	build := func(sk nostr.SecretKey, kind nostr.Kind) nostr.Event {
		resp := nip46.Response{ID: "t1", Result: "x"}
		ck, err := nip44.GenerateConversationKey(clientPk, sk)
		if err != nil {
			t.Fatalf("conversation key: %v", err)
		}
		content, err := nip44.Encrypt(resp.String(), ck)
		if err != nil {
			t.Fatalf("nip44 encrypt: %v", err)
		}
		evt := nostr.Event{
			PubKey:    nostr.GetPublicKey(sk),
			CreatedAt: nostr.Now(),
			Kind:      kind,
			Tags:      nostr.Tags{nostr.Tag{"p", clientPk.Hex()}},
			Content:   content,
		}
		if err := evt.Sign(sk); err != nil {
			t.Fatalf("sign: %v", err)
		}
		return evt
	}

	notDelivered := func(stage string) {
		t.Helper()
		select {
		case r := <-ch:
			t.Fatalf("%s: response was delivered (%+v)", stage, r)
		default:
		}
	}

	// correctly signed, but by a FOREIGN signer: rejected on sender check
	c.handleResponse(build(foreignSk, nostr.KindNostrConnect))
	notDelivered("foreign signer")

	// our signer, but a tampered signature: rejected on VerifySignature
	bad := build(signerSk, nostr.KindNostrConnect)
	for i := 0; i < len(bad.Sig); i++ {
		if bad.Sig[i] != 'f' {
			bad.Sig[i] = 'f'
			break
		}
	}
	c.handleResponse(bad)
	notDelivered("tampered signature")

	// valid signature, but wrong kind: rejected on the kind check
	c.handleResponse(build(signerSk, 1))
	notDelivered("wrong kind")

	// the real thing: our signer, right kind, valid signature — delivered
	c.handleResponse(build(signerSk, nostr.KindNostrConnect))
	select {
	case r := <-ch:
		if r.Result != "x" {
			t.Fatalf("delivered response has result %q", r.Result)
		}
	default:
		t.Fatal("a valid response from our signer was not delivered")
	}

	// duplicate delivery (two relays, same id) must not block the pump
	c.handleResponse(build(signerSk, nostr.KindNostrConnect))
}

func TestNCClientTransportsClosedOnCancel(t *testing.T) {
	pool := nostr.NewPool()
	closed := make(chan string, 4)

	mk := func(name string) ncTransport {
		return closableTransport{
			fakeTransport{onPublish: func(nostr.Event) error { return errors.New("no") }},
			func() { closed <- name },
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	sk := nostr.Generate()
	signerPk := nostr.GetPublicKey(sk)
	_, err := newNCClientOnTransports(ctx, sk, signerPk, []ncTransport{
		mk("a"), mk("b"),
	}, pool)
	if err != nil {
		t.Fatalf("newNCClientOnTransports: %v", err)
	}
	cancel()
	deadline := time.Now().Add(3 * time.Second)
	got := 0
	for time.Now().Before(deadline) {
		select {
		case <-closed:
			got++
		default:
		}
		if got == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got != 2 {
		t.Fatalf("expected both transports closed on ctx cancel, got %d", got)
	}
}

type closableTransport struct {
	fakeTransport
	onClose func()
}

func (t closableTransport) Close() error {
	t.onClose()
	return nil
}
