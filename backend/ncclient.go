package backend

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"fiatjaf.com/nostr/nip46"
)

// ncTransport carries NIP-46 events to one relay. Close releases the
// underlying connection (websocket + reader goroutines).
type ncTransport interface {
	Publish(ctx context.Context, evt nostr.Event) error
	URL() string
	Close() error
}

type relayTransport struct{ rl *nostr.Relay }

func (t relayTransport) Publish(ctx context.Context, evt nostr.Event) error {
	return t.rl.Publish(ctx, evt)
}

func (t relayTransport) URL() string { return t.rl.URL }

func (t relayTransport) Close() error { return t.rl.Close() }

// ncClient is a relay-independent NIP-46 client bound to one signer. Unlike
// nip46.NewBunker — which waits for subscription EOSE across every relay and
// therefore hangs forever when one relay is down (observed live,
// 2026-12-10) — each relay here gets an independent request stream, and a
// request is published best-effort on every transport: one dead relay only
// loses itself.
type ncClient struct {
	sk         nostr.SecretKey
	pk         nostr.PubKey
	signerPk   nostr.PubKey
	transports []ncTransport

	mu      sync.Mutex
	pending map[string]chan nip46.Response
}

// newNCClient connects to the given relays and starts one response pump per
// relay. Fails closed when no relay connects.
func newNCClient(ctx context.Context, sk nostr.SecretKey, signerPk nostr.PubKey, relays []string, pool *nostr.Pool) (*ncClient, error) {
	if pool == nil {
		return nil, errors.New("no relay pool")
	}
	transports := make([]ncTransport, 0, len(relays))
	dialCtx, dialCancel := context.WithTimeout(ctx, 20*time.Second)
	defer dialCancel()
	connected := 0
	for _, relayURL := range relays {
		rl, err := nostr.RelayConnect(dialCtx, relayURL, nostr.RelayOptions{})
		if err != nil {
			log.Debug().Str("relay", relayURL).Err(err).Msg("nostrconnect: relay unreachable, skipping")
			continue
		}
		transports = append(transports, relayTransport{rl: rl})
		connected++
	}
	if connected == 0 {
		return nil, errors.New("no nostrconnect relay connected")
	}
	return newNCClientOnTransports(ctx, sk, signerPk, transports, pool)
}

// newNCClientOnTransports starts one response pump per transport. Separated
// from the dialing so tests can inject transports.
func newNCClientOnTransports(ctx context.Context, sk nostr.SecretKey, signerPk nostr.PubKey, transports []ncTransport, pool *nostr.Pool) (*ncClient, error) {
	pk := nostr.GetPublicKey(sk)
	c := &ncClient{
		sk:         sk,
		pk:         pk,
		signerPk:   signerPk,
		transports: transports,
		pending:    make(map[string]chan nip46.Response),
	}

	filter := nostr.Filter{
		Tags:  nostr.TagMap{"p": []string{pk.Hex()}},
		Kinds: []nostr.Kind{nostr.KindNostrConnect},
		// 60 s of clock-skew tolerance: a phone signer whose clock trails
		// the desktop must not get its response dropped by the relay
		Since:     nostr.Timestamp(int64(nostr.Now()) - 60),
		LimitZero: true,
	}
	for _, t := range transports {
		events := pool.SubscribeMany(ctx, []string{t.URL()}, filter, nostr.SubscriptionOptions{Label: "nostrconnect-qr"})
		go func(t ncTransport, evts <-chan nostr.RelayEvent) {
			defer t.Close() // no websocket/socket leak across login cycles
			for {
				select {
				case <-ctx.Done():
					return
				case ie, ok := <-evts:
					if !ok {
						return
					}
					c.handleResponse(ie.Event)
				}
			}
		}(t, events)
	}
	return c, nil
}

// handleResponse decrypts one kind-24133 event into a NIP-46 response and
// delivers it to the pending call waiting on its id (if any). Only events
// from OUR signer are accepted — kind, sender and signature are verified
// before any decryption, so a relay observer cannot inject responses.
func (c *ncClient) handleResponse(evt nostr.Event) {
	if evt.Kind != nostr.KindNostrConnect || evt.PubKey != c.signerPk || !evt.VerifySignature() {
		return
	}
	ck, err := nip44.GenerateConversationKey(evt.PubKey, c.sk)
	if err != nil {
		return
	}
	plain, err := nip44.Decrypt(evt.Content, ck)
	if err != nil {
		return
	}
	var resp nip46.Response
	if json.Unmarshal([]byte(plain), &resp) != nil {
		return
	}
	if resp.ID == "" {
		return
	}
	c.mu.Lock()
	ch, ok := c.pending[resp.ID]
	c.mu.Unlock()
	if !ok || ch == nil {
		return
	}
	// two relays may deliver the same response before call() cleans up:
	// never block a pump on a delivered id
	select {
	case ch <- resp:
	default:
	}
}

// call publishes one NIP-46 request on every relay and waits for the
// matching response.
func (c *ncClient) call(ctx context.Context, method string, params []string) (string, error) {
	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		return "", err
	}
	id := hex.EncodeToString(idBytes)

	ch := make(chan nip46.Response, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	req := nip46.Request{ID: id, Method: method, Params: params}
	ck, err := nip44.GenerateConversationKey(c.signerPk, c.sk)
	if err != nil {
		return "", err
	}
	content, err := nip44.Encrypt(req.String(), ck)
	if err != nil {
		return "", err
	}
	evt := nostr.Event{
		CreatedAt: nostr.Now(),
		Kind:      nostr.KindNostrConnect,
		Tags:      nostr.Tags{nostr.Tag{"p", c.signerPk.Hex()}},
		Content:   content,
	}
	if err := evt.Sign(c.sk); err != nil {
		return "", err
	}

	var lastErr error
	published := 0
	for _, t := range c.transports {
		pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
		pubErr := t.Publish(pctx, evt)
		pcancel()
		if pubErr != nil {
			lastErr = pubErr
			continue
		}
		published++
	}
	if published == 0 && lastErr != nil {
		return "", fmt.Errorf("could not reach any signer relay: %w", lastErr)
	}

	select {
	case resp := <-ch:
		if resp.Error != "" {
			return "", errors.New(resp.Error)
		}
		return resp.Result, nil
	case <-ctx.Done():
		if lastErr != nil {
			return "", fmt.Errorf("%s: %w", ctx.Err(), lastErr)
		}
		return "", ctx.Err()
	}
}

// ncKeyer adapts an ncClient to nostr.Keyer for the launcher's napp
// sessions: same shape as keyer.BunkerSigner, minus the EOSE hang.
type ncKeyer struct {
	c      *ncClient
	userPk nostr.PubKey
}

var _ nostr.Keyer = ncKeyer{}

func (k ncKeyer) GetPublicKey(context.Context) (nostr.PubKey, error) {
	return k.userPk, nil
}

func (k ncKeyer) SignEvent(ctx context.Context, evt *nostr.Event) error {
	params := []string{}
	if b, err := json.Marshal(evt); err == nil {
		params = []string{string(b)}
	}
	result, err := k.c.call(ctx, "sign_event", params)
	if err != nil {
		return err
	}
	var signed nostr.Event
	if err := json.Unmarshal([]byte(result), &signed); err != nil {
		return fmt.Errorf("signer returned an unreadable event: %w", err)
	}
	if signed.PubKey != k.userPk {
		return errors.New("signer returned an event from a different pubkey")
	}
	if !signed.VerifySignature() {
		return errors.New("signer returned an event with a bad signature")
	}
	*evt = signed
	return nil
}

func (k ncKeyer) Encrypt(ctx context.Context, plaintext string, recipient nostr.PubKey) (string, error) {
	return k.c.call(ctx, "nip44_encrypt", []string{recipient.Hex(), plaintext})
}

func (k ncKeyer) Decrypt(ctx context.Context, ciphertext string, sender nostr.PubKey) (string, error) {
	return k.c.call(ctx, "nip44_decrypt", []string{sender.Hex(), ciphertext})
}

func (k ncKeyer) Nip04Encrypt(ctx context.Context, plaintext string, recipient nostr.PubKey) (string, error) {
	return k.c.call(ctx, "nip04_encrypt", []string{recipient.Hex(), plaintext})
}

func (k ncKeyer) Nip04Decrypt(ctx context.Context, ciphertext string, sender nostr.PubKey) (string, error) {
	return k.c.call(ctx, "nip04_decrypt", []string{sender.Hex(), ciphertext})
}
