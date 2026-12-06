package backend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
	"fiatjaf.com/nostr/sdk"
)

// This is the host side of window.nostr / window.nostrdb / window.napp: every
// method here is something bridge.js can call from inside a napp's webview.
// The napp-facing shapes are the ones documented in env.d.ts — that file is
// the contract, this file honors it.

// resolveUserParam turns the argument of a load* call into a pubkey. Napps may
// pass hex, npub, nprofile or a nip05 address (and loadNostrUser may pass the
// whole { pubkey, relays } request object).
func resolveUserParam(ctx context.Context, params string) (nostr.PubKey, []string, bool) {
	var zero nostr.PubKey
	trimmed := strings.TrimSpace(params)
	if trimmed == "" || trimmed == "null" {
		return zero, nil, false
	}

	input := ""
	var relays []string

	if err := json.Unmarshal([]byte(params), &input); err != nil {
		var req struct {
			Pubkey string   `json:"pubkey"`
			Relays []string `json:"relays"`
		}
		if err := json.Unmarshal([]byte(params), &req); err != nil {
			return zero, nil, false
		}
		input = req.Pubkey
		relays = req.Relays
	}

	input = strings.TrimSpace(input)
	if input == "" {
		return zero, nil, false
	}
	if pk, err := nostr.PubKeyFromHex(input); err == nil {
		return pk, relays, true
	}
	pp := sdk.InputToProfile(ctx, input)
	if pp == nil {
		log.Debug().Str("input", preview(input, 40)).Msg("could not resolve a pubkey")
		return zero, nil, false
	}
	return pp.PublicKey, append(relays, pp.Relays...), true
}

// listCall is the shared preamble of every load* rpc: resolve the pubkey and
// give the fetch a deadline.
func listCall(params string, fn func(context.Context, nostr.PubKey) any, empty any) (any, error) {
	if sys == nil {
		return empty, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pk, _, ok := resolveUserParam(ctx, params)
	if !ok {
		return empty, nil
	}
	return fn(ctx, pk), nil
}

// isHighImpactSignKind reports event kinds that alter identity, social graph,
// relay/Blossom routing, authentication tokens, or executable napp/config
// manifests. A blanket "always allow" PermSign rule never auto-approves these.
func isHighImpactSignKind(k nostr.Kind) bool {
	switch k {
	case 0, // profile metadata (identity)
		3,     // follow list (social graph)
		5,     // NIP-09 event deletion (deletes the user's events)
		4,     // NIP-04 legacy DM (deprecated but still relayed)
		9321,  // NIP-61 nutzap transfer (moves ecash)
		13,    // NIP-59 seal
		1059,  // NIP-59 gift wrap (DM delivery)
		7375,  // NIP-60 ecash token (wallet proofs)
		7376,  // NIP-60 spending history
		10000, // mute list
		10002, // relay list
		10006, // blocked relays
		10007, // search relays
		10019, // NIP-61 nutzap info
		10050, // NIP-17 DM inbox relays
		10063, // Blossom server list
		13194, // NIP-47 NWC info
		17375, // NIP-60 wallet config
		22242, // NIP-42 relay auth
		23194, // NIP-47 NWC request (pay_invoice!)
		24133, // NIP-46 remote signer
		24242, // Blossom auth (blob upload/delete)
		27235, // NIP-98 HTTP auth
		35130, // web napp manifest
		35131, // wasm napp manifest
		35133: // napp configuration
		return true
	}
	return false
}

// askSignApproval asks the user before signing evt. High-impact kinds always
// prompt one-shot (Remember=false) even if the napp has a blanket PermSign
// allow rule, while still honoring an explicit deny rule.
func askSignApproval(ci *Instance, evt nostr.Event) bool {
	title := "sign " + aKind(evt.Kind, "event")
	if !isHighImpactSignKind(evt.Kind) {
		return askApprovalFor(ci, PermSign, title, func() PromptBody {
			return describeEvent(evt).body(".", nil)
		}).OK
	}
	name := "A napp"
	nappID := ""
	if ci != nil {
		nappID = ci.napp.ID
		if ci.napp.Label() != "" {
			name = ci.napp.Label()
		}
	}
	if rule, ok := lookupRule(RuleKey{Napp: nappID, Permission: PermSign}); ok && !rule.Decision.granted() {
		return false
	}
	p := newPrompt(name, name+" wants to "+title, describeEvent(evt).body(".", nil), nil)
	p.Remember = false
	if ci != nil {
		p.Instance = ci.instance
	}
	log.Info().Str("napp", name).Int("kind", int(evt.Kind)).Msg("asking one-shot approval for high-impact sign")
	enqueuePrompt(p)
	return p.wait().OK
}

// maxPublishPTags caps the unique p/P pubkeys whose inbox relays publishTargets
// resolves before a publish prompt renders.
const maxPublishPTags = 25

// bounds for nostrdb.query: a napp cannot dump the whole local store into
// one call's heap, filters, or pagination
const (
	maxQueryFilters     = 32
	maxQueryPerFilter   = 2000
	maxQueryTotalEvents = 5000
)

func bridgeRPC(ci *Instance) func(string, string) (any, error) {
	return func(method string, params string) (any, error) {
		log.Debug().Str("method", method).Str("instance", ci.instance).Msg("bridge rpc call")

		switch method {
		// ─── window.nostr ────────────────────────────────────────
		case "getPublicKey":
			// answers from the cached account key and never prompts
			k, pkCached := currentKeyer()
			if k == nil {
				return "", errors.New("not logged in")
			}
			if pkCached != (nostr.PubKey{}) {
				return pkCached.Hex(), nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			pk, err := k.GetPublicKey(ctx)
			if err != nil {
				return "", err
			}
			return pk.Hex(), nil

		case "signEvent":
			k, pk := currentKeyer()
			if k == nil {
				return nil, errors.New("not logged in")
			}
			var evt nostr.Event
			if err := json.Unmarshal([]byte(params), &evt); err != nil {
				return nil, err
			}
			// a napp never chooses the signing pubkey, and an unsigned
			// template gets the current time (the WASM.md contract)
			evt.PubKey = pk
			if evt.CreatedAt == 0 {
				evt.CreatedAt = nostr.Now()
			}
			if !askSignApproval(ci, evt) {
				return nil, errors.New("denied by the user")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := k.SignEvent(ctx, &evt); err != nil {
				return nil, keyerErr(err)
			}
			return evt, nil

		case "nip04.encrypt", "nip04.decrypt", "nip44.encrypt", "nip44.decrypt":
			k, _ := currentKeyer()
			if k == nil {
				return "", errors.New("not logged in")
			}
			var p struct {
				Pubkey     string `json:"pubkey"`
				Plaintext  string `json:"plaintext"`
				Ciphertext string `json:"ciphertext"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return "", err
			}
			pk, err := nostr.PubKeyFromHex(p.Pubkey)
			if err != nil {
				return "", err
			}
			encrypting := strings.HasSuffix(method, ".encrypt")
			verb := "decrypt a message with your key"
			perm := PermDecrypt
			payload := preview(p.Ciphertext, 120)
			if encrypting {
				verb = "encrypt a message with your key"
				perm = PermEncrypt
				payload = preview(p.Plaintext, 120)
			}
			if !askApproval(ci, perm, verb, PromptBody{
				Detail: "Counterparty " + nip19.EncodeNpub(pk) + " (" + strings.SplitN(method, ".", 2)[0] + ").",
				Code:   payload,
			}) {
				return "", errors.New("denied by the user")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			switch method {
			case "nip04.encrypt":
				res, err := k.Nip04Encrypt(ctx, p.Plaintext, pk)
				return res, keyerErr(err)
			case "nip04.decrypt":
				res, err := k.Nip04Decrypt(ctx, p.Ciphertext, pk)
				return res, keyerErr(err)
			case "nip44.encrypt":
				res, err := k.Encrypt(ctx, p.Plaintext, pk)
				return res, keyerErr(err)
			default:
				res, err := k.Decrypt(ctx, p.Ciphertext, pk)
				return res, keyerErr(err)
			}

		// ─── window.nostrdb ──────────────────────────────────────
		case "nostrdb.add":
			var p struct {
				Event nostr.Event `json:"event"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return false, err
			}
			// the store is shared with the launcher and every napp: only
			// real events go in, or a napp could plant lists in anyone's name
			if !p.Event.CheckID() || !p.Event.VerifySignature() {
				return false, errors.New("invalid event id or signature")
			}
			return saveEvent(p.Event)

		case "nostrdb.query":
			var p struct {
				Filters json.RawMessage `json:"filters"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			filters, err := parseFilters(p.Filters)
			if err != nil {
				return nil, err
			}
			if len(filters) > maxQueryFilters {
				return nil, fmt.Errorf("too many filters (max %d)", maxQueryFilters)
			}
			out := []nostr.Event{}

			for _, f := range filters {
				maxLimit := f.Limit
				if maxLimit <= 0 {
					maxLimit = 500
				}
				if maxLimit > maxQueryPerFilter {
					maxLimit = maxQueryPerFilter
				}
				room := maxQueryTotalEvents - len(out)
				if room <= 0 {
					break
				}
				if maxLimit > room {
					maxLimit = room
				}
				for evt := range sys.Store.QueryEvents(f, maxLimit) {
					out = append(out, evt)
				}
			}
			return out, nil

		case "nostrdb.count":
			var p struct {
				Filters json.RawMessage `json:"filters"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return 0, err
			}
			filters, err := parseFilters(p.Filters)
			if err != nil {
				return 0, err
			}

			acc := uint32(0)
			for _, f := range filters {
				c, err := sys.Store.CountEvents(f)
				if err != nil {
					continue
				}
				acc += c
			}

			return acc, nil

		case "nostrdb.event":
			var p struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			id, err := nostr.IDFromHex(p.ID)
			if err != nil {
				return nil, nil
			}
			for evt := range sys.Store.QueryEvents(nostr.Filter{IDs: []nostr.ID{id}}, 1) {
				return evt, nil
			}
			return nil, nil

		case "nostrdb.remove":
			var p struct {
				IDs []string `json:"ids"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			// the store is shared with the launcher and every napp: deleting
			// from it is the one destructive write, so it asks like the
			// other sensitive calls do
			if len(p.IDs) == 0 {
				return []string{}, nil
			}
			if !askApproval(ci, PermDeleteEvents,
				"delete "+strconv.Itoa(len(p.IDs))+" event(s) from your local database",
				PromptBody{Detail: "Removed events stay gone from this device (relays keep their own copies)."}) {
				return nil, errors.New("denied by the user")
			}
			removed := []string{}
			for _, raw := range p.IDs {
				id, err := nostr.IDFromHex(strings.TrimSpace(raw))
				if err != nil {
					continue
				}
				if err := sys.Store.DeleteEvent(id); err == nil {
					removed = append(removed, id.Hex())
				}
			}
			return removed, nil

		case "nostrdb.replaceable":
			var p struct {
				Kind       int    `json:"kind"`
				Author     string `json:"author"`
				Identifier string `json:"identifier"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			pk, err := nostr.PubKeyFromHex(p.Author)
			if err != nil {
				return nil, nil
			}
			f := nostr.Filter{
				Kinds:   []nostr.Kind{nostr.Kind(p.Kind)},
				Authors: []nostr.PubKey{pk},
			}
			if p.Identifier != "" {
				f.Tags = nostr.TagMap{"d": []string{p.Identifier}}
			}
			var newest *nostr.Event
			for evt := range sys.Store.QueryEvents(f, 10) {
				if newest == nil || evt.CreatedAt > newest.CreatedAt {
					e := evt
					newest = &e
				}
			}
			if newest == nil {
				return nil, nil
			}
			return *newest, nil

		// ─── actions ─────────────────────────────────────────────
		case "napp.action":
			var p struct {
				Name    string          `json:"name"`
				Payload json.RawMessage `json:"payload"`
				Options actionOptions   `json:"options"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			// no deadline: the handler may be the user typing a note, and the
			// dispatch ends anyway when its window answers or closes, or when
			// the caller's own window closes and nobody is left to answer to
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				select {
				case <-ci.gone:
					cancel()
				case <-ctx.Done():
				}
			}()
			return runNappAction(ctx, ci, p.Name, p.Payload, p.Options)

		case "napp.registerAction":
			var p struct {
				Pattern string `json:"pattern"`
				Idx     *int   `json:"idx"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			if p.Pattern == "" {
				return nil, errors.New("pattern required")
			}
			idx := -1
			if p.Idx != nil {
				idx = *p.Idx
			}
			ci.registerAction(p.Pattern, idx)
			return nil, nil

		case "napp.dispatchResult":
			var p struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  string          `json:"error"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			ci.settleDispatch(p.ID, p.Result, p.Error)
			return nil, nil

		case "napp.history":
			// the napp's history changed (bridge.js keeps it): the window's
			// actions from now on, what a reopen replays and a bundle carries
			var p struct {
				Actions []struct {
					Name    string          `json:"name"`
					Payload json.RawMessage `json:"payload"`
				} `json:"actions"`
				Ahead int `json:"ahead"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			reqs := make([]*actionRequest, len(p.Actions))
			for i, a := range p.Actions {
				reqs[i] = &actionRequest{name: a.Name, payload: a.Payload}
			}
			ci.setHistory(reqs, p.Ahead)
			return nil, nil

		case "napp.log":
			// one printable line of a napp's own report, the way nostrapps
			// takes it: {message} from bridge.js, or a bare string
			var p struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				json.Unmarshal([]byte(params), &p.Message)
			}
			line := preview(p.Message, 400)
			if line == "" {
				return false, nil
			}
			log.Info().Str("napp", ci.napp.ID).Str("instance", ci.instance).Msg(line)
			return true, nil

		case "napp.close":
			log.Info().Str("instance", ci.instance).Msg("napp asked to close its window")
			ci.send(WireMsg{T: "close"})
			return nil, nil

		case "napp.link":
			var url string
			if err := json.Unmarshal([]byte(params), &url); err != nil {
				var p struct {
					URL string `json:"url"`
				}
				if err := json.Unmarshal([]byte(params), &p); err != nil {
					return nil, err
				}
				url = p.URL
			}
			// an explicit deny rule wins before anything else — including
			// the image-preview branch, which fetches the url from the
			// launcher process (a napp the user denied must not be able to
			// beacon through it)
			if rule, ok := lookupRule(RuleKey{Napp: ci.napp.ID, Permission: PermOpenLink}); ok && !rule.Decision.granted() {
				return nil, errors.New("denied by the user")
			}
			if isImageURL(url) {
				// opening every link without asking takes images too, past
				// the napp's own window
				if OpenLinks() == LinksAll {
					return nil, openExternalLink(url)
				}
				return nil, showImage(ci, url)
			}
			if !askApproval(ci, PermOpenLink, "open a link in your browser", PromptBody{Code: preview(url, 200)}) {
				return nil, errors.New("denied by the user")
			}
			return nil, openExternalLink(url)

		// ─── store subscriptions and sync ───────────────────────
		case "nostrdb.subscribe":
			var p struct {
				Filters    json.RawMessage `json:"filters"`
				CallbackID int             `json:"callbackId"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			filters, err := parseFilters(p.Filters)
			if err != nil {
				return nil, err
			}
			if len(filters) == 0 {
				return nil, errors.New("subscribe: invalid filter")
			}
			ctx, err := ci.trackSub(p.CallbackID)
			if err != nil {
				return nil, err
			}
			startStoreSub(ctx, ci, p.CallbackID, filters)
			return nil, nil

		case "napp.sync":
			var p syncParams
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			if sys == nil {
				return syncResult{Error: "no nostr system"}, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			return runSync(ctx, p), nil

		case "napp.outbox":
			var p outboxParams
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			ctx, terr := ci.trackSub(p.CallbackID)
			if terr != nil {
				return nil, terr
			}
			if err := startOutboxSubscription(ctx, ci, p); err != nil {
				ci.untrackSub(p.CallbackID)
				return nil, err
			}
			return nil, nil

		case "napp.subscribe":
			var p subscribeParams
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			ctx, terr := ci.trackSub(p.CallbackID)
			if terr != nil {
				return nil, terr
			}
			if err := startSubscription(ctx, ci, p); err != nil {
				ci.untrackSub(p.CallbackID)
				return nil, err
			}
			return nil, nil

		// a store subscription is closed the same way a relay one is
		case "nostrdb.unsubscribe", "napp.unsubscribe":
			var p struct {
				CallbackID int `json:"callbackId"`
			}
			json.Unmarshal([]byte(params), &p)
			ci.untrackSub(p.CallbackID)
			return nil, nil

		// ─── NIP-51 lists ────────────────────────────────────────
		case "napp.loadRelayList":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadRelayList(ctx, pk)
			}, emptyListResult())
		case "napp.loadFollowsList":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadFollowsList(ctx, pk)
			}, emptyListResult())
		case "napp.loadMuteList":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadMuteList(ctx, pk)
			}, emptyListResult())
		case "napp.loadBookmarks":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadBookmarks(ctx, pk)
			}, emptyListResult())
		case "napp.loadPins":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadPins(ctx, pk)
			}, emptyListResult())
		case "napp.loadBlossomServers":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadBlossomServers(ctx, pk)
			}, emptyListResult())
		case "napp.loadEmojis":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadEmojis(ctx, pk)
			}, emptyListResult())
		case "napp.loadFavoriteRelays":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadFavoriteRelays(ctx, pk)
			}, emptyListResult())
		case "napp.loadBlockedRelays":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadBlockedRelays(ctx, pk)
			}, emptyListResult())
		case "napp.loadSearchRelays":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadSearchRelays(ctx, pk)
			}, emptyListResult())
		case "napp.loadDmRelays":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadDmRelays(ctx, pk)
			}, emptyListResult())
		case "napp.loadWikiAuthors":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadWikiAuthors(ctx, pk)
			}, emptyListResult())
		case "napp.loadWikiRelays":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadWikiRelays(ctx, pk)
			}, emptyListResult())
		case "napp.loadFavoriteFollowSets":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadFavoriteFollowSets(ctx, pk)
			}, emptyListResult())
		case "napp.loadFavoriteScrolls":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadFavoriteScrolls(ctx, pk)
			}, emptyListResult())
		case "napp.loadProfileBadges":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadProfileBadges(ctx, pk)
			}, emptyListResult())
		case "napp.loadSimpleGroups":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadSimpleGroups(ctx, pk)
			}, emptyListResult())
		case "napp.loadGitAuthors":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadGitAuthors(ctx, pk)
			}, emptyListResult())
		case "napp.loadGitRepositories":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadGitRepositories(ctx, pk)
			}, emptyListResult())
		case "napp.loadMediaFollows":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadMediaFollows(ctx, pk)
			}, emptyListResult())
		case "napp.loadFavoritePodcasts":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadFavoritePodcasts(ctx, pk)
			}, emptyListResult())
		case "napp.loadAuthoredPodcasts":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadAuthoredPodcasts(ctx, pk)
			}, emptyListResult())

		// ─── composite list+set helpers ──────────────────────────
		case "napp.fetchFavoriteRelaysWithSets":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return fetchFavoriteRelaysWithSets(ctx, pk)
			}, []any{})
		case "napp.fetchEmojisWithSets":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return fetchEmojisWithSets(ctx, pk)
			}, []any{})
		case "napp.fetchFavoriteFollowSetsWithSets":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return fetchFavoriteFollowSetsWithSets(ctx, pk)
			}, []any{})
		case "napp.fetchInstalledSlashCommands":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return fetchInstalledSlashCommands(ctx, pk)
			}, []any{})

		// ─── addressable sets ────────────────────────────────────
		case "napp.loadFollowSets":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadFollowSets(ctx, pk)
			}, map[string]any{})
		case "napp.loadRelaySets":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadRelaySets(ctx, pk)
			}, map[string]any{})
		case "napp.loadEmojiSets":
			return listCall(params, func(ctx context.Context, pk nostr.PubKey) any {
				return loadEmojiSets(ctx, pk)
			}, map[string]any{})

		// ─── relay info ──────────────────────────────────────────
		case "napp.loadRelayInfo":
			var url string
			if err := json.Unmarshal([]byte(params), &url); err != nil {
				var p struct {
					URL string `json:"url"`
				}
				if err := json.Unmarshal([]byte(params), &p); err != nil {
					return nil, nil
				}
				url = p.URL
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			return loadRelayInfo(ctx, url), nil

		// ─── profile metadata + search ───────────────────────────
		case "napp.loadNostrUser":
			if sys == nil {
				return nil, errors.New("system not ready")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var input string
			var relays []string
			if err := json.Unmarshal([]byte(params), &input); err != nil {
				var req struct {
					Pubkey string   `json:"pubkey"`
					Relays []string `json:"relays"`
				}
				if err := json.Unmarshal([]byte(params), &req); err != nil {
					return nil, errors.New("invalid request")
				}
				input, relays = req.Pubkey, req.Relays
			}
			return loadNostrUser(ctx, input, relays)

		case "napp.searchUserLocal":
			var term string
			json.Unmarshal([]byte(params), &term)
			return searchUserLocal(term), nil

		case "napp.searchUser":
			var term string
			json.Unmarshal([]byte(params), &term)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return searchUser(ctx, term), nil

		// ─── event fetching ──────────────────────────────────────
		case "napp.loadEvent":
			var p struct {
				Code   json.RawMessage `json:"code"`
				Relays []string        `json:"relays"`
				Author string          `json:"author"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			evt := loadEvent(ctx, p.Code, p.Relays, p.Author)
			if evt == nil {
				return nil, nil
			}
			return *evt, nil

		case "napp.loadEvents":
			var ids []string
			if err := json.Unmarshal([]byte(params), &ids); err != nil {
				var p struct {
					IDs []string `json:"ids"`
				}
				if err := json.Unmarshal([]byte(params), &p); err != nil {
					return []nostr.Event{}, nil
				}
				ids = p.IDs
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			events := loadEventsByID(ctx, ids)
			if events == nil {
				events = []nostr.Event{}
			}
			return events, nil

		case "napp.verifyEvent":
			var evt nostr.Event
			if err := json.Unmarshal([]byte(params), &evt); err != nil {
				return false, nil
			}
			return evt.CheckID() && evt.VerifySignature(), nil

		// ─── throwaway keys ──────────────────────────────────────
		// env.d.ts describes these as running inside the napp's own frame,
		// but a webview here has no crypto companion to import: they run in
		// the host instead. The user's identity is still never involved, so
		// there's no prompt.
		case "napp.generateKey":
			sk := nostr.Generate()
			return map[string]any{"sk": sk.Hex(), "pk": sk.Public().Hex()}, nil

		case "napp.signWithKey":
			var p struct {
				Event nostr.Event `json:"event"`
				SK    string      `json:"sk"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			sk, err := nostr.SecretKeyFromHex(strings.TrimSpace(p.SK))
			if err != nil {
				return nil, errors.New("invalid secret key")
			}
			if p.Event.CreatedAt == 0 {
				p.Event.CreatedAt = nostr.Now()
			}
			if err := p.Event.Sign(sk); err != nil {
				return nil, err
			}
			return p.Event, nil

		// ─── files + clipboard ───────────────────────────────────
		case "napp.saveFile":
			var p struct {
				Name string `json:"name"`
				Data string `json:"data"` // base64
				Type string `json:"type"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			estBytes := base64.StdEncoding.DecodedLen(len(p.Data))
			if estBytes > maxSaveFileBytes {
				return nil, fmt.Errorf("file exceeds the %dMB save limit", maxSaveFileBytes>>20)
			}
			name := SanitizeFilename(p.Name)
			if !askApproval(ci, PermSaveFile, "save a file to your disk",
				PromptBody{Detail: fmt.Sprintf("“%s” (~%d KB) goes to %s.", name, (estBytes+1023)/1024, host.SaveFileTarget())}) {
				return nil, errors.New("denied by the user")
			}
			return saveFileForNapp(p.Name, p.Data)

		case "napp.copyText":
			var p struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			if len(p.Text) > maxCopyChars {
				return nil, errors.New("text is too long to copy")
			}
			if !askApproval(ci, PermCopyText, "copy text to your clipboard",
				PromptBody{Detail: strconv.Itoa(len(p.Text)) + " characters.", Code: preview(p.Text, 120)}) {
				return nil, errors.New("denied by the user")
			}
			return copyTextForNapp(p.Text)

		// ─── dev ─────────────────────────────────────────────────
		case "napp.dev.installLocal":
			var p struct {
				Files []installLocalFile `json:"files"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			return installLocalForNapp(ci, p.Files)

		// ─── localStorage ────────────────────────────────────
		// The webviews can't use their native localStorage: on desktop
		// every window is a fresh origin (127.0.0.1 with a random port),
		// on Android every window is its own origin (per-instance host).
		// So bridge.js shadows window.localStorage with a synchronous
		// shim seeded from window.__nappStorage, and every mutation comes
		// back here to be merged into the per-nappId JSON file.
		case "napp.storageSet":
			var p struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			if err := storageSet(ci.napp.ID, p.Key, p.Value); err != nil {
				return nil, err
			}
			broadcastStorage(ci.napp.ID, ci.instance, "set", p.Key, p.Value)
			return nil, nil

		case "napp.storageRemove":
			var p struct {
				Key string `json:"key"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			if storageRemove(ci.napp.ID, p.Key) {
				broadcastStorage(ci.napp.ID, ci.instance, "remove", p.Key, "")
			}
			return nil, nil

		case "napp.storageClear":
			if storageClear(ci.napp.ID) {
				broadcastStorage(ci.napp.ID, ci.instance, "clear", "", "")
			}
			return nil, nil

		// ─── publishing ──────────────────────────────────────────
		case "napp.publish":
			var p struct {
				Event  nostr.Event `json:"event"`
				Relays []string    `json:"relays"`
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, err
			}
			return publishEvent(ci, p.Event, p.Relays)

		default:
			log.Warn().Str("method", method).Msg("unsupported rpc method")
			return nil, fmt.Errorf("unsupported method: %s", method)
		}
	}
}

// parseFilters accepts one filter or an array of them, as nostrdb does.
func parseFilters(raw json.RawMessage) ([]nostr.Filter, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var filters []nostr.Filter
		if err := json.Unmarshal(raw, &filters); err != nil {
			return nil, err
		}
		return filters, nil
	}
	var filter nostr.Filter
	if err := json.Unmarshal(raw, &filter); err != nil {
		return nil, err
	}
	return []nostr.Filter{filter}, nil
}

// nip51ListKind marks events addressed to their author's relays, not to the
// inbox relays of people referenced by their p-tags.
func nip51ListKind(kind nostr.Kind) bool {
	switch kind {
	case 3,
		10000, 10001, 10002, 10003, 10004, 10005, 10006, 10007, 10008, 10009,
		10011, 10012, 10013, 10015, 10017, 10018, 10020, 10030, 10050, 10054,
		10063, 10064, 10101, 10102,
		30000, 30001, 30002, 30003, 30004, 30005, 30006, 30007, 30008, 30015,
		30030, 30063, 30267, 31924, 39089, 39092:
		return true
	default:
		return false
	}
}

// publishTargets is where an event goes when the napp didn't say: the
// author's write relays, plus the inbox relays of everyone p-tagged, plus —
// for a relay list — the indexers that are supposed to carry it.
func publishTargets(ctx context.Context, evt nostr.Event, requested []string) []string {
	targets := make([]string, 0, 8)

	for _, url := range requested {
		targets = append(targets, url)
	}
	if len(targets) > 0 {
		return targets
	}

	for _, url := range sys.FetchWriteRelays(ctx, evt.PubKey) {
		targets = append(targets, url)
	}

	if !nip51ListKind(evt.Kind) {
		// unique-pubkey cap: a hostile event can pack thousands of p tags,
		// and each one triggers outbound relay-list lookups before the
		// publish prompt even renders
		seen := make(map[nostr.PubKey]struct{}, maxPublishPTags)
		for _, key := range []string{"p", "P"} {
			for tag := range evt.Tags.FindAll(key) {
				if len(tag) < 2 {
					continue
				}
				pk, err := nostr.PubKeyFromHex(tag[1])
				if err != nil {
					continue
				}
				if _, dup := seen[pk]; dup {
					continue
				}
				if len(seen) >= maxPublishPTags {
					log.Warn().Int("cap", maxPublishPTags).Msg("p-tag fanout capped in publishTargets")
					return targets
				}
				seen[pk] = struct{}{}
				for _, url := range sys.FetchInboxRelays(ctx, pk, 3) {
					targets = append(targets, url)
				}
			}
		}
	}

	if evt.Kind == 10002 {
		targets = append(targets, sys.RelayListRelays.URLs...)
	}

	return targets
}

// publishEvent stores the event locally, asks the user, publishes and reports
// per-relay outcomes in the PublishResult shape from env.d.ts.
func publishEvent(ci *Instance, evt nostr.Event, requested []string) (any, error) {
	if sys == nil {
		return nil, errors.New("system not ready")
	}
	// stored locally (and trusted by every list lookup) before relays get to
	// reject it: a forged event must not get that far
	if !evt.CheckID() || !evt.VerifySignature() {
		return nil, errors.New("invalid event id or signature")
	}

	targetsCtx, cancelTargets := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelTargets()

	log.Println("gathering targets")

	targets := publishTargets(targetsCtx, evt, requested)
	if len(targets) == 0 {
		return nil, errors.New("no relays to publish to")
	}

	log.Println("gathered targets: ", targets)

	// the relays come a row each, to be unticked by the user, so the line
	// above them doesn't count them
	answer := askApprovalFor(ci, PermPublish, "publish "+aKind(evt.Kind, "event"), func() PromptBody {
		return describeEvent(evt).body(", to these relays:", stripSchemes(targets))
	})
	if !answer.OK {
		return nil, errors.New("denied by the user")
	}
	if targets = answer.kept(targets); len(targets) == 0 {
		return nil, errors.New("no relays chosen by the user")
	}

	// keep it locally first, so the napp can query it back right away
	if _, err := saveEvent(evt); err != nil {
		log.Warn().Err(err).Msg("failed to store published event locally")
	}
	// and let the load* caches know they're stale for this kind+author
	invalidateList(evt.Kind, evt.PubKey)

	log.Info().Uint16("kind", uint16(evt.Kind)).Strs("relays", targets).Msg("publishing event")

	// the approval prompt may have taken a while: publishing gets its own
	// deadline rather than whatever is left of the one for gathering targets
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	relayResults := make(map[string]any, len(targets))
	published, failed := 0, 0
	for res := range publishToRelays(ctx, targets, evt) {
		if res.Error != nil {
			failed++
			relayResults[res.RelayURL] = map[string]any{"ok": false, "error": res.Error.Error()}
			log.Warn().Str("relay", res.RelayURL).Err(res.Error).Msg("publish failed")
			continue
		}
		published++
		relayResults[res.RelayURL] = map[string]any{"ok": true}
		log.Debug().Str("relay", res.RelayURL).Msg("publish succeeded")
	}

	return map[string]any{
		"relays":    relayResults,
		"published": published,
		"failed":    failed,
	}, nil
}

func stripSchemes(urls []string) []string {
	out := make([]string, 0, len(urls))
	for _, u := range urls {
		trimmed := strings.TrimSuffix(u, "/")
		// a ws:// target ships the event (and any NIP-42 auth signature)
		// in cleartext: the prompt must say so instead of hiding the scheme
		if strings.HasPrefix(trimmed, "ws://") {
			out = append(out, trimmed+" (unencrypted)")
			continue
		}
		out = append(out, strings.TrimPrefix(trimmed, "wss://"))
	}
	return out
}
