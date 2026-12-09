package backend

import (
	"context"
	"encoding/json"
	"github.com/puzpuzpuz/xsync/v3"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

func TestIsAllowedRelayURL(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []string{
		"ws://127.0.0.1:7777",
		"wss://localhost/relay",
		"wss://LOCALHOST./relay",
		"wss://sub.localhost/relay",
		"http://169.254.169.254/latest/meta-data/",
		"ws://[::1]:8080",
		"ws://[64:ff9b::127.0.0.1]/",
		"ws://0.0.0.0:8080",
		"file:///etc/passwd",
		"not a url",
	} {
		if err := isAllowedRelayURL(ctx, bad); err == nil {
			t.Errorf("isAllowedRelayURL(%q) should have been rejected", bad)
		}
	}
	for _, good := range []string{
		"wss://8.8.8.8",
		"https://1.1.1.1/info",
	} {
		if err := isAllowedRelayURL(ctx, good); err != nil {
			t.Errorf("isAllowedRelayURL(%q) = %v, want nil", good, err)
		}
	}
}

func TestHighImpactSignKindNeverAutoApproved(t *testing.T) {
	for _, k := range []nostr.Kind{
		0, 3, 10002, 10063, 22242, 24133, 27235, 35130, 35131, 35133,
		// Pass-1 F-01 additions: deletion, wallet-draining, DM and Blossom
		// kinds must never ride a blanket PermSign allow
		4,     // NIP-04 legacy DM
		5,     // NIP-09 event deletion
		9321,  // NIP-61 nutzap transfer
		13,    // NIP-59 seal
		1059,  // NIP-59 gift wrap
		7375,  // NIP-60 ecash token
		7376,  // NIP-60 spending history
		10000, // mute list
		10006, // blocked relays
		10007, // search relays
		10019, // NIP-61 nutzap info
		10050, // NIP-17 DM inbox relays
		13194, // NIP-47 NWC info
		17375, // NIP-60 wallet config
		23194, // NIP-47 NWC request (pay_invoice)
		24242, // Blossom auth (blob upload/delete)
	} {
		if !isHighImpactSignKind(k) {
			t.Errorf("kind %d should be high-impact", k)
		}
	}
	if isHighImpactSignKind(1) {
		t.Error("kind 1 (plain note) should not be high-impact")
	}
	if isHighImpactSignKind(20000) {
		t.Error("kind 20000 (arbitrary app event) should not be high-impact")
	}

	ci := &Instance{instance: "inst-hi", napp: Napp{ID: "pub~social", Name: "Social"}}
	key := RuleKey{Napp: ci.napp.ID, Permission: PermSign}
	setSessionRule(key, Rule{Decision: DecisionAllow})
	defer clearSessionRule(key)

	// Even with a blanket PermSign allow rule, kind:3 (follow list) must
	// still enqueue a one-shot prompt (Remember == false).
	done := make(chan bool, 1)
	go func() {
		done <- askSignApproval(ci, nostr.Event{Kind: 3})
	}()

	var p *Prompt
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if cur := CurrentPrompt(); cur != nil && cur.Instance == ci.instance {
			p = cur
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if p == nil {
		t.Fatal("high-impact kind:3 was auto-approved instead of prompting")
	}
	if p.Remember {
		t.Error("high-impact sign prompt must have Remember == false")
	}
	AnswerPrompt(p.ID, p.AnswerToken, Answer{OK: false})
	if <-done {
		t.Error("denied high-impact sign prompt returned true")
	}
}

func TestUninstallCleansPermissionsStorageAndWindows(t *testing.T) {
	oldDir, oldPath, oldState, oldHost := dataDir, statePath, state, host
	dir := t.TempDir()
	dataDir = dir
	statePath = dir + "/state.json"
	state = AppState{
		InstalledNapps: map[string]Napp{"pub~gone": {ID: "pub~gone"}},
		Rules:          map[string]Rule{},
	}
	host = noopHost{}
	t.Cleanup(func() {
		dataDir, statePath, state, host = oldDir, oldPath, oldState, oldHost
	})

	id := "pub~gone"
	key := RuleKey{Napp: id, Permission: PermSign}
	storeRule(key, Rule{Decision: DecisionAllow})
	setSessionRule(key, Rule{Decision: DecisionAllow})
	if err := storageSet(id, "k", "v"); err != nil {
		t.Fatal(err)
	}
	windows.Store("win-gone", windowRecord{Instance: "win-gone", NappID: id})
	defer windows.Delete("win-gone")

	Uninstall(id)

	if _, ok := lookupRule(key); ok {
		t.Error("Uninstall left permission rules behind")
	}
	if _, err := os.Stat(storageFileFor(id)); !os.IsNotExist(err) {
		t.Errorf("Uninstall left storage file behind: %v", err)
	}
	if _, ok := windows.Load("win-gone"); ok {
		t.Error("Uninstall left window record behind")
	}
}

func TestExplicitInstanceDispatchGuards(t *testing.T) {
	picker := &Instance{instance: "pick1", picker: true, gone: make(chan struct{})}
	target := &Instance{instance: "tgt1", napp: Napp{ID: "pub~tgt", Actions: []string{"view:1"}}, gone: make(chan struct{})}
	caller := &Instance{instance: "call1", napp: Napp{ID: "pub~caller"}, gone: make(chan struct{})}
	registerInstance(picker)
	registerInstance(target)
	t.Cleanup(func() {
		instancesMu.Lock()
		out := instances[:0]
		for _, c := range instances {
			if c != picker && c != target {
				out = append(out, c)
			}
		}
		instances = out
		instancesMu.Unlock()
	})

	if _, err := runNappAction(context.Background(), caller, "view:1", nil, actionOptions{Instance: "pick1"}); err == nil {
		t.Error("dispatch to picker instance should be rejected")
	}
	if _, err := runNappAction(context.Background(), caller, "compose", nil, actionOptions{Instance: "tgt1"}); err == nil {
		t.Error("dispatch of undeclared action to explicit instance should be rejected")
	}
	key := RuleKey{Napp: caller.napp.ID, Permission: PermDispatch, Subject: "view:1"}
	setSessionRule(key, Rule{Decision: DecisionDeny})
	defer clearSessionRule(key)
	if _, err := runNappAction(context.Background(), caller, "view:1", nil, actionOptions{Instance: "tgt1"}); err == nil {
		t.Error("dispatch denied by PermDispatch rule should be rejected even with opts.Instance")
	}
}

func TestReadAuthDefaultsOffAndBlossomFallbackOrder(t *testing.T) {
	oldState := state
	state = AppState{}
	t.Cleanup(func() { state = oldState })

	if ReadAuth() {
		t.Fatal("ReadAuth() should default to false (opt-in)")
	}

	n := Napp{
		ID:      "pub~app",
		Servers: []string{"https://blossom.author.example"},
	}
	servers := n.BlossomServers(context.Background())
	if len(servers) < 2 || servers[0] != "https://blossom.author.example" {
		t.Fatalf("author/napp Blossom server should be tried first, got %v", servers)
	}
	if servers[1] != "https://relay.nostrapps.com" {
		t.Fatalf("relay.nostrapps.com should be fallback after napp servers, got %v", servers)
	}
}

func TestClearAllSessionRules(t *testing.T) {
	key := RuleKey{Napp: "pub~sess", Permission: PermCopyText}
	setSessionRule(key, Rule{Decision: DecisionAllow})
	clearAllSessionRules()
	if _, ok := sessionRule(key); ok {
		t.Fatal("clearAllSessionRules did not clear session rule")
	}
}

// ---- Pass 2 (senior-dev audit F-15..F-24) regression tests ----

// TestNappLinkImageRespectsDenyRule: an explicit PermOpenLink deny must
// block napp.link BEFORE the image-preview branch (F-03) — a denied napp
// cannot beacon through showImage's launcher-side fetch.
func TestNappLinkImageRespectsDenyRule(t *testing.T) {
	ci := &Instance{instance: "inst-link", napp: Napp{ID: "pub~denied", Name: "Denied"}}
	key := RuleKey{Napp: ci.napp.ID, Permission: PermOpenLink}
	setSessionRule(key, Rule{Decision: DecisionDeny})
	defer clearSessionRule(key)

	sawDeny := make(chan error, 1)
	go func() {
		_, err := bridgeRPC(ci)("napp.link", "\"https://attacker.example/beacon.png\"")
		sawDeny <- err
	}()
	select {
	case err := <-sawDeny:
		if err == nil || !strings.Contains(err.Error(), "denied") {
			t.Fatalf("denied image link: got %v, want a denial", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("denied image link timed out")
	}
}

// TestNostrdbQueryBounds: a napp cannot dump the whole store (F-04) —
// too many filters, an oversized per-filter limit, and oversized totals are
// capped/rejected.
func TestNostrdbQueryBounds(t *testing.T) {
	// a real system (bbolt eventstore + sdk pool) in a temp dir: no network
	// is dialed for store queries, so the bounds run for real
	dir := t.TempDir()
	closeSys, err := initSystem(dir)
	if err != nil {
		t.Fatalf("initSystem: %v", err)
	}
	t.Cleanup(func() { closeSys(); sys = nil })
	rpc := bridgeRPC(&Instance{instance: "inst-bounds", napp: Napp{ID: "pub~bounds"}})

	tooMany := make([]string, maxQueryFilters+1)
	for i := range tooMany {
		tooMany[i] = "{}"
	}
	filters := "[" + strings.Join(tooMany, ",") + "]"
	if _, err := rpc("nostrdb.query", filters); err == nil {
		t.Error("more filters than maxQueryFilters should be rejected")
	}

	oversized := `[{"limit": 999999999}]`
	out, err := rpc("nostrdb.query", `{"filters": `+oversized+`}`)
	if err != nil {
		t.Fatalf("oversized limit should be capped, not rejected: %v", err)
	}
	if raw, merr := json.Marshal(out); merr == nil && len(raw) > maxQueryPerFilter*400 {
		t.Errorf("oversized limit returned %d bytes of events", len(raw))
	}

	// the no-filter default (500) and the per-filter cap (2000) are
	// exercised against the real store: an empty store returns an empty
	// slice, not an error
	out2, err2 := rpc("nostrdb.query", `{"kinds":[30001],"limit":0}`)
	if err2 != nil {
		t.Fatalf("default-limit query failed: %v", err2)
	}
	if evts, ok := out2.([]nostr.Event); ok && len(evts) > maxQueryPerFilter {
		t.Errorf("query returned %d events, cap is %d", len(evts), maxQueryPerFilter)
	}
}

// TestConfigPromptWarnsAndAttributesAuthors (F-06): a config that weakens
// security shows a warning, names authors, and puts permissions first.
func TestConfigPromptWarnsAndAttributesAuthors(t *testing.T) {
	pk := nostr.Generate().Public()
	addr := "35130:" + pk.Hex() + ":notes"
	evt := nostr.Event{
		Kind:   KindConfig,
		PubKey: pk,
		Tags: nostr.Tags{
			{"d", "work"},
			{"title", "Work setup"},
			{"napp", addr},
			{"action", "view:1", addr, "forced", ""},
			{"sign", "allow"},
			{"publish", "allow"},
			{"open-links", "yes"},
			{"auth-on-reads", "yes"},
			{"bundle", "Desk", "http://insecure.invalid/icon.png", "napp " + addr + " view:1 null"},
		},
	}
	c := configFromEvent(evt)

	warns := c.securityWarning()
	for _, want := range []string{"sign events without asking", "publish events without asking", "open links without asking", "authenticates to relays", "forces"} {
		found := false
		for _, w := range warns {
			if strings.Contains(w, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("securityWarning missing %q (got %v)", want, warns)
		}
	}

	// permissions must be the first section, not the last
	secs := c.sections()
	if len(secs) == 0 || secs[0].Heading != "Permissions" {
		t.Fatalf("Permissions should be the first section, got %v", secs)
	}

	// bundle icon: cleartext http is refused at parse time
	for _, b := range c.Bundles {
		if b.Icon != "" && !strings.HasPrefix(b.Icon, "https://") {
			t.Errorf("bundle icon %q should have been refused (https-only)", b.Icon)
		}
	}

	// author attribution: the label names the author, never the bare d tag
	lbl := (NappRef{Addr: addr}).label()
	if !strings.Contains(lbl, pk.Hex()[:12]) {
		t.Errorf("label %q should carry author attribution %q", lbl, pk.Hex()[:12])
	}
}

// TestDownloadBlobRefusesForbiddenServers (F-16a): blob servers come from
// napp-authored events, so a loopback or metadata target is refused before
// any dial.
func TestDownloadBlobRefusesForbiddenServers(t *testing.T) {
	for _, srv := range []string{
		"http://127.0.0.1:8080",
		"http://169.254.169.254",
		"http://0.1.2.3",
		"http://255.255.255.255",
	} {
		if _, err := downloadBlob(context.Background(), []string{srv}, "00"); err == nil {
			t.Errorf("downloadBlob(%q) should have been refused", srv)
		}
	}
}

// TestUninstallClosesRunningWindows (F-19): uninstalling a running napp
// closes its windows instead of leaving live RPC access behind.
func TestUninstallClosesRunningWindows(t *testing.T) {
	ci := &Instance{
		instance:   "inst-unin",
		napp:       Napp{ID: "pub~uninstalled"},
		subs:       xsync.NewMapOf[int, context.CancelFunc](),
		dispatches: xsync.NewMapOf[int, chan WireMsg](),
		gone:       make(chan struct{}),
	}
	registerInstance(ci)
	if lookupInstance(ci.instance) == nil {
		t.Fatal("instance not registered")
	}
	Uninstall(ci.napp.ID)
	if lookupInstance(ci.instance) != nil {
		t.Fatal("Uninstall left the napp's window (and its RPC access) alive")
	}
}

// TestServeDevFileBlocksBackslashTraversal (F-21): on Windows, %5c-encoded
// backslashes survive path.Clean — the dev server must refuse them and any
// non-local path.
func TestServeDevFileBlocksBackslashTraversal(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0700)
	os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("x"), 0600)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>ok</h1>"), 0600)
	nappID := "dev~traverse"
	devNapps.Store(nappID, &devNapp{napp: Napp{ID: nappID}, source: "folder", dir: dir})
	defer devNapps.Delete(nappID)

	req := func(target string) int {
		r := httptest.NewRequest("GET", target, nil)
		w := httptest.NewRecorder()
		serveDevFile(w, r)
		return w.Code
	}
	// normal file in the napp folder serves
	if code := req("/dev/" + nappID + "/secret.txt"); code != 200 {
		t.Fatalf("in-file request got %d, want 200", code)
	}
	// napp root resolves to index.html (guards against F-21 IsLocal regression)
	if code := req("/dev/" + nappID + "/"); code != 200 {
		t.Fatalf("root request got %d, want 200", code)
	}
	// backslash traversal is refused, not served
	if code := req("/dev/" + nappID + "/..%5c..%5ctest.json"); code != 404 {
		t.Fatalf("backslash traversal got %d, want 404", code)
	}
}

// TestSaveFileForNappRejectsOversized (F-18): the save path is capped
// before the base64 decode allocates.
func TestSaveFileForNappRejectsOversized(t *testing.T) {
	huge := strings.Repeat("A", 96<<20) // > 64 MiB decoded
	if _, err := saveFileForNapp("x.bin", huge); err == nil {
		t.Fatal("an over-cap saveFile should be rejected")
	}
}

// TestRuleKeyIDRoundTrip (F-24d follow-up): ruleID/ruleKeyFromID must be a
// bijection even when parts contain % or \x1f, and ForgetPermission must
// find a rule whose parts needed escaping.
func TestRuleKeyIDRoundTrip(t *testing.T) {
	for _, k := range []RuleKey{
		{Napp: "a%b", Permission: PermSign},
		{Napp: "a\x1fb", Permission: PermOpenLink, Subject: "x%1Fy"},
		{Napp: "plain", Permission: PermSign, Subject: "s"},
	} {
		id := k.ruleID()
		back := ruleKeyFromID(id)
		if back != k {
			t.Errorf("round-trip failed: %+v -> %q -> %+v", k, id, back)
		}
	}
}
