;(() => {
  // Never expose bridge APIs to subframes or off-origin documents on desktop
  // (Android scopes injection per-origin and leaves __nappOrigin unset).
  if (window.top !== window || (window.__nappOrigin && location.origin !== window.__nappOrigin)) return

  // Custom localStorage helpers (install runs after rpc is defined below).
  const QUOTA = 5 * 1024 * 1024
  const quotaError = () => {
    const err = new Error("localStorage quota exceeded (5MB)")
    err.name = "QuotaExceededError"
    return err
  }
  const byteLen = s => {
    try {
      return new TextEncoder().encode(s).length
    } catch {
      return String(s).length
    }
  }
  function installCustomStorage(rpcFn) {
  try {
    const seed = window.__nappStorage && typeof window.__nappStorage === "object" ? window.__nappStorage : {}
    const store = new Map()
    let size = 0
    for (const k of Object.keys(seed)) {
      const key = String(k)
      const val = String(seed[k])
      if (size + byteLen(key) + byteLen(val) > QUOTA) break
      if (!store.has(key)) {
        size += byteLen(key) + byteLen(val)
        store.set(key, val)
      }
    }

    const storage = {
      get length() {
        return store.size
      },
      key(i) {
        i = Number(i)
        if (!Number.isInteger(i) || i < 0 || i >= store.size) return null
        let n = 0
        for (const k of store.keys()) {
          if (n++ === i) return k
        }
        return null
      },
      getItem(k) {
        k = String(k)
        return store.has(k) ? store.get(k) : null
      },
      setItem(k, v) {
        k = String(k)
        v = String(v)
        const old = store.has(k) ? store.get(k) : null
        let delta = byteLen(k) + byteLen(v)
        if (old !== null) delta -= byteLen(k) + byteLen(old)
        if (size + delta > QUOTA) throw quotaError()
        const isNew = !store.has(k)
        store.set(k, v)
        size += delta
        // named-property reads (localStorage.foo) go through the proxy
        // below, which reflects this same object
        if (isNew) {
          try {
            Object.defineProperty(storage, k, {
              configurable: true,
              enumerable: true,
              get: () => (store.has(k) ? store.get(k) : undefined),
              set: nv => storage.setItem(k, nv)
            })
          } catch {}
        }
        rpcFn("napp.storageSet", { key: k, value: v }).catch(() => {})
      },
      removeItem(k) {
        k = String(k)
        if (!store.has(k)) return
        size -= byteLen(k) + byteLen(store.get(k))
        store.delete(k)
        try {
          delete storage[k]
        } catch {}
        rpcFn("napp.storageRemove", { key: k }).catch(() => {})
      },
      clear() {
        if (store.size === 0) return
        for (const k of Array.from(store.keys())) {
          try {
            delete storage[k]
          } catch {}
        }
        store.clear()
        size = 0
        rpcFn("napp.storageClear", {}).catch(() => {})
      }
    }
    // localStorage.foo / localStorage["foo"]: reads hit the store,
    // writes go through setItem (so they persist + enforce quota)
    const proxied = new Proxy(storage, {
      get(t, p, r) {
        if (typeof p === "string" && !(p in t) && store.has(p)) return store.get(p)
        return Reflect.get(t, p, r)
      },
      set(t, p, v, r) {
        if (typeof p === "string" && !(p in t)) {
          t.setItem(p, v)
          return true
        }
        return Reflect.set(t, p, v, r)
      },
      deleteProperty(t, p) {
        if (typeof p === "string" && store.has(p)) {
          t.removeItem(p)
          return true
        }
        return Reflect.deleteProperty(t, p)
      },
      has(t, p) {
        if (typeof p === "string" && store.has(p)) return true
        return Reflect.has(t, p)
      },
      ownKeys(t) {
        return Reflect.ownKeys(t).concat(Array.from(store.keys()).filter(k => !(k in t)))
      },
      getOwnPropertyDescriptor(t, p) {
        if (typeof p === "string" && store.has(p) && !(p in t)) {
          return { configurable: true, enumerable: true, value: store.get(p), writable: true }
        }
        return Reflect.getOwnPropertyDescriptor(t, p)
      }
    })
    // seed the named properties for keys present at load
    for (const k of store.keys()) {
      try {
        Object.defineProperty(storage, k, {
          configurable: true,
          enumerable: true,
          get: () => (store.has(k) ? store.get(k) : undefined),
          set: nv => storage.setItem(k, nv)
        })
      } catch {}
    }
    const fireStorageEvent = (op, k, oldV, newV) => {
      let evt = null
      const init = {
        key: op === "clear" ? null : k,
        oldValue: oldV === undefined ? null : oldV,
        newValue: newV === undefined ? null : newV,
        url: String((typeof location !== "undefined" && location.href) || ""),
        storageArea: window.localStorage
      }
      try {
        evt = new StorageEvent("storage", init)
      } catch {
        try {
          evt = document.createEvent("StorageEvent")
          if (evt && evt.initStorageEvent) {
            evt.initStorageEvent(
              "storage", false, false,
              init.key, init.oldValue, init.newValue, init.url, init.storageArea
            )
          } else {
            evt = null
          }
        } catch {
          evt = null
        }
      }
      if (evt) {
        try {
          window.dispatchEvent(evt)
        } catch {}
      }
    }
    // Host → napp hook: apply a mutation another window of the same napp
    // made. Same store surgery as the methods above, but no rpc echo (the
    // backend already has it), plus the storage event browsers fire in
    // every other document sharing the store.
    window.__bridge_storage_apply = function (op, k, v) {
      try {
        if (op === "set") {
          k = String(k)
          v = String(v)
          const had = store.has(k)
          const old = had ? store.get(k) : null
          if (had && old === v) {
            fireStorageEvent(op, k, old, v)
            return
          }
          let delta = byteLen(k) + byteLen(v)
          if (had) delta -= byteLen(k) + byteLen(old)
          // quota is enforced on the write path; a synced op always lands
          // so siblings converge with the backend instead of forking
          if (!had) {
            try {
              Object.defineProperty(storage, k, {
                configurable: true,
                enumerable: true,
                get: () => (store.has(k) ? store.get(k) : undefined),
                set: nv => storage.setItem(k, nv)
              })
            } catch {}
          }
          store.set(k, v)
          size += delta
          try {
            if (window.__nappStorage && typeof window.__nappStorage === "object") {
              window.__nappStorage[k] = v
            }
          } catch {}
          fireStorageEvent(op, k, old, v)
        } else if (op === "remove") {
          k = String(k)
          if (!store.has(k)) return
          const old = store.get(k)
          size -= byteLen(k) + byteLen(old)
          store.delete(k)
          try {
            delete storage[k]
          } catch {}
          try {
            if (window.__nappStorage && typeof window.__nappStorage === "object") {
              delete window.__nappStorage[k]
            }
          } catch {}
          fireStorageEvent(op, k, old, null)
        } else if (op === "clear") {
          if (store.size === 0) return
          for (const key of Array.from(store.keys())) {
            try {
              delete storage[key]
            } catch {}
          }
          store.clear()
          size = 0
          try {
            window.__nappStorage = {}
          } catch {}
          fireStorageEvent(op, null, null, null)
        }
      } catch {}
    }
    try {
      Object.defineProperty(window, "localStorage", {
        value: proxied,
        configurable: true,
        enumerable: true,
        writable: false
      })
    } catch {
      // non-configurable native (some webviews): patch its methods in
      // place so napp code still lands on our store
      try {
        const native = window.localStorage
        native.clear()
        for (const k of store.keys()) native.setItem(k, store.get(k))
        native.key = storage.key.bind(storage)
        native.getItem = storage.getItem.bind(storage)
        native.setItem = storage.setItem.bind(storage)
        native.removeItem = storage.removeItem.bind(storage)
        native.clear = storage.clear.bind(storage)
      } catch {}
    }
  } catch {}
  }

  // This runs inside every napp's webview and is the whole of what a napp can
  // see of the launcher: window.nostr, window.nostrdb and window.napp, as
  // described in env.d.ts. Everything that needs the network, the user's key
  // or the local eventstore is an rpc to the Go host; the bech32/hex helpers
  // below are pure, so they stay here and answer synchronously.

  const storeSubCallbacks = new Map()
  const subCallbacks = new Map()
  const actionHandlers = []
  let serial = 0

  // ── talking to the host ─────────────────────────────────────────
  // Two shells inject this same file. The desktop's webview binds a
  // promise-returning __bridge_rpc; on Android there is a web message channel
  // instead (__verdanaHost), which answers with a {t:"resp", id, …} message.
  // Nothing below this closure knows which one it got.
  const rpc = (() => {
    const decode = value => {
      const val = typeof value === "string" ? JSON.parse(value) : value
      if (val && val.__bridge_error) throw new Error(val.__bridge_error)
      return val
    }
    const encode = params => (params !== undefined ? JSON.stringify(params) : "null")

    if (typeof window.__bridge_rpc === "function") {
      const bound = window.__bridge_rpc
      // The native transport under this binding is host-wide (every frame of
      // every document in the window can postMessage it), so the shell hands
      // the page a capability secret and expects it on every call. Capture
      // and delete immediately: nothing left on window for a frame or a
      // navigated-away document to reuse.
      const token = typeof window.__verdana_rpc_token === "string" ? window.__verdana_rpc_token : ""
      try { delete window.__verdana_rpc_token } catch {}
      try { delete window.__bridge_rpc } catch {}
      return (method, params) => bound(token, method, encode(params)).then(decode)
    }

    const port = window.__verdanaHost
    if (!port) return () => Promise.reject(new Error("no napp host to talk to"))

    const pending = new Map()
    let rpcSerial = 0
    port.onmessage = event => {
      let msg
      try {
        msg = JSON.parse(typeof event.data === "string" ? event.data : "")
      } catch {
        return
      }
      const waiter = msg && pending.get(msg.id)
      if (!waiter) return
      pending.delete(msg.id)
      if (msg.error) {
        waiter.reject(new Error(msg.error))
        return
      }
      // msg.result is already a value here (it came embedded in the resp
      // object), not JSON text like __bridge_rpc gives: parsing it again
      // would break every rpc that answers with a string
      waiter.resolve(msg.result === undefined ? null : msg.result)
    }
    return (method, params) =>
      new Promise((resolve, reject) => {
        const id = ++rpcSerial
        pending.set(id, { resolve, reject })
        port.postMessage(JSON.stringify({ t: "rpc", id, method, params: encode(params) }))
      })
  })()

  // The webviews can't use their native localStorage: on desktop every
  // window is a fresh origin, on Android every window is its own
  // per-instance origin. The host seeds window.__nappStorage with the
  // napp's JSON file at document-start; the shim above runs synchronously
  // from it and mutations merge back through the napp.storage* rpcs.
  installCustomStorage(rpc)

  // ── host → napp hooks ───────────────────────────────────────────
  window.__bridge_store_callback = function (callbackId, eventJSON) {
    const cb = storeSubCallbacks.get(callbackId)
    if (!cb) return
    try {
      cb(JSON.parse(eventJSON))
    } catch {}
  }

  window.__bridge_sub_callback = function (callbackId, msgJSON) {
    const cbs = subCallbacks.get(callbackId)
    if (!cbs) return
    let msg
    try {
      msg = JSON.parse(msgJSON)
    } catch {
      return
    }
    try {
      if (msg.type === "eose") cbs.eoseEventsCallback?.(msg.events || [])
      else if (msg.type === "event") cbs.liveEventCallback?.(msg.event)
      else if (msg.type === "closed") {
        subCallbacks.delete(callbackId)
        cbs.closedCallback?.(msg.reasons || {})
      }
    } catch (err) {
      console.error("[napp] subscription callback threw", err)
    }
  }

  // ── The napp's own history ──────────────────────────────────────────
  // The entries live in this array, and the real history only ever holds the
  // current one (replaceState), which keeps location reading as usual: that
  // way the bridge knows the whole list — the browser only shows the current
  // entry — and the launcher can keep it, replay it and step back to where
  // the napp was. Every entry gets its index as __action_popstate_idx, so
  // popstate handlers can tell back from forward.
  const popstateIdx = "__action_popstate_idx"
  // The real entry's state is the whole list, under this key: it outlives a
  // reload the napp does itself (location.reload() can't be wrapped), so the
  // next document picks up where this one was. history.state is patched to
  // read the current entry's own state instead.
  const stackKey = "__napp_history"
  const realReplace = history.replaceState.bind(history)
  const realStateGet = Object.getOwnPropertyDescriptor(History.prototype, "state").get
  const withIdx = (state, idx) =>
    state === null || typeof state === "object" ? { ...(state || {}), [popstateIdx]: idx } : state
  // The action an entry stands for, for the launcher: the one the launcher
  // dispatched into it (as it was sent, before view resolution), or the
  // napp's own { action: { name, payload } } state.
  const actionOf = state => {
    const a = state && state.action
    return a && typeof a.name === "string" && a.name ? { name: a.name, payload: a.payload } : null
  }

  // A list found in the real state is this window's, from before the napp
  // reloaded itself. Otherwise this is a fresh start: a new window, or one
  // reopened, which the launcher then replays its actions into.
  let entries
  let pos
  const saved = (() => {
    const raw = realStateGet.call(history)
    return raw && typeof raw === "object" ? raw[stackKey] : null
  })()
  if (
    saved &&
    Array.isArray(saved.entries) &&
    Number.isInteger(saved.pos) &&
    saved.pos >= 0 &&
    saved.pos < saved.entries.length
  ) {
    entries = saved.entries
    pos = saved.pos
  } else {
    const state = withIdx(realStateGet.call(history), 0)
    entries = [{ state, url: location.href, action: actionOf(state) }]
    pos = 0
  }
  try {
    Object.defineProperty(History.prototype, "state", {
      configurable: true,
      enumerable: true,
      get() {
        const raw = realStateGet.call(this)
        return raw && typeof raw === "object" && stackKey in raw ? entries[pos].state : raw
      }
    })
  } catch {}

  // Writes the list into the real entry, at the current entry's location.
  // Too big to keep whole (the browser caps a state's size), the current
  // entry alone goes: a reload then keeps where the napp is, not how it got
  // there.
  function save(title) {
    const url = entries[pos].url
    try {
      realReplace({ [stackKey]: { entries, pos } }, title ?? "", url)
    } catch (err) {
      if (err?.name === "SecurityError") throw err
      realReplace({ [stackKey]: { entries: [entries[pos]], pos: 0 } }, title ?? "", url)
    }
  }
  // An entry as the napp's pushState/replaceState hands it: its state cloned
  // (and an uncloneable one thrown, as the real call would) and its url
  // resolved, before anything changed.
  function makeEntry(state, url, idx, action) {
    const cloned = structuredClone(withIdx(state, idx))
    const href = url == null ? location.href : new URL(url, location.href).href
    return { state: cloned, url: href, action: action ?? actionOf(cloned) }
  }
  // Applies a change to the list and writes it, or puts the list back as it
  // was if the real call refuses it (a url off the napp's origin, say).
  function commit(change, title) {
    const before = { entries: entries.slice(), pos }
    change()
    try {
      save(title)
    } catch (err) {
      entries = before.entries
      pos = before.pos
      throw err
    }
    report()
  }
  save()

  // The index the popstate being dispatched comes from, while it runs.
  let firingFrom = null

  // Where the napp is, as the launcher keeps it: the actions of its entries
  // in order and how many of them are ahead of the current one — what a
  // reopen replays. Sent only when it changed.
  let lastReport = ""
  function report() {
    const actions = []
    let ahead = 0
    entries.forEach((e, i) => {
      if (!e.action) return
      actions.push({ name: e.action.name, payload: e.action.payload === undefined ? null : e.action.payload })
      if (i > pos) ahead++
    })
    let key
    try {
      key = JSON.stringify([actions, ahead])
    } catch {
      return // a payload that can't be serialized stays the napp's own business
    }
    if (key === lastReport) return
    lastReport = key
    rpc("napp.history", { actions, ahead }).catch(() => {})
  }
  // Back on this document from another one (the webview's own back): its
  // list is the window's again.
  window.addEventListener("pageshow", e => {
    if (!e.persisted) return
    lastReport = ""
    report()
  })

  function pushEntry(state, title, url, action) {
    const entry = makeEntry(state, url, pos + 1, action)
    commit(() => {
      entries = entries.slice(0, pos + 1)
      entries.push(entry)
      pos++
    }, title)
  }

  function firePopstate(state, from) {
    firingFrom = from
    try {
      window.dispatchEvent(new PopStateEvent("popstate", { state }))
    } finally {
      firingFrom = null
    }
  }

  // Moves through the list; false when there is nowhere to go, so the
  // window's back can leave the page (or the window) instead.
  function go(delta) {
    delta = Math.trunc(Number(delta)) || 0
    if (!delta) {
      location.reload()
      return true
    }
    const to = pos + delta
    if (to < 0 || to >= entries.length) return false
    const from = pos
    commit(() => {
      pos = to
    })
    const state = history.state
    // popstate comes after the call returns, as the browser's does.
    setTimeout(() => firePopstate(state, from))
    return true
  }

  history.pushState = function (state, title, url) {
    pushEntry(state, title, url)
  }
  history.replaceState = function (state, title, url) {
    const entry = makeEntry(state, url, pos)
    commit(() => {
      entries = entries.slice()
      entries[pos] = entry
    }, title)
  }
  history.back = () => void go(-1)
  history.forward = () => void go(1)
  history.go = delta => void go(delta)
  try {
    Object.defineProperty(history, "length", { configurable: true, get: () => entries.length })
  } catch {}

  // The window's back button (Android) and the launcher putting a replayed
  // history back where it was ("go").
  window.__bridge_nav = function (dir, delta) {
    if (dir === "back") return go(-1)
    if (dir === "forward") return go(1)
    if (dir === "go") return go(delta)
    return false
  }

  // recordJSON is the action as the launcher was asked for it (before view
  // resolution): what the window's history keeps for the launcher.
  window.__bridge_dispatch_action = function (id, name, payloadJSON, idx, recordJSON) {
    let payload = null
    try {
      payload = payloadJSON ? JSON.parse(payloadJSON) : null
    } catch {}
    let record = null
    try {
      record = recordJSON ? actionOf({ action: JSON.parse(recordJSON) }) : null
    } catch {}

    // A handler was registered with registerAction(): it is the only way to
    // give the caller a result back.
    if (typeof idx === "number" && idx >= 0) {
      const fn = actionHandlers[idx] && actionHandlers[idx][1]
      if (fn) {
        Promise.resolve()
          .then(() => fn(name, payload))
          .then(
            result => rpc("napp.dispatchResult", { id, result: result === undefined ? null : result }),
            err => rpc("napp.dispatchResult", { id, error: String((err && err.message) || err) })
          )
          .catch(() => {})
      }
    }

    // Either way the action becomes a history entry, so napps can handle it
    // through popstate and participate in back/forward.
    const from = pos
    pushEntry({ action: { name, payload } }, "", location.href, record)
    firePopstate(history.state, from)
  }

  // The launcher's theme arrives twice: as window.__nappTheme, injected
  // before this script on every page load, and as a __bridge_theme_change
  // call whenever the user switches it while the napp is open.
  function applyTheme(theme, vars) {
    if (typeof vars === "string") {
      try {
        vars = vars ? JSON.parse(vars) : null
      } catch {
        vars = null
      }
    }
    window.__nappTheme = { name: theme, vars: vars || {} }

    const root = document.documentElement
    if (!root) {
      // too early (no <html> yet): retry as soon as there is a document
      document.addEventListener("DOMContentLoaded", () => applyTheme(theme, vars), { once: true })
      return
    }
    if (theme) {
      root.dataset.theme = theme
      root.style.colorScheme = theme === "dark" ? "dark" : "light"
    }
    if (vars) for (const key in vars) root.style.setProperty("--" + key, vars[key])

    // for napps that paint outside CSS (canvas, inline svg, charts)
    window.dispatchEvent(new CustomEvent("napp-theme-change", { detail: { theme, vars: vars || {} } }))
  }

  window.__bridge_theme_change = applyTheme

  window.nostr = {
    getPublicKey: () => rpc("getPublicKey"),
    signEvent: evt => rpc("signEvent", evt),
    nip04: {
      encrypt: (pubkey, plaintext) => rpc("nip04.encrypt", { pubkey, plaintext }),
      decrypt: (pubkey, ciphertext) => rpc("nip04.decrypt", { pubkey, ciphertext })
    },
    nip44: {
      encrypt: (pubkey, plaintext) => rpc("nip44.encrypt", { pubkey, plaintext }),
      decrypt: (pubkey, ciphertext) => rpc("nip44.decrypt", { pubkey, ciphertext })
    }
  }

  window.nostrdb = {
    add: event => rpc("nostrdb.add", { event }),
    query: filters => rpc("nostrdb.query", { filters }),
    count: filters => rpc("nostrdb.count", { filters }),
    event: id => rpc("nostrdb.event", { id }),
    remove: ids => rpc("nostrdb.remove", { ids }),
    replaceable: (kind, author, identifier) =>
      rpc("nostrdb.replaceable", { kind, author, identifier }),
    // Every event saved to the store from now on that matches filters (one or
    // an array), one by one. What is already stored comes from query().
    // Leaving the loop (break, return, throw) ends the subscription.
    subscribe: async function* (filters) {
      const callbackId = serial++
      const queue = []
      let wake = null
      storeSubCallbacks.set(callbackId, event => {
        queue.push(event)
        wake?.()
      })
      try {
        await rpc("nostrdb.subscribe", { filters, callbackId })
        while (true) {
          while (queue.length) yield queue.shift()
          await new Promise(resolve => (wake = resolve))
          wake = null
        }
      } finally {
        storeSubCallbacks.delete(callbackId)
        rpc("nostrdb.unsubscribe", { callbackId }).catch(() => {})
      }
    },
    supports: async () => []
  }

  // A subscription on the host (napp.subscribe, napp.outbox): everything
  // stored comes in one go to eoseEventsCallback, then each new event to
  // liveEventCallback. Answers the closer.
  function hostSubscription(method, params, opts) {
    const { label, maxEoseTimeout, eoseEventsCallback, liveEventCallback, closedCallback } =
      opts || {}
    const callbackId = serial++
    subCallbacks.set(callbackId, { eoseEventsCallback, liveEventCallback, closedCallback })
    rpc(method, { ...params, label, maxEoseTimeout, callbackId }).catch(err => {
      const cbs = subCallbacks.get(callbackId)
      if (!cbs) return
      subCallbacks.delete(callbackId)
      console.error("[napp] subscription failed", err)
      const reason = "error: " + String(err?.message || err)
      try {
        const relays = params.relays || [""]
        cbs.closedCallback?.(Object.fromEntries(relays.map(url => [url, reason])))
      } catch {}
    })
    return () => {
      if (!subCallbacks.delete(callbackId)) return
      rpc("napp.unsubscribe", { callbackId }).catch(() => {})
    }
  }

  // A plain REQ to exactly these relays.
  function subscribe(relays, filter, opts) {
    return hostSubscription("napp.subscribe", { relays, filter }, opts)
  }

  // ── bech32 / nip19 (sync, pure) ─────────────────────────────────
  const CHARSET = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
  const CHARMAP = {}
  for (let i = 0; i < CHARSET.length; i++) CHARMAP[CHARSET[i]] = i
  const GEN = [0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3]

  function polymod(values) {
    let chk = 1
    for (let p = 0; p < values.length; p++) {
      const top = chk >>> 25
      chk = ((chk & 0x1ffffff) << 5) ^ values[p]
      for (let i = 0; i < 5; i++) if ((top >>> i) & 1) chk ^= GEN[i]
    }
    return chk >>> 0
  }

  function hrpExpand(hrp) {
    const out = []
    for (let i = 0; i < hrp.length; i++) out.push(hrp.charCodeAt(i) >>> 5)
    out.push(0)
    for (let i = 0; i < hrp.length; i++) out.push(hrp.charCodeAt(i) & 31)
    return out
  }

  function bech32Decode(str) {
    if (typeof str !== "string") return null
    if (str !== str.toLowerCase() && str !== str.toUpperCase()) return null
    const s = str.toLowerCase()
    const pos = s.lastIndexOf("1")
    if (pos < 1 || pos + 7 > s.length) return null
    const data = []
    for (let i = pos + 1; i < s.length; i++) {
      const v = CHARMAP[s[i]]
      if (v === undefined) return null
      data.push(v)
    }
    const hrp = s.slice(0, pos)
    if (polymod(hrpExpand(hrp).concat(data)) !== 1) return null
    return { hrp, words: data.slice(0, data.length - 6) }
  }

  function checksum(hrp, data) {
    const mod = polymod(hrpExpand(hrp).concat(data, [0, 0, 0, 0, 0, 0])) ^ 1
    const out = []
    for (let i = 0; i < 6; i++) out.push((mod >>> (5 * (5 - i))) & 31)
    return out
  }

  function bech32Encode(hrp, data) {
    const combined = data.concat(checksum(hrp, data))
    let s = hrp + "1"
    for (let i = 0; i < combined.length; i++) s += CHARSET[combined[i]]
    return s
  }

  function convertBits(data, from, to, pad) {
    let acc = 0
    let bits = 0
    const out = []
    const maxv = (1 << to) - 1
    for (let i = 0; i < data.length; i++) {
      const value = data[i]
      if (value < 0 || value >>> from) return null
      acc = ((acc << from) | value) >>> 0
      bits += from
      while (bits >= to) {
        bits -= to
        out.push((acc >>> bits) & maxv)
      }
    }
    if (pad) {
      if (bits > 0) out.push((acc << (to - bits)) & maxv)
    } else if (bits >= from || (acc << (to - bits)) & maxv) {
      return null
    }
    return out
  }

  const bytesToHex = bytes => {
    let s = ""
    for (let i = 0; i < bytes.length; i++) s += (bytes[i] & 255).toString(16).padStart(2, "0")
    return s
  }

  const hexToBytes = hex => {
    if (typeof hex !== "string" || hex.length % 2) throw new Error("invalid hex")
    const out = new Uint8Array(hex.length / 2)
    for (let i = 0; i < out.length; i++) out[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16)
    return out
  }

  const utf8Decode = b => new TextDecoder().decode(new Uint8Array(b))
  const utf8Encode = s => new TextEncoder().encode(s)
  const uint32be = b => ((b[0] << 24) | (b[1] << 16) | (b[2] << 8) | b[3]) >>> 0
  const be32 = n => new Uint8Array([(n >>> 24) & 255, (n >>> 16) & 255, (n >>> 8) & 255, n & 255])

  function parseTLV(bytes) {
    const result = {}
    let i = 0
    while (i + 1 < bytes.length) {
      const t = bytes[i++]
      const l = bytes[i++]
      if (i + l > bytes.length) break
      ;(result[t] = result[t] || []).push(bytes.slice(i, i + l))
      i += l
    }
    return result
  }

  function encodeTLV(entries) {
    const parts = []
    for (let e = 0; e < entries.length; e++) {
      const v = entries[e][1]
      parts.push(entries[e][0], v.length)
      for (let i = 0; i < v.length; i++) parts.push(v[i])
    }
    return parts
  }

  function nip19Decode(bech) {
    const dec = bech32Decode(bech)
    if (!dec) throw new Error("invalid bech32")
    const bytes = convertBits(dec.words, 5, 8, false)
    if (!bytes) throw new Error("invalid bech32 data")
    const type = dec.hrp
    if (type === "npub" || type === "note" || type === "nsec") {
      return { type, data: bytesToHex(bytes) }
    }
    const tlv = parseTLV(bytes)
    if (type === "nprofile") {
      if (!tlv[0]) throw new Error("nprofile missing pubkey")
      return {
        type,
        data: { pubkey: bytesToHex(tlv[0][0]), relays: (tlv[1] || []).map(utf8Decode) }
      }
    }
    if (type === "nevent") {
      if (!tlv[0]) throw new Error("nevent missing id")
      return {
        type,
        data: {
          id: bytesToHex(tlv[0][0]),
          relays: (tlv[1] || []).map(utf8Decode),
          author: tlv[2] ? bytesToHex(tlv[2][0]) : undefined,
          kind: tlv[3] ? uint32be(tlv[3][0]) : undefined
        }
      }
    }
    if (type === "naddr") {
      if (!tlv[0] || !tlv[2] || !tlv[3]) throw new Error("invalid naddr")
      return {
        type,
        data: {
          identifier: utf8Decode(tlv[0][0]),
          pubkey: bytesToHex(tlv[2][0]),
          kind: uint32be(tlv[3][0]),
          relays: (tlv[1] || []).map(utf8Decode)
        }
      }
    }
    throw new Error("unsupported prefix: " + type)
  }

  const encodeBytes = (hrp, bytes) => bech32Encode(hrp, convertBits(Array.from(bytes), 8, 5, true))
  const npubEncode = hex => encodeBytes("npub", hexToBytes(hex))

  // nostr-tools emits TLV types in reverse order (3,2,1,0); match it so our
  // strings are byte-identical to the library's.
  function neventEncode(p) {
    const entries = []
    if (p.kind != null) entries.push([3, be32(p.kind)])
    if (p.author) entries.push([2, hexToBytes(p.author)])
    for (const r of p.relays || []) entries.push([1, utf8Encode(r)])
    entries.push([0, hexToBytes(p.id)])
    return encodeBytes("nevent", encodeTLV(entries))
  }

  // noteEncode is an alias for neventEncode({id}): napps get nevents.
  const noteEncode = id => neventEncode({ id })

  function naddrEncode(p) {
    const entries = [
      [3, be32(p.kind)],
      [2, hexToBytes(p.pubkey)]
    ]
    for (const r of p.relays || []) entries.push([1, utf8Encode(r)])
    entries.push([0, utf8Encode(p.identifier || "")])
    return encodeBytes("naddr", encodeTLV(entries))
  }

  const isHex64 = s => typeof s === "string" && /^[0-9a-f]{64}$/i.test(s)

  function parseCoordinate(coord) {
    if (typeof coord !== "string") return null
    const a = coord.indexOf(":")
    const b = coord.indexOf(":", a + 1)
    if (a < 0 || b < 0) return null
    const kind = Number(coord.slice(0, a))
    const pubkey = coord.slice(a + 1, b)
    if (!Number.isInteger(kind) || !isHex64(pubkey)) return null
    return { kind, pubkey, identifier: coord.slice(b + 1) }
  }

  const formatCoordinate = c => `${c.kind}:${c.pubkey}:${c.identifier}`

  function satsFromBolt11(invoice) {
    if (typeof invoice !== "string") return null
    const s = invoice.toLowerCase().trim()
    const pos = s.lastIndexOf("1")
    if (pos < 0) return null
    const m = /^ln(?:bc|tbs?|bcrt|sb)(\d*)([munp]?)$/.exec(s.slice(0, pos))
    if (!m) return null
    if (!m[1]) return 0 // amountless invoice
    const factor = { m: 1e-3, u: 1e-6, n: 1e-9, p: 1e-12 }[m[2]] ?? 1
    return Math.round(parseInt(m[1], 10) * factor * 1e8)
  }

  // ── saveFile encoding ───────────────────────────────────────────
  // The rpc carries JSON, so bytes travel base64-encoded.
  async function toBase64(data) {
    let bytes
    if (data instanceof Blob) bytes = new Uint8Array(await data.arrayBuffer())
    else if (data instanceof ArrayBuffer) bytes = new Uint8Array(data)
    else if (ArrayBuffer.isView(data)) bytes = new Uint8Array(data.buffer, data.byteOffset, data.byteLength)
    else if (typeof data === "string") bytes = new TextEncoder().encode(data)
    else throw new Error("data must be a Blob, ArrayBuffer, view or string")

    let binary = ""
    const chunk = 0x8000
    for (let i = 0; i < bytes.length; i += chunk) {
      binary += String.fromCharCode.apply(null, bytes.subarray(i, i + chunk))
    }
    return btoa(binary)
  }

  if (window.__nappTheme) applyTheme(window.__nappTheme.name, window.__nappTheme.vars)

  // Merged, not assigned: a napp that asked for the ui kit got
  // window.napp.ui from the script before this one, and it has to survive.
  window.napp = Object.assign(window.napp || {}, {
    instance: window.name,

    // ── inter-app calling ───────────────────────────────────────
    // opts: { instance } routes straight into an already-open window.
    action: (name, payload, opts) =>
      rpc("napp.action", { name, payload: payload === undefined ? null : payload, options: opts || {} }),

    registerAction(pattern, fn) {
      if (typeof pattern !== "string" || !pattern) {
        throw new Error("window.napp.registerAction: pattern is required")
      }
      let idx
      if (typeof fn === "function") {
        idx = actionHandlers.length
        actionHandlers.push([pattern, fn])
      }
      rpc("napp.registerAction", { pattern, idx }).catch(err =>
        console.error("[napp] registerAction failed", err)
      )
    },

    log: message => rpc("napp.log", { message: String(message) }).catch(() => false),

    close: () => {
      rpc("napp.close").catch(() => {})
    },

    link: url => {
      rpc("napp.link", String(url)).catch(err => console.error("[napp] link failed", err))
    },

    // Bring these authors' events of these kinds between since and until into
    // the store from their write relays. See env.d.ts.
    sync: (authors, kinds, { since, until, limit } = {}) =>
      rpc("napp.sync", { authors, kinds, since, until, limit }),
    // A live subscription to filter (which must have authors) on each
    // author's write relays. Same opts as utils.subscribe.
    outbox: (filter, opts) => {
      const close = hostSubscription("napp.outbox", { filter }, opts)
      return { close }
    },

    nip19: { decode: nip19Decode, npubEncode, noteEncode, neventEncode, naddrEncode },
    fx: { isHex64, parseCoordinate, formatCoordinate, satsFromBolt11 },

    utils: {
      // ── NIP-51 lists ─────────────────────────────
      loadRelayList: user => rpc("napp.loadRelayList", user),
      loadFollowsList: user => rpc("napp.loadFollowsList", user),
      loadMuteList: user => rpc("napp.loadMuteList", user),
      loadBookmarks: user => rpc("napp.loadBookmarks", user),
      loadPins: user => rpc("napp.loadPins", user),
      loadBlossomServers: user => rpc("napp.loadBlossomServers", user),
      loadEmojis: user => rpc("napp.loadEmojis", user),
      loadFavoriteRelays: user => rpc("napp.loadFavoriteRelays", user),
      loadBlockedRelays: user => rpc("napp.loadBlockedRelays", user),
      loadSearchRelays: user => rpc("napp.loadSearchRelays", user),
      loadDmRelays: user => rpc("napp.loadDmRelays", user),
      loadWikiAuthors: user => rpc("napp.loadWikiAuthors", user),
      loadWikiRelays: user => rpc("napp.loadWikiRelays", user),
      loadFavoriteFollowSets: user => rpc("napp.loadFavoriteFollowSets", user),
      loadFavoriteScrolls: user => rpc("napp.loadFavoriteScrolls", user),
      loadProfileBadges: user => rpc("napp.loadProfileBadges", user),
      loadSimpleGroups: user => rpc("napp.loadSimpleGroups", user),
      loadGitAuthors: user => rpc("napp.loadGitAuthors", user),
      loadGitRepositories: user => rpc("napp.loadGitRepositories", user),
      loadMediaFollows: user => rpc("napp.loadMediaFollows", user),
      loadFavoritePodcasts: user => rpc("napp.loadFavoritePodcasts", user),
      loadAuthoredPodcasts: user => rpc("napp.loadAuthoredPodcasts", user),

      // ── composite helpers ────────────────────────
      fetchFavoriteRelaysWithSets: user => rpc("napp.fetchFavoriteRelaysWithSets", user),
      fetchEmojisWithSets: user => rpc("napp.fetchEmojisWithSets", user),
      fetchFavoriteFollowSetsWithSets: user => rpc("napp.fetchFavoriteFollowSetsWithSets", user),
      fetchInstalledSlashCommands: user => rpc("napp.fetchInstalledSlashCommands", user),

      // ── addressable sets ─────────────────────────
      loadFollowSets: user => rpc("napp.loadFollowSets", user),
      loadRelaySets: user => rpc("napp.loadRelaySets", user),
      loadEmojiSets: user => rpc("napp.loadEmojiSets", user),

      // ── relays ───────────────────────────────────
      loadRelayInfo: url => rpc("napp.loadRelayInfo", url),
      subscribe,

      // ── metadata + search ────────────────────────
      loadNostrUser: request => rpc("napp.loadNostrUser", request),
      searchUserLocal: term => rpc("napp.searchUserLocal", String(term ?? "")),
      searchUser: term => rpc("napp.searchUser", String(term ?? "")),

      // ── event fetching ───────────────────────────
      // code: nip19 code / `nostr:` URI / bare hex id, or a decoded pointer
      // ({id,…} for nevent, {identifier,pubkey,kind,…} for naddr)
      loadEvent: (code, relays, author) => rpc("napp.loadEvent", { code, relays, author }),
      loadEvents: ids => rpc("napp.loadEvents", ids),
      verifyEvent: event => rpc("napp.verifyEvent", event),

      // ── throwaway keys ───────────────────────────
      // For ephemeral/anonymous identities, never the user's key — so no
      // permission prompt. (In this launcher the keypair is made by the host
      // process, which is the same trust domain as this webview.)
      generateKey: () => rpc("napp.generateKey"),
      signWithKey: (event, sk) => rpc("napp.signWithKey", { event, sk }),

      // ── files + clipboard ────────────────────────
      saveFile: async (name, data, type) =>
        rpc("napp.saveFile", { name: String(name), data: await toBase64(data), type }),
      copyText: text => rpc("napp.copyText", { text: String(text) }),

      // ── publishing ───────────────────────────────
      publish: (event, relays) => rpc("napp.publish", { event, relays })
    },

    // ── dev, with `requires: ["dev"]` ────────────────
    dev: {
      // Install (or replace) a local app from files: [{ path, data, type? }],
      // data a Blob, ArrayBuffer, typed array or string, metadata.json among
      // them. Resolves to { nappId }, or null if the user said no.
      installLocal: async files =>
        rpc("napp.dev.installLocal", {
          files: await Promise.all(
            Array.from(files || [], async f => ({
              path: String(f.path),
              data: await toBase64(f.data),
              type: f.type
            }))
          )
        })
    }
  })
  // the index of the entry the popstate being handled comes from
  Object.defineProperty(window.napp, "__popstate_last_idx", {
    configurable: true,
    get: () => firingFrom ?? pos
  })
})()
