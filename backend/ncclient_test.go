package backend

import (
	"context"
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
