package backend

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
	"fiatjaf.com/nostr/sdk"

	"github.com/puzpuzpuz/xsync/v3"
)

// An Instance is one open napp window, whatever a window happens to be on
// this platform: the backend only ever talks to it through its Transport.

type Instance struct {
	// instance is what the napp sees as window.napp.instance and what the
	// user sees a window called: 4 random bytes in hex, unique per window
	// and kept across restarts of the process (see newInstanceID).
	instance string
	napp     Napp

	sendMu    sync.Mutex
	transport Transport
	queued    []WireMsg

	// gone is closed when the window is gone, so nothing waits on a dead
	// window (an action dispatch, say) longer than it has to.
	gone     chan struct{}
	goneOnce sync.Once

	// subs maps a subscription's callbackId (a relay one or a store one) to
	// its canceller.
	subs *xsync.MapOf[int, context.CancelFunc]

	// actions maps a registerAction() pattern to its handler index (-1 when
	// the napp registered no handler and only listens on popstate).
	// changed is closed and replaced on every registration, so waiters can
	// block until the napp they just launched is ready for their action.
	actionsMu sync.Mutex
	actions   map[string]int
	changed   chan struct{}

	// lastAction is the action the window is currently showing, either
	// dispatched by the host or pushed by the napp itself via history.
	lastAction atomic.Pointer[actionRequest]
	replaying  atomic.Bool

	// dispatches maps a dispatch id to the channel waiting for the napp's
	// answer (bridge.js replies with the napp.dispatchResult rpc).
	dispSerial atomic.Int64
	dispatches *xsync.MapOf[int, chan WireMsg]

	// auxiliary is true when the window was opened as a temporary helper
	// (napp.action with auxiliary:true): it closes as soon as its handler
	// answers a dispatch.
	auxiliary bool

	// picker is true for a window that only asks which napp handles an
	// action (see picker.go): it runs no napp, so it is never listed.
	picker bool
}

type actionRequest struct {
	name    string
	payload json.RawMessage
}

// windowRecord is what the launcher remembers about a window it has opened
// this run: its instance, the napp it runs, and its history as actions — the
// actions of the napp's history entries in order (bridge.js reports them),
// the last Ahead of them forward of where the window is. The history is what
// a window closed and reopened is replayed back onto, what the Windows tab
// lists and what the bundle editor suggests as the actions of that napp.
// Where windows outlive the process (Android) the records are kept on disk,
// so a window the OS killed is rebuilt from its history when it comes back
// (see window_records.go); elsewhere nothing here survives the launcher
// quitting.
type windowRecord struct {
	Instance string           `json:"instance"`
	NappID   string           `json:"nappId"`
	Actions  []ShortcutAction `json:"actions,omitempty"`
	Ahead    int              `json:"ahead,omitempty"`
}

// current is the history up to where the window is: what it shows, what a
// bundle made from it carries.
func (w windowRecord) current() []ShortcutAction {
	return w.Actions[:len(w.Actions)-min(len(w.Actions), max(0, w.Ahead))]
}

// maxWindowActions bounds a window's history: the tail is what puts a
// reopened window back where it was, and a window that was navigated a
// thousand times this run should not hold a thousand entries (nor replay
// them). maxWindowPayload bounds each payload, which the napp picks and the
// records keep on disk.
const (
	maxWindowActions = 32
	maxWindowPayload = 8192
)

// ID is the instance id the napp knows itself by.
func (ci *Instance) ID() string { return ci.instance }

// Napp is what this window is running.
func (ci *Instance) Napp() Napp { return ci.napp }

var (
	instancesMu sync.Mutex
	instances   []*Instance
)

// newInstanceID is a fresh window id: random, so a window can keep its id
// across a restart of the process (see window_records.go) without a new
// one ever landing on it.
func newInstanceID() string {
	for {
		var b [4]byte
		rand.Read(b[:])
		id := hex.EncodeToString(b[:])
		if _, taken := windows.Load(id); !taken && lookupInstance(id) == nil {
			return id
		}
	}
}

// windows is every window opened this run, keyed by instance: the open ones
// plus the closed ones still listed for reopening. A window is closed when its
// instance is gone from instances.
var windows = xsync.NewMapOf[string, windowRecord]()

// ─── registry ────────────────────────────────────────────────────

func registerInstance(ci *Instance) {
	instancesMu.Lock()
	instances = append(instances, ci)
	instancesMu.Unlock()
	notifyState()
}

func lookupInstance(instance string) *Instance {
	instancesMu.Lock()
	defer instancesMu.Unlock()
	for _, ci := range instances {
		if ci.instance == instance {
			return ci
		}
	}
	return nil
}

func allInstances() []*Instance {
	instancesMu.Lock()
	defer instancesMu.Unlock()
	return append([]*Instance(nil), instances...)
}

// runningForNapp returns the open instances of a given napp.
func runningForNapp(nappID string) []*Instance {
	instancesMu.Lock()
	defer instancesMu.Unlock()
	out := make([]*Instance, 0, 1)
	for _, ci := range instances {
		if ci.napp.ID == nappID {
			out = append(out, ci)
		}
	}
	return out
}

// OpenWindows lists the open napp instances, for a window list or a tab
// switcher.
func OpenWindows() []WindowInfo {
	open := allInstances()
	out := make([]WindowInfo, 0, len(open))
	for _, ci := range open {
		if ci.picker {
			continue
		}
		info := WindowInfo{
			Instance: ci.instance,
			NappID:   ci.napp.ID,
			Name:     ci.napp.Label(),
			Open:     true,
		}
		if last := ci.lastAction.Load(); last != nil {
			info.Action = last.name
		}
		out = append(out, info)
	}
	return out
}

func ManagedWindows() []WindowInfo {
	active := OpenWindows()
	byID := make(map[string]WindowInfo, len(active))
	for i, w := range active {
		// the Windows tab wants where the window has been, the window
		// switcher doesn't: only this listing carries the log
		w.History = windowHistory(w.Instance)
		active[i] = w
		byID[w.Instance] = w
	}
	var closed []WindowInfo
	for _, rec := range windowRecords() {
		if _, ok := byID[rec.Instance]; ok {
			continue
		}
		napp, ok := InstalledNapp(rec.NappID)
		if !ok {
			continue
		}
		info := WindowInfo{
			Instance: rec.Instance,
			NappID:   rec.NappID,
			Name:     napp.Label(),
			Open:     false,
			History:  rec.current(),
		}
		if cur := rec.current(); len(cur) > 0 {
			info.Action = cur[len(cur)-1].Type
		}
		closed = append(closed, info)
	}
	// windowRecords walks a map: sort the closed ones or they jump around
	// between frames and the list flickers.
	sort.Slice(closed, func(i, j int) bool {
		if closed[i].Name != closed[j].Name {
			return closed[i].Name < closed[j].Name
		}
		return closed[i].Instance < closed[j].Instance
	})
	return append(active, closed...)
}

// ─── talking to a window ─────────────────────────────────────────

// send hands a message to the window, holding on to it if the platform hasn't
// attached the transport yet (an Android WebView is created asynchronously).
func (ci *Instance) send(m WireMsg) {
	ci.sendMu.Lock()
	if ci.transport == nil {
		ci.queued = append(ci.queued, m)
		ci.sendMu.Unlock()
		return
	}
	t := ci.transport
	ci.sendMu.Unlock()
	t.Send(m)
}

func (ci *Instance) attach(t Transport) {
	ci.sendMu.Lock()
	ci.transport = t
	queued := ci.queued
	ci.queued = nil
	ci.sendMu.Unlock()
	for _, m := range queued {
		t.Send(m)
	}
}

func (ci *Instance) eval(code string) {
	ci.send(WireMsg{T: "eval", Code: code})
}

// Close asks the window to go away (the header ×, napp.close(), the launcher
// closing a tab).
func (ci *Instance) Close() {
	ci.sendMu.Lock()
	t := ci.transport
	ci.sendMu.Unlock()
	if t != nil {
		t.Close()
	}
}

// CloseWindow closes an instance by id.
func CloseWindow(instance string) {
	if ci := lookupInstance(instance); ci != nil {
		ci.Close()
	}
}

// CloseAllWindows closes every open napp, for a launcher shutting down.
func CloseAllWindows() {
	open := allInstances()
	for _, ci := range open {
		ci.Close()
	}
	log.Info().Int("count", len(open)).Msg("closed all napp windows")
}

// ─── platform callbacks ──────────────────────────────────────────

// HandleWireMessage takes what a napp's shell sent up, as raw JSON. Platforms
// carrying the protocol as strings (Android over JNI) use this.
func HandleWireMessage(instance string, raw string) {
	m, err := ParseWireMsg(raw)
	if err != nil {
		log.Warn().Str("instance", instance).Err(err).Msg("unreadable message from napp")
		return
	}
	HandleMessage(instance, m)
}

// HandleMessage takes a parsed message from a napp's shell.
func HandleMessage(instance string, m WireMsg) {
	ci := lookupInstance(instance)
	if ci == nil {
		log.Warn().Str("instance", instance).Str("t", m.T).Msg("message for an unknown window")
		return
	}
	switch m.T {
	case "promptAnswer":
		// the answer of the prompt overlaying this window. Answered
		// inline, not in a goroutine: it mutates the prompt state and
		// quicky; the window sends nothing else worth racing on.
		ci.handlePromptAnswer(m)
	case "rpc":
		go ci.handleRPC(m)
	case "navViolation":
		// the shell's origin guard fired: the window is no longer on the
		// origin the shell picked for this napp, its bridge is already
		// dead on that side — close it and say so.
		log.Warn().Str("instance", instance).Str("napp", ci.napp.ID).
			Msg("napp window left its origin; bridge disabled, window closed")
		SetFetchErr(ci.napp.Label() + " left its own origin — window closed")
		ci.send(WireMsg{T: "close"})
	default:
		log.Debug().Str("instance", instance).Str("t", m.T).Msg("ignoring message from napp")
	}
}

func (ci *Instance) handleRPC(m WireMsg) {
	result, err := bridgeRPC(ci)(m.Method, m.Params)
	resp := WireMsg{T: "resp", ID: m.ID}
	if err != nil {
		log.Warn().Str("method", m.Method).Err(err).Msg("napp rpc error")
		resp.Error = err.Error()
	} else if raw, mErr := json.Marshal(result); mErr != nil {
		log.Error().Str("method", m.Method).Err(mErr).Msg("napp rpc marshal error")
		resp.Error = mErr.Error()
	} else {
		resp.Result = raw
	}
	ci.send(resp)
}

// WindowClosed is what a platform calls once a napp's window is really gone.
// It unblocks everything that was waiting on that window.
func WindowClosed(instance string) {
	ci := lookupInstance(instance)
	if ci == nil {
		return
	}

	ci.subs.Range(func(callbackID int, _ context.CancelFunc) bool {
		ci.untrackSub(callbackID)
		return true
	})

	ci.goneOnce.Do(func() { close(ci.gone) })

	instancesMu.Lock()
	for i, c := range instances {
		if c == ci {
			instances = append(instances[:i], instances[i+1:]...)
			break
		}
	}
	instancesMu.Unlock()
	if ci.auxiliary {
		// auxiliary windows are temporary helpers, not session windows:
		// don't keep them listed for reopening.
		windows.Delete(ci.instance)
		saveWindowRecords()
	}
	log.Info().Str("instance", ci.instance).Str("napp", ci.napp.ID).Msg("napp window closed")
	notifyState()
}

// ─── registered actions ──────────────────────────────────────────

func (ci *Instance) registerAction(pattern string, idx int) {
	ci.actionsMu.Lock()
	if ci.actions == nil {
		ci.actions = make(map[string]int)
	}
	ci.actions[pattern] = idx
	if ci.changed != nil {
		close(ci.changed)
	}
	ci.changed = make(chan struct{})
	ci.actionsMu.Unlock()
	log.Debug().Str("instance", ci.instance).Str("pattern", pattern).Int("idx", idx).
		Msg("napp registered action")
}

// handlerFor returns the handler index registered for an action name, using
// the one special case of the pattern language: "view" matches every
// "view:<number>". The second result is false when nothing matches (yet).
func (ci *Instance) handlerFor(name string) (int, bool) {
	ci.actionsMu.Lock()
	defer ci.actionsMu.Unlock()
	if idx, ok := ci.actions[name]; ok {
		return idx, true
	}
	if strings.HasPrefix(name, "view:") {
		if idx, ok := ci.actions["view"]; ok {
			return idx, true
		}
	}
	return 0, false
}

// deliveredName is the action name the napp is sent: a "view:<kind>" action
// reaches a napp that registered or declared only "view" as a raw "view".
func (ci *Instance) deliveredName(name string) string {
	if !strings.HasPrefix(name, "view:") {
		return name
	}
	ci.actionsMu.Lock()
	_, exact := ci.actions[name]
	_, raw := ci.actions["view"]
	ci.actionsMu.Unlock()
	if exact {
		return name
	}
	if raw || !slices.Contains(ci.napp.Actions, name) {
		return "view"
	}
	return name
}

// waitForHandler blocks until the napp has registered a handler for this
// action name (it may still be booting) or the context is done.
func (ci *Instance) waitForHandler(ctx context.Context, name string) (int, bool) {
	for {
		ci.actionsMu.Lock()
		if ci.changed == nil {
			ci.changed = make(chan struct{})
		}
		changed := ci.changed
		ci.actionsMu.Unlock()

		if idx, ok := ci.handlerFor(name); ok {
			return idx, true
		}

		select {
		case <-changed:
		case <-ci.gone:
			return 0, false
		case <-ctx.Done():
			return 0, false
		}
	}
}

// ─── launching ───────────────────────────────────────────────────

// Launch opens a napp window without waiting for it (what the launcher's
// Open buttons do). Failures show up as the launcher's error.
func Launch(napp Napp) {
	// an Open-button open is what the installed list is ordered by:
	// action dispatches and shortcut runs use launch directly and never
	// count here.
	markLaunched(napp.ID)

	go func() {
		if _, err := launch(context.Background(), napp); err != nil {
			log.Error().Err(err).Str("napp", napp.ID).Msg("launch failed")
			SetFetchErr("launch failed: " + err.Error())
		}
	}()
}

// LaunchByID opens an installed napp by id.
func LaunchByID(id string) {
	if n, ok := InstalledNapp(id); ok {
		Launch(n)
		return
	}
	SetFetchErr("napp " + id + " is not installed")
}

// launch opens a napp window and returns its instance.
func launch(ctx context.Context, napp Napp) (*Instance, error) {
	return launchWithInstance(ctx, napp, "", nil)
}

// launchWithInstance opens a napp window under the requested instance id (a
// fresh one when empty), or in the picker window into when there is one: the
// napp then gets the picker's id and the picker is gone either way.
func launchWithInstance(ctx context.Context, napp Napp, requestedInstance string, into *Instance) (ci *Instance, err error) {
	defer func() {
		if err != nil && into != nil {
			into.Close()
		}
	}()

	id := napp.ID
	if id == "" {
		return nil, errors.New("napp has no id")
	}

	appDir := nappBaseDir(id)
	pageURL := ""
	mode := napp.Mode()
	wasmFile := ""
	if d := devLookup(id); d != nil {
		// dev napps live in memory, not on disk: the shell navigates to
		// the throwaway server (folder napps) or the dev server (url napps)
		pageURL = d.pageURL()
		if pageURL == "" {
			return nil, fmt.Errorf("dev napp %s has nowhere to run", id)
		}
	} else {
		if err := os.MkdirAll(appDir, 0755); err != nil {
			return nil, err
		}
	}

	// What the napp is made of is checked before a window exists, so a
	// broken install says so here instead of opening a blank window.
	if mode == ModeWasm {
		f, ok := napp.WasmFile()
		if !ok {
			return nil, fmt.Errorf("napp %s has no wasm module to run", id)
		}
		wasmFile = f
	} else if pageURL == "" {
		if _, err := os.Stat(filepath.Join(appDir, "index.html")); err != nil {
			return nil, fmt.Errorf("napp %s is not installed", id)
		}
	}

	themeName, themeVars := Theme()
	winW, winH := napp.WindowSize()
	instance := requestedInstance
	var reuse Transport
	if into != nil {
		instance = into.instance
		reuse = into.handOver()
		into = nil // the host closes it from here on, whatever happens
	}
	if instance == "" {
		instance = newInstanceID()
	}
	ci = &Instance{
		instance:   instance,
		napp:       napp,
		subs:       xsync.NewMapOf[int, context.CancelFunc](),
		actions:    make(map[string]int),
		changed:    make(chan struct{}),
		dispatches: xsync.NewMapOf[int, chan WireMsg](),
		gone:       make(chan struct{}),
	}

	// registered before the window exists, so a napp that starts talking
	// immediately is never talking to nobody
	registerInstance(ci)

	log.Info().Str("napp", id).Str("name", napp.Name).Str("instance", ci.instance).
		Msg("launch napp")

	transport, err := host.OpenWindow(WindowSpec{
		Instance:    ci.instance,
		NappID:      napp.ID,
		Name:        napp.Label(),
		Description: napp.Description,
		Dir:         appDir,
		URL:         pageURL,
		Mode:        mode,
		Wasm:        wasmFile,
		Requires:    napp.Requires,
		Theme:       themeName,
		ThemeVars:   themeVars,
		Width:       winW,
		Height:      winH,
		StorageJSON: StorageSnapshotJSON(napp.ID),
		Reuse:       reuse,
	})
	if err != nil {
		WindowClosed(ci.instance)
		return nil, err
	}
	ci.attach(transport)
	rememberWindow(ci)
	return ci, nil
}

// ─── window records ───────────────────────────────────────────────

func windowRecords() []windowRecord {
	out := make([]windowRecord, 0, windows.Size())
	for _, w := range windows.Range {
		w.Actions = append([]ShortcutAction(nil), w.Actions...)
		out = append(out, w)
	}
	return out
}

func lookupWindow(instance string) *windowRecord {
	w, ok := windows.Load(instance)
	if !ok {
		return nil
	}
	w.Actions = append([]ShortcutAction(nil), w.Actions...)
	return &w
}

// windowHistory is the actions of a window's history up to where it is,
// oldest first.
func windowHistory(instance string) []ShortcutAction {
	if w := lookupWindow(instance); w != nil {
		return w.current()
	}
	return nil
}

func putWindow(w windowRecord) {
	windows.Store(w.Instance, w)
	saveWindowRecords()
}

// rememberWindow starts the record of a window that just came up, keeping the
// history a previous window with the same instance id had reached (a reopen
// landing on the same id).
func rememberWindow(ci *Instance) {
	w := windowRecord{Instance: ci.instance, NappID: ci.napp.ID}
	if old := lookupWindow(ci.instance); old != nil {
		w.Actions = old.Actions
		w.Ahead = old.Ahead
	}
	putWindow(w)
}

// ReopenWindow opens a closed window again under its own instance id and
// puts it back where it was by replaying its history. The window comes up in
// the background; the error is only about there being nothing to reopen.
func ReopenWindow(instance string) error {
	rec := lookupWindow(instance)
	if rec == nil {
		return fmt.Errorf("no window %s to reopen", instance)
	}
	napp, ok := InstalledNapp(rec.NappID)
	if !ok {
		return fmt.Errorf("napp %s of window %s is not installed", rec.NappID, instance)
	}
	go func(rec windowRecord, napp Napp) {
		ci, err := launchWithInstance(context.Background(), napp, rec.Instance, nil)
		if err != nil {
			log.Warn().Err(err).Str("instance", rec.Instance).Msg("could not reopen napp window")
			return
		}
		replayActions(ci, rec)
	}(*rec, napp)
	return nil
}

// replayActions puts a reopened window back where the one that closed was:
// its history rebuilt by re-dispatching the actions in order, then stepped
// back over the ones that were ahead. Nothing is recorded meanwhile (the
// record already has it all, and a replay cut short must not shorten it).
// Each action is only delivered, not waited on: a napp that takes actions
// through popstate alone never answers.
func replayActions(ci *Instance, rec windowRecord) {
	ci.replaying.Store(true)
	defer ci.replaying.Store(false)
	for i, action := range rec.Actions {
		// The first action waits for the napp to boot, the next ones do not:
		// a napp that has no handler for an action will not register one
		// while we sit and wait, and every wait is 20 seconds of a window
		// showing nothing. It gets the action through popstate still.
		if i == 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			ci.waitForHandler(ctx, action.Type)
			cancel()
		}
		select {
		case <-ci.gone:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), replyWait)
		err := ci.deliverAction(ctx, &actionRequest{name: action.Type, payload: action.Payload})
		cancel()
		if err != nil {
			log.Warn().Err(err).Str("instance", rec.Instance).Str("action", action.Type).
				Msg("could not replay napp action")
		}
	}
	if ahead := min(len(rec.Actions), rec.Ahead); ahead > 0 {
		ci.eval("window.__bridge_nav && window.__bridge_nav(\"go\", " + strconv.Itoa(-ahead) + ")")
	}
	if cur := rec.current(); len(cur) > 0 {
		last := cur[len(cur)-1]
		ci.lastAction.Store(&actionRequest{name: last.Type, payload: last.Payload})
		notifyState()
	}
}

// deliverAction hands an action to the napp, to its handler if it has one
// and to its popstate either way, without waiting for an answer.
func (ci *Instance) deliverAction(ctx context.Context, req *actionRequest) error {
	payload := req.payload
	if strings.HasPrefix(req.name, "view:") {
		resolved, ok := resolveViewPayload(ctx, payload)
		if !ok {
			return fmt.Errorf("couldn't find the event for %s", req.name)
		}
		payload = resolved
	}
	var idx *int
	if i, ok := ci.handlerFor(req.name); ok && i >= 0 {
		idx = &i
	}
	ci.sendAction(-1, ci.deliveredName(req.name), payload, idx, req)
	return nil
}

// editHistory rewrites a window's history, unless a reopen is being replayed
// into it (the record already has those actions).
func editHistory(ci *Instance, edit func(w *windowRecord)) {
	if ci.replaying.Load() {
		return
	}
	windows.Compute(ci.instance, func(w windowRecord, _ bool) (windowRecord, bool) {
		w.Instance = ci.instance
		if w.NappID == "" {
			w.NappID = ci.napp.ID
		}
		// the history is rebuilt rather than edited in place: a record read
		// out of the map shares its Actions slice, and readers no longer take
		// a lock that would keep this write from landing under them
		edit(&w)
		if len(w.Actions) > maxWindowActions {
			cut := len(w.Actions) - maxWindowActions
			w.Actions = w.Actions[cut:]
		}
		w.Ahead = min(len(w.Actions), max(0, w.Ahead))
		return w, false
	})
	saveWindowRecords()
}

// recordAction is an action dispatched to the window: a new entry where it
// is, dropping those that were ahead, as a navigation does. For a napp with a
// page the history it reports (setHistory) follows and has the last word.
func recordAction(ci *Instance, req *actionRequest) {
	act := asShortcutAction(req)
	if len(act.Payload) > maxWindowPayload {
		return
	}
	editHistory(ci, func(w *windowRecord) {
		cur := w.current()
		actions := make([]ShortcutAction, 0, len(cur)+1)
		actions = append(actions, cur...)
		w.Actions = append(actions, act)
		w.Ahead = 0
	})
}

// asShortcutAction is an action as the history and the bundle editor keep
// it: a null payload is the same as no payload, so it doesn't clutter the
// lines the editor suggests.
func asShortcutAction(req *actionRequest) ShortcutAction {
	payload := bytes.TrimSpace(req.payload)
	if string(payload) == "null" {
		payload = nil
	}
	return ShortcutAction{Type: req.name, Payload: append(json.RawMessage(nil), payload...)}
}

// setHistory is the napp's history as it reports it (bridge.js): the actions
// of its entries in order, ahead of them past the current one. The window is
// now on the current one, whether we dispatched it or the napp pushed it.
func (ci *Instance) setHistory(reqs []*actionRequest, ahead int) {
	kept := make([]ShortcutAction, 0, len(reqs))
	keptAhead := 0
	for i, req := range reqs {
		if req.name == "" || len(req.name) > 64 {
			continue
		}
		act := asShortcutAction(req)
		if len(act.Payload) > maxWindowPayload {
			continue
		}
		kept = append(kept, act)
		if i >= len(reqs)-ahead {
			keptAhead++
		}
	}
	editHistory(ci, func(w *windowRecord) {
		w.Actions = kept
		w.Ahead = keptAhead
	})
	cur := windowRecord{Actions: kept, Ahead: keptAhead}.current()
	if len(cur) > 0 {
		last := cur[len(cur)-1]
		ci.lastAction.Store(&actionRequest{name: last.Type, payload: last.Payload})
	}
	notifyState()
}

// ─── action dispatch ─────────────────────────────────────────────

type actionOptions struct {
	Instance  string `json:"instance"`
	Auxiliary bool   `json:"auxiliary"`
}

// RunAction fires an action from outside any napp (a launcher shortcut, a
// shared link), with the same routing napps get.
func RunAction(ctx context.Context, name string, payload string) (any, error) {
	var raw json.RawMessage
	if strings.TrimSpace(payload) != "" {
		raw = json.RawMessage(payload)
	}
	return runNappAction(ctx, nil, name, raw, actionOptions{})
}

// runNappAction is the whole of napp.action(): find (or open) a window that
// handles `name` and hand it the payload, answering with whatever the
// handler returned.
func runNappAction(
	ctx context.Context,
	caller *Instance,
	name string,
	payload json.RawMessage,
	opts actionOptions,
) (any, error) {
	if name == "" {
		return nil, errors.New("napp.action: action name is required")
	}

	callerName := "launcher"
	callerID := ""
	if caller != nil {
		callerName = caller.napp.Label()
		callerID = caller.napp.ID
	}

	req := &actionRequest{name: name, payload: payload}

	// a raw "view" says nothing of the kind of event it is about: once that
	// is known it goes out as view:<kind>, reaching the napps viewing that
	// kind as well as those declaring "view". Finding out may mean fetching
	// the event, so a picker asks among the "view" napps meanwhile and takes
	// in the others when the kind turns up.
	var viewing *viewLookup
	if name == "view" {
		lookupCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		viewing = lookupView(lookupCtx, payload)
	}
	var candidates []Napp
	var open []*Instance
	// takeView switches to view:<kind> if the kind is known, waiting for it
	// to be found out when wait says so.
	takeView := func(wait bool) {
		if viewing == nil {
			return
		}
		if wait {
			<-viewing.done
		}
		select {
		case <-viewing.done:
		default:
			return
		}
		if r := viewing.res; r != nil {
			req = &actionRequest{name: r.name, payload: r.payload}
			candidates, open = r.candidates, r.open
		}
		viewing = nil
	}

	// an explicit instance skips the picker, but still enforces dispatch deny
	// rules, rejects picker windows, and requires the target napp to declare
	// the action when called by another napp.
	if opts.Instance != "" {
		takeView(true)
		if rule, ok := lookupRule(RuleKey{Napp: callerID, Permission: PermDispatch, Subject: req.name}); ok && rule.Decision == DecisionDeny {
			return nil, errors.New("dispatch denied by the rules")
		}
		ci := lookupInstance(opts.Instance)
		if ci == nil || ci.picker {
			return nil, fmt.Errorf("no open instance %q", opts.Instance)
		}
		if caller != nil && !ci.napp.Handles(req.name) {
			return nil, fmt.Errorf("instance %q does not handle %q", opts.Instance, req.name)
		}
		log.Info().Str("from", callerName).Str("action", req.name).
			Str("instance", ci.instance).Msg("dispatching action to instance")
		return dispatchTo(ctx, callerID, req.name, ci, req)
	}

	candidates, open = findHandlersForAction(name)

	// who asked matters to the rules: the same action from another napp is
	// another question
	key := RuleKey{Napp: callerID, Permission: PermDispatch, Subject: name}
	rule, ruled := lookupRule(key)

	// with no "view" napps to show yet, or a rule to settle it, there is
	// nothing to ask meanwhile: wait for the kind
	if ruled || len(candidates)+len(open) == 0 {
		takeView(true)
	}
	if len(candidates) == 0 && len(open) == 0 {
		setUnhandledAction(req.name)
		return nil, noHandlerError(req.name)
	}

	// the default handler a napp configuration gives the action, if any. A
	// raw "view" with none of its own, while some kind has one, waits for
	// its kind to be known so that one gets a say.
	def, hasDef := configuredHandler(req.name, candidates, open)
	if !hasDef && !ruled && viewing != nil && hasViewDefaults() {
		takeView(true)
		def, hasDef = configuredHandler(req.name, candidates, open)
	}
	forced := !ruled && hasDef && def.mode == HandlerForced
	if forced {
		// nobody is asked, so there is nothing to show meanwhile either
		takeView(true)
	}

	// exactly one possibility: no need to bother the user
	if len(candidates)+len(open) == 1 && viewing == nil && !forced {
		if len(open) == 1 {
			log.Info().Str("from", callerName).Str("action", name).
				Str("instance", open[0].instance).Msg("dispatching action")
			return dispatchTo(ctx, callerID, name, open[0], req)
		}
		log.Info().Str("from", callerName).Str("action", name).
			Str("napp", candidates[0].ID).Msg("launching napp for action")
		ci, err := launch(ctx, candidates[0])
		if err != nil {
			return nil, err
		}
		if opts.Auxiliary {
			ci.auxiliary = true
		}
		return dispatchTo(ctx, callerID, name, ci, req)
	}

	// the picker window the user chose in, if they had to: it either
	// becomes the window of the napp they picked or goes away
	var picker *Instance
	defer func() {
		if picker != nil {
			picker.Close()
		}
	}()

	var choice PromptOption
	if ruled {
		// a rule that names a handler settles it without anyone choosing:
		// an installed configuration saying which napp it expects to get
		// its actions, or a user who said to stop asking. A rule that only
		// says no stops the dispatch here.
		if !rule.Decision.granted() {
			log.Info().Str("from", callerName).Str("action", name).
				Msg("the rules deny this dispatch")
			return nil, fmt.Errorf("dispatching %q is denied by the rules", name)
		}
		picked, ok := handlerOption(rule.Target, candidates, open)
		if !ok {
			return nil, fmt.Errorf("the rules send %q to %q, which is gone", name, rule.Target)
		}
		log.Info().Str("from", callerName).Str("action", name).
			Str("napp", picked.NappID).Msg("the rules picked the handler")
		choice = picked
	} else if forced {
		// a forced default handler gives the user no say
		log.Info().Str("from", callerName).Str("action", req.name).
			Str("napp", def.option.NappID).Str("instance", def.option.Instance).
			Msg("the configured default handler takes the action")
		choice = def.option
	} else {
		var picked PromptOption
		var ok bool
		picked, picker, ok = askActionHandler(caller, name, payload, candidates, open, viewing, def)
		if !ok {
			return nil, errors.New("action handler selection cancelled")
		}
		choice = picked
		// whatever the picker took in is what the choice was made among
		takeView(false)
	}

	if choice.Instance != "" {
		// the picker has nothing left to show: it goes now, not once the
		// window it routed to has answered
		if picker != nil {
			picker.Close()
			picker = nil
		}
		ci := lookupInstance(choice.Instance)
		if ci == nil {
			return nil, fmt.Errorf("instance %q is gone", choice.Instance)
		}
		return dispatchTo(ctx, callerID, name, ci, req)
	}
	for _, n := range candidates {
		if n.ID == choice.NappID {
			into := picker
			picker = nil
			ci, err := launchWithInstance(ctx, n, "", into)
			if err != nil {
				return nil, err
			}
			if opts.Auxiliary {
				ci.auxiliary = true
			}
			return dispatchTo(ctx, callerID, name, ci, req)
		}
	}
	return nil, fmt.Errorf("napp %q is gone", choice.NappID)
}

// noHandlerError is a dispatch with no napp to take it. The launcher state
// already offers to find one (see setUnhandledAction), so whoever fired it
// from the launcher has nothing more to show.
type noHandlerError string

func (e noHandlerError) Error() string { return fmt.Sprintf("no installed napp handles %q", string(e)) }

// dispatchTo hands an action to the window that will handle it, counting where
// it went on the way. Every dispatch a napp asked for goes through here, so
// the counts are what actually happened rather than what the picker offered.
func dispatchTo(
	ctx context.Context,
	caller, action string,
	ci *Instance,
	req *actionRequest,
) (any, error) {
	if ci != nil {
		recordActionUse(caller, action, ci.napp.ID)
	}
	return dispatchToInstance(ctx, ci, req)
}

// handlerOption is the handler a rule named: an open window of that napp
// first — routing into one keeps the user's state — and the napp itself
// otherwise, to be launched.
func handlerOption(target string, candidates []Napp, open []*Instance) (PromptOption, bool) {
	for _, ci := range open {
		if ci.napp.ID != target {
			continue
		}
		return PromptOption{
			Label:    ci.napp.Label() + " - window " + ci.instance,
			NappID:   ci.napp.ID,
			Instance: ci.instance,
			Dev:      strings.HasPrefix(ci.napp.ID, "dev~"),
		}, true
	}
	for _, n := range candidates {
		if n.ID == target {
			return PromptOption{
				Label:  n.Label(),
				Detail: n.ID,
				NappID: n.ID,
				Dev:    strings.HasPrefix(n.ID, "dev~"),
			}, true
		}
	}
	return PromptOption{}, false
}

// findHandlersForAction lists the installed and dev napps declaring this action
// plus the already-open windows among them. Previewed napps are no candidates,
// but their open windows that handle it are. "view" declared by a napp matches
// every "view:<number>" dispatch.
func findHandlersForAction(name string) ([]Napp, []*Instance) {
	candidates := make([]Napp, 0, 2)
	for _, n := range installedNapps() {
		if n.Handles(name) {
			candidates = append(candidates, n)
		}
	}
	for _, n := range DevNapps() {
		if n.Handles(name) {
			candidates = append(candidates, n)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })

	open := make([]*Instance, 0, 2)
	for _, n := range candidates {
		open = append(open, runningForNapp(n.ID)...)
	}
	for _, n := range previewNapps() {
		if n.Handles(name) {
			open = append(open, runningForNapp(n.ID)...)
		}
	}
	return candidates, open
}

// replyWait is how long a dispatch the launcher itself runs in a sequence
// (a restore, a shortcut) waits for each answer, so one stuck handler can't
// hold up the rest. A napp's own napp.action has no such limit.
const replyWait = 60 * time.Second

// dispatchToInstance sends an action to an open window and waits for the
// handler's result. An npub or nprofile payload goes out as the hex pubkey
// (see normalizePayload), and view:<kind> payloads are resolved to full
// events first, as napps registering a specific kind are promised a resolved
// event.
func dispatchToInstance(ctx context.Context, ci *Instance, req *actionRequest) (any, error) {
	req = &actionRequest{name: req.name, payload: normalizePayload(req.name, req.payload)}
	payload := req.payload
	if strings.HasPrefix(req.name, "view:") {
		if resolved, ok := resolveViewPayload(ctx, payload); ok {
			payload = resolved
		} else {
			return nil, fmt.Errorf("stopped routing of %s: couldn't find the event", req.name)
		}
	}
	recordAction(ci, req)

	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	idx, ok := ci.waitForHandler(waitCtx, req.name)
	cancel()
	if !ok {
		select {
		case <-ci.gone:
			return nil, errors.New("the napp window closed before answering")
		default:
		}
		// The napp may only be listening on popstate: still deliver it, but
		// there is no result to wait for.
		ci.sendAction(-1, ci.deliveredName(req.name), payload, nil, req)
		return nil, nil
	}
	ci.lastAction.Store(&actionRequest{name: req.name, payload: payload})
	notifyState()

	name := ci.deliveredName(req.name)
	if idx < 0 {
		ci.sendAction(-1, name, payload, nil, req)
		return nil, nil
	}

	id := int(ci.dispSerial.Add(1))
	ch := make(chan WireMsg, 1)
	ci.dispatches.Store(id, ch)
	defer ci.dispatches.Delete(id)

	ci.sendAction(id, name, payload, &idx, req)

	select {
	case <-ci.gone:
		return nil, errors.New("the napp window closed before answering")
	case resp := <-ch:
		if ci.auxiliary {
			// an auxiliary window is done once its handler answers.
			go ci.Close()
		}
		if resp.Error != "" {
			return nil, errors.New(resp.Error)
		}
		if len(resp.Result) == 0 {
			return nil, nil
		}
		var out any
		if err := json.Unmarshal(resp.Result, &out); err != nil {
			return nil, nil
		}
		return out, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// sendAction asks the shell to run the dispatch inside its webview. record is
// the action as it was asked for, before view resolution: what the napp's
// history keeps for us.
func (ci *Instance) sendAction(id int, name string, payload json.RawMessage, idx *int, record *actionRequest) {
	if len(payload) == 0 {
		payload = json.RawMessage("null")
	}
	rec, _ := json.Marshal(struct {
		Name    string          `json:"name"`
		Payload json.RawMessage `json:"payload"`
	}{record.name, asShortcutAction(record).Payload})
	ci.send(WireMsg{
		T:      "action",
		ID:     id,
		Method: name,
		Params: string(payload),
		Idx:    idx,
		Record: string(rec),
	})
}

// settleDispatch resolves the waiter for a dispatch the napp just answered.
func (ci *Instance) settleDispatch(id int, result json.RawMessage, errMsg string) {
	ch, ok := ci.dispatches.Load(id)
	if !ok {
		return
	}
	select {
	case ch <- WireMsg{Result: result, Error: errMsg}:
	default:
	}
}

// viewLookup is the search for the kind of event a raw "view" is about: res
// is set, nil when it came to nothing, once done is closed.
type viewLookup struct {
	done chan struct{}
	res  *viewResolution
}

// viewResolution is a raw "view" made into view:<kind>: the action under its
// new name, the payload to dispatch and every napp and window handling it.
type viewResolution struct {
	name       string
	payload    json.RawMessage
	candidates []Napp
	open       []*Instance
}

// lookupView starts finding out what kind of event a raw "view" is about.
func lookupView(ctx context.Context, payload json.RawMessage) *viewLookup {
	l := &viewLookup{done: make(chan struct{})}
	go func() {
		defer close(l.done)
		kind, resolved, ok := viewKind(ctx, payload)
		if !ok {
			return
		}
		name := "view:" + strconv.Itoa(int(kind))
		candidates, open := findHandlersForAction(name)
		l.res = &viewResolution{name: name, payload: resolved, candidates: candidates, open: open}
	}()
	return l
}

// viewKind finds the kind of the event a raw "view" payload refers to: read
// off the code when it says so, from the event itself otherwise, fetching it
// if needed. The payload returned is what to dispatch: the code as given, or
// the event once it had to be fetched.
func viewKind(ctx context.Context, payload json.RawMessage) (nostr.Kind, json.RawMessage, bool) {
	var code string
	if err := json.Unmarshal(payload, &code); err == nil {
		code = strings.TrimSpace(code)
		if i := strings.Index(strings.ToLower(code), "nostr:"); i >= 0 {
			code = code[i+len("nostr:"):]
		}
		if prefix, data, err := nip19.Decode(code); err == nil {
			switch prefix {
			case "naddr":
				return data.(nostr.EntityPointer).Kind, payload, true
			case "nevent":
				if k := data.(nostr.EventPointer).Kind; k != 0 {
					return k, payload, true
				}
			}
		}
	}

	resolved, ok := resolveViewPayload(ctx, payload)
	if !ok {
		return 0, payload, false
	}
	var evt struct {
		Kind *nostr.Kind `json:"kind"`
	}
	if err := json.Unmarshal(resolved, &evt); err != nil || evt.Kind == nil {
		return 0, payload, false
	}
	return *evt.Kind, resolved, true
}

// resolveViewPayload turns a string payload for a view:<kind> action into the
// event it points at: either the event itself as JSON (a napp handing over
// what it had) or a nip19 code / event id to fetch. Non-string payloads (the
// event object already) pass through untouched.
func resolveViewPayload(ctx context.Context, payload json.RawMessage) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(string(payload))
	if !strings.HasPrefix(trimmed, `"`) {
		// already an object (or nothing we can resolve): hand it over as is
		return payload, len(trimmed) > 0 && trimmed != "null"
	}

	var code string
	if err := json.Unmarshal(payload, &code); err != nil {
		return payload, false
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return payload, false
	}

	// leniently accept the event serialized as a JSON string
	if strings.HasPrefix(code, "{") {
		var evt nostr.Event
		if err := json.Unmarshal([]byte(code), &evt); err == nil && evt.ID != nostr.ZeroID {
			out, err := json.Marshal(evt)
			if err == nil {
				return out, true
			}
		}
		return payload, false
	}

	if sys == nil {
		return payload, false
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	evt, _, err := sys.FetchSpecificEventFromInput(fetchCtx, code,
		sdk.FetchSpecificEventParameters{SaveToLocalStore: true})
	if err != nil || evt == nil {
		return payload, false
	}
	out, err := json.Marshal(*evt)
	if err != nil {
		return payload, false
	}
	return out, true
}

// trackSub gives the subscription with this callbackId the context it runs
// in, ending whatever held that id before.
// maxSubsPerInstance caps live relay/store subscriptions per napp window:
// each one holds a goroutine, sockets, and event delivery, so an unbounded
// loop would exhaust the launcher.
const maxSubsPerInstance = 64

func (ci *Instance) trackSub(callbackID int) (context.Context, error) {
	if n := ci.subs.Size(); n >= maxSubsPerInstance {
		return nil, fmt.Errorf("too many live subscriptions (max %d)", maxSubsPerInstance)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if old, loaded := ci.subs.LoadAndStore(callbackID, cancel); loaded {
		old()
	}
	return ctx, nil
}

// untrackSub ends the subscription with this callbackId.
func (ci *Instance) untrackSub(callbackID int) {
	if cancel, ok := ci.subs.LoadAndDelete(callbackID); ok {
		cancel()
	}
}
