package backend

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
)

var (
	loginMu    sync.RWMutex
	userKeyer  nostr.Keyer
	userPubkey nostr.PubKey

	// sessionCancel ends the current login session. A bunker signer's
	// response subscription is bound to the ctx the keyer was created
	// with, so that ctx must live until logout — killing it earlier
	// (e.g. with the login handshake's timeout ctx) makes every later
	// sign/encrypt fail with "context canceled".
	sessionCancel context.CancelFunc
)

func currentKeyer() (nostr.Keyer, nostr.PubKey) {
	loginMu.RLock()
	defer loginMu.RUnlock()
	return userKeyer, userPubkey
}

func setSessionCancel(cancel context.CancelFunc) {
	loginMu.Lock()
	prev := sessionCancel
	sessionCancel = cancel
	loginMu.Unlock()
	if prev != nil {
		prev()
	}
}

func clearSessionCancel(cancel context.CancelFunc) {
	loginMu.Lock()
	sessionCancel = nil
	loginMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func setLoggedInKeyer(k nostr.Keyer, pk nostr.PubKey) {
	loginMu.Lock()
	userKeyer = k
	userPubkey = pk
	loginMu.Unlock()
}

// loginAmber finishes logging in through a NIP-55 signer app: the Android
// side already got the key's pubkey and the signer's package from the app
// itself, so this only wire it up and save it for the next launches. The
// input is "amber:<pkg>:<pubkeyhex>" — pkg is part of what is stored so a
// restart resumes with the same signer.
func loginAmber(input string) {
	rest := strings.TrimPrefix(input, "amber:")
	pkg, pkHex, found := strings.Cut(rest, ":")
	pk, err := nostr.PubKeyFromHex(pkHex)
	if !found || err != nil {
		setLoginErr("unreadable NIP-55 signer login: " + input)
		return
	}
	log.Info().Str("pkg", pkg).Str("pubkey", pk.Hex()).Msg("logging in through a NIP-55 signer")

	// no handshake to wait on: the signer app is the session, and it holds
	// the key whether we are online or not
	setSessionCancel(nil)
	setLoggedInKeyer(AmberSigner{PubKey: pk, Package: pkg}, pk)

	stateMu.Lock()
	if state.Login != input {
		state.Login = input
		saveState()
	}
	stateMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	setProfileFromUser(ctx, pk)
}

// setProfileFromUser is the tail every login shares: fetch the metadata of// Login takes an nsec, a bunker:// URL or an "amber:<pkg>:<pubkeyhex>" NIP-55
// signer url, resolves the signer and moves the launcher to its main phase.
// Blocking: call it from a goroutine.
func Login(input string) {
	// any login path supersedes an active nostrconnect QR attempt
	cancelNostrConnectForLogin()

	if strings.HasPrefix(input, "amber:") {
		loginAmber(input)
		return
	}

	if input == "" {
		setLoginErr("no key or bunker url given")
		return
	}

	log.Info().Msg("starting login")
	setPhase(PhaseLoading)

	// A new login ends any previous session first.
	setLoggedInKeyer(nil, nostr.PubKey{})
	applyReadAuth()

	// The keyer outlives the handshake: a bunker signer listens for its
	// responses on a subscription tied to this ctx, so it stays open
	// until logout or the next login.
	sessionCtx, cancelSession := context.WithCancel(context.Background())
	setSessionCancel(cancelSession)

	stateMu.Lock()
	clientKey := state.ClientKey
	stateMu.Unlock()

	// keyer.New blocks on the bunker's "connect" answer, so race it
	// against the login deadline instead of handing it a ctx that dies
	// on return (that would kill the response subscription too).
	type keyerResult struct {
		k   nostr.Keyer
		err error
	}
	keyerDone := make(chan keyerResult, 1)
	go func() {
		k, err := keyer.New(sessionCtx, sys.Pool, input, &keyer.SignerOptions{
			BunkerClientSecretKey: clientKey,
			BunkerAuthHandler: func(url string) {
				log.Info().Str("url", url).Msg("bunker auth")
			},
		})
		keyerDone <- keyerResult{k, err}
	}()

	var k nostr.Keyer
	select {
	case res := <-keyerDone:
		if res.err != nil {
			clearSessionCancel(cancelSession)
			log.Error().Err(res.err).Msg("login failed")
			setLoginErr(res.err.Error())
			return
		}
		k = res.k
	case <-time.After(20 * time.Second):
		clearSessionCancel(cancelSession)
		log.Error().Msg("login timed out")
		setLoginErr("login timed out")
		return
	}

	ctx, cancel := context.WithTimeout(sessionCtx, 60*time.Second)
	defer cancel()

	pk, err := k.GetPublicKey(ctx)
	if err != nil {
		clearSessionCancel(cancelSession)
		log.Error().Err(err).Msg("get public key failed")
		setLoginErr(err.Error())
		return
	}

	setLoggedInKeyer(k, pk)

	// raw key material is never written down: it lives in this process for
	// the session and the user logs in again next time (see loginIsResumable)
	if loginIsResumable(input) {
		stateMu.Lock()
		if state.Login != input {
			state.Login = input
			saveState()
		}
		stateMu.Unlock()
	}

	setProfileFromUser(ctx, pk)
}

// loginIsResumable says whether a login input may be persisted for the next
// startup. Fail closed: only NIP-55 signer references (amber:<pkg>:<pubkey>)
// are pointers to an external signer app rather than key material. Everything
// else — nsec (any case), ncryptsec, raw hex, bunker:// (any case, carrying
// connection secrets), or unknown future formats — stays in memory only.
func loginIsResumable(input string) bool {
	return strings.HasPrefix(strings.TrimSpace(input), "amber:")
}

// setProfileFromUser is the tail every login shares: fetch that key's
// profile metadata, put it on the launcher state and go discover napps.
func setProfileFromUser(ctx context.Context, pk nostr.PubKey) {
	applyReadAuth()

	pm := sys.FetchProfileMetadata(ctx, pk)
	name := pm.ShortName()
	phase := PhaseMain
	if needsWelcome() {
		phase = PhaseWelcome
	}
	setProfile(pk.Hex(), name, pm.Picture, phase)

	log.Info().Str("pubkey", pk.Hex()).Str("name", name).Msg("login successful")
	go Discover()
	startContactsSync(pk)
}

// Logout forgets the signer and the stored login, and sends the launcher back
// to its login screen. Open napps are closed: they were talking to that key.
func Logout() {
	// a logout ends any nostrconnect QR attempt too (secret and ephemeral
	// key wiped)
	cancelNostrConnectForLogin()
	CloseAllWindows()

	setSessionCancel(nil)
	setLoggedInKeyer(nil, nostr.PubKey{})
	clearAllSessionRules()
	applyReadAuth()
	resetContacts()

	stateMu.Lock()
	state.Login = ""
	saveState()
	stateMu.Unlock()

	setProfile("", "", "", PhaseLogin)
	log.Info().Msg("logged out")
}

// keyerErr translates signer errors into something a napp (and the logs)
// can act on. The NIP-46 client reports a bunker that never answered as a
// bare "context canceled", which looks like we gave up locally.
func keyerErr(err error) error {
	if err != nil && err.Error() == "context canceled" {
		return errors.New("signer did not answer (is your bunker online?)")
	}
	return err
}

// LoggedIn says whether there is a signer to sign with.
func LoggedIn() bool {
	k, _ := currentKeyer()
	return k != nil
}

// UserPubkey is the logged-in user's pubkey in hex, or "".
func UserPubkey() string {
	_, pk := currentKeyer()
	if pk == nostr.ZeroPK {
		return ""
	}
	return pk.Hex()
}
