package com.verdana.app

import android.annotation.SuppressLint
import android.content.Context
import android.graphics.Bitmap
import android.net.Uri
import android.view.ViewGroup
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.webkit.JavaScriptReplyProxy
import androidx.webkit.WebViewCompat
import androidx.webkit.WebViewCompat.WebMessageListener
import mobile.Mobile
import java.io.File
import java.io.IOException

// A NappWebView is one napp window on Android: a WebView that serves the
// napp's files from a per-instance https origin, injects the same bridge.js
// the desktop does, and speaks the backend's wire protocol over a web message
// channel (window.__verdanaHost).
//
// The wire messages themselves (resp/eval/action/theme/close) are interpreted
// in applyMessage, mirroring the desktop's child process.

object NappOrigins {
    private const val DOMAIN = "napp.verdana"

    // originFor gives every instance its own https origin, the way the
    // desktop gives every napp its own process: same-origin files, isolated
    // local storage, and a web message listener scoped to exactly it.
    fun hostFor(instance: String): String {
        val label = instance.filter { it.isLetterOrDigit() || it == '-' }.lowercase()
        return "$label.$DOMAIN"
    }

    fun originFor(instance: String): String = "https://" + hostFor(instance)
}

class NappWebView(
    private val activity: Context,
    val instance: String,
    val name: String,
    private val spec: WindowSpec,
    private val onClose: () -> Unit,
    private val onRendererGone: (crashed: Boolean) -> Unit,
) {
    val view: WebView = WebView(activity)

    // replyProxy is the channel back into the page; it exists from the first
    // main-frame message on. Messages sent before it shows are queued.
    private var proxy: JavaScriptReplyProxy? = null
    private val outbox = ArrayDeque<String>()

    // onPullVerdict hears, on every touchstart, whether what is under the
    // finger is scrolled to its top (see PullToReload)
    var onPullVerdict: ((Boolean) -> Unit)? = null

    init {
        @SuppressLint("SetJavaScriptEnabled")
        val settings = view.settings
        settings.javaScriptEnabled = true
        settings.domStorageEnabled = true
        settings.allowFileAccess = false
        settings.allowContentAccess = false
        settings.javaScriptCanOpenWindowsAutomatically = false
        settings.mediaPlaybackRequiresUserGesture = true

        view.setBackgroundColor(android.graphics.Color.TRANSPARENT)

        // Compose's AndroidView leaves a view with wrap_content layout
        // params, and a WebView whose height is wrap_content sizes its
        // viewport to its content: 100vh/100dvh then collapse to whatever
        // little sits at the top. Matching the parent gives it the window's
        // real height.
        view.layoutParams = ViewGroup.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            ViewGroup.LayoutParams.MATCH_PARENT,
        )

        WebViewCompat.addWebMessageListener(
            view,
            "__verdanaHost",
            setOf(NappOrigins.originFor(instance)),
            object : WebMessageListener {
                override fun onPostMessage(
                    view: WebView,
                    message: androidx.webkit.WebMessageCompat,
                    sourceOrigin: android.net.Uri,
                    isMainFrame: Boolean,
                    replyProxy: JavaScriptReplyProxy,
                ) {
                    if (!isMainFrame) return
                    proxy = replyProxy
                    // the page is listening now: anything queued can go
                    while (true) {
                        val pending = synchronized(outbox) { outbox.removeFirstOrNull() } ?: break
                        sendToPage(pending)
                    }
                    val data = message.data
                    if (!data.isNullOrBlank()) {
                        Mobile.handleMessage(instance, data)
                    }
                }
            },
        )

        // the pull-to-reload verdicts, on a channel of their own so the wire
        // protocol never sees them
        WebViewCompat.addWebMessageListener(
            view,
            "__verdanaPull",
            setOf(NappOrigins.originFor(instance)),
            object : WebMessageListener {
                override fun onPostMessage(
                    view: WebView,
                    message: androidx.webkit.WebMessageCompat,
                    sourceOrigin: android.net.Uri,
                    isMainFrame: Boolean,
                    replyProxy: JavaScriptReplyProxy,
                ) {
                    if (isMainFrame) onPullVerdict?.invoke(message.data == "1")
                }
            },
        )

        // isForbiddenRequestHost delegates to the companion object's pure
        // host-string check: the webview must not reach localhost, the
        // emulator dev host, or any IP literal that resolves to a forbidden
        // address. The logic lives in the companion object so a JVM unit
        // test can exercise it without Robolectric.
        fun isForbiddenRequestHost(url: android.net.Uri): Boolean {
            return isForbiddenHost(url.host ?: return false)
        }

        fun forbiddenResponse(): android.webkit.WebResourceResponse =
            android.webkit.WebResourceResponse(
                "text/plain", "utf-8", 403, "Forbidden",
                emptyMap(), java.io.ByteArrayInputStream(ByteArray(0)),
            )

        view.webViewClient = object : WebViewClient() {
            override fun shouldInterceptRequest(
                v: WebView,
                request: WebResourceRequest,
            ): WebResourceResponse? =
                when {
                    // only the napp's own origin is its files
                    isNappOrigin(request.url) -> serve(request.url.path ?: "/")
                    // a web napp must not probe the phone's (or the
                    // emulator host's) local services over cleartext:
                    // loopback, 0.0.0.0/8 and link-local are refused
                    // outright (F-07); everything else goes to the network
                    // as asked, TLS or not, per the network security config
                    isForbiddenRequestHost(request.url) -> forbiddenResponse()
                    else -> null
                }

            override fun shouldOverrideUrlLoading(v: WebView, request: WebResourceRequest): Boolean {
                // Only the napp's exact origin may navigate the main frame.
                // External URLs must use window.napp.link() instead.
                if (!request.isForMainFrame) return false
                return !isNappOrigin(request.url)
            }

            override fun onPageStarted(v: WebView, url: String, favicon: Bitmap?) {
                // nothing: document-start injection already ran
            }

            // Android kills the renderer to reclaim memory (or it crashes),
            // which unhandled takes the whole app down with it. The page is
            // gone either way and this webview is dead; what the window
            // does about it is up to onRendererGone.
            override fun onRenderProcessGone(v: WebView, detail: RenderProcessGoneDetail): Boolean {
                android.util.Log.w("Verdana", "renderer of $instance gone (crashed: ${detail.didCrash()})")
                onRendererGone(detail.didCrash())
                return true
            }
        }

        // everything the page needs before any of its scripts run, on every
        // navigation: identity (window.name), domains, theme, the localStorage
        // seed (per nappId — the native one would be per per-instance
        // origin), the ui kit for the napps that ask for it, and the bridge
        val origin = NappOrigins.originFor(instance)
        val init = "window.name = ${jsString(instance)};" +
            "window.__nappDomains = ${jsStringList(spec.requires)};" +
            storageInitScript(spec.storage) +
            themeInitScript(spec.theme, spec.themeVars)
        WebViewCompat.addDocumentStartJavaScript(
            view,
            "$init\n$PULL_SCRIPT\n${Mobile.uiKit(jsStringList(spec.requires))}\n${Mobile.bridgeJS()}",
            setOf(origin),
        )

        view.loadUrl(origin + "/")
    }

    // ─── backend → page ──────────────────────────────────────────────

    // applyMessage interprets one wire message from the backend, exactly like
    // the desktop child's reader loop does.
    fun applyMessage(msgJSON: String) {
        val m = org.json.JSONObject(msgJSON)
        when (m.optString("t")) {
            "resp" -> sendToPage(msgJSON)
            "eval" -> view.post { view.evaluateJavascript(m.optString("code"), null) }
            "action" -> {
                val idx = if (m.has("idx") && !m.isNull("idx")) m.getLong("idx").toString() else "null"
                val payload = if (m.optString("params").isBlank()) "null" else m.optString("params")
                val code = "window.__bridge_dispatch_action(" +
                    m.optLong("id", -1) + "," + jsString(m.optString("method")) + "," +
                    jsString(payload) + "," + idx + "," + jsString(m.optString("record")) + ")"
                view.post { view.evaluateJavascript(code, null) }
            }
            "theme" -> {
                val name = m.optString("method", "light")
                val vars = m.optString("params", "{}").ifBlank { "{}" }
                val init = themeInitScript(name, vars)
                val code = init +
                    "if (window.__bridge_theme_change) window.__bridge_theme_change(" +
                    jsString(name) + "," + jsString(vars) + ");"
                // both now and on every future (re)load
                WebViewCompat.addDocumentStartJavaScript(
                    view,
                    init,
                    setOf(NappOrigins.originFor(instance)),
                )
                view.post { view.evaluateJavascript(code, null) }
            }
            "close" -> onClose()
        }
    }

    private fun sendToPage(msgJSON: String) {
        val p = proxy ?: run {
            synchronized(outbox) { outbox.addLast(msgJSON) }
            return
        }
        // The port carries strings; the page's rpc resolver keys off `id`.
        view.post {
            try {
                p.postMessage(msgJSON)
            } catch (_: IllegalStateException) {
                // the page went away mid-send; nothing to do
            }
        }
    }

    fun destroy() {
        view.destroy()
    }

    // nappId is which napp this window is running, for the window switcher.
    fun nappId(): String = spec.nappId

    // ─── serving the napp's files ────────────────────────────────────

    // serve maps a request path onto the napp's unpacked directory, with the
    // desktop's SPA fallback: extensionless paths get index.html.
    private fun serve(path: String): WebResourceResponse? {
        val root = File(spec.dir)
        val clean = path.trimStart('/')
        var f = File(root, clean)
        if (f.isDirectory || clean.isBlank()) f = File(root, "index.html")
        if (!f.exists() && !clean.contains('.')) f = File(root, "index.html")
        if (!f.exists() || !f.canonicalFile.startsWith(root.canonicalFile)) return null

        return try {
            val stream = f.inputStream()
            val headers = if (f.name.endsWith(".html")) {
                mapOf("Content-Security-Policy" to "navigate-to 'self'")
            } else {
                emptyMap()
            }
            WebResourceResponse(mimeFor(f.name), null, 200, "OK", headers, stream)
        } catch (_: IOException) {
            null
        }
    }

    private fun isNappOrigin(url: Uri): Boolean =
        url.scheme == "https" &&
            url.host == NappOrigins.hostFor(instance) &&
            (url.port == -1 || url.port == 443)

    private fun mimeFor(name: String): String = when {
        name.endsWith(".html") -> "text/html"
        name.endsWith(".js") -> "text/javascript"
        name.endsWith(".mjs") -> "text/javascript"
        name.endsWith(".css") -> "text/css"
        name.endsWith(".json") -> "application/json"
        name.endsWith(".svg") -> "image/svg+xml"
        name.endsWith(".png") -> "image/png"
        name.endsWith(".jpg") || name.endsWith(".jpeg") -> "image/jpeg"
        name.endsWith(".gif") -> "image/gif"
        name.endsWith(".webp") -> "image/webp"
        name.endsWith(".ico") -> "image/x-icon"
        name.endsWith(".woff") -> "font/woff"
        name.endsWith(".woff2") -> "font/woff2"
        name.endsWith(".ttf") -> "font/ttf"
        name.endsWith(".otf") -> "font/otf"
        name.endsWith(".wasm") -> "application/wasm"
        name.endsWith(".mp3") -> "audio/mpeg"
        name.endsWith(".mp4") -> "video/mp4"
        name.endsWith(".txt") -> "text/plain"
        else -> "application/octet-stream"
    }

    private fun jsString(s: String): String =
        org.json.JSONObject.quote(s ?: "")

    private fun jsStringList(items: List<String>): String =
        org.json.JSONArray(items ?: emptyList<String>()).toString()

    private fun themeInitScript(name: String, varsJSON: String): String {
        val n = name.ifBlank { "light" }
        val vars = varsJSON.ifBlank { "{}" }
        return "window.__nappTheme = {name:" + jsString(n) + ",vars:" + vars + "};"
    }

    private fun storageInitScript(snapshotJSON: String): String {
        val snapshot = snapshotJSON.ifBlank { "{}" }
        return try {
            // validate it is a JSON object; fall back to empty otherwise
            val o = org.json.JSONObject(snapshot)
            "window.__nappStorage = ${o};"
        } catch (_: Exception) {
            "window.__nappStorage = {};"
        }
    }

    companion object {
        // PULL_SCRIPT answers, for every single-finger touch, whether a pull
        // down from there would be a reload: not when anything under the
        // finger is scrolled down, nor when it takes the drags for itself
        // (touch-action: none, a map, a drawing area).
        private const val PULL_SCRIPT = """(() => {
  const host = window.__verdanaPull
  if (!host) return
  const blocked = el => {
    for (; el && el.nodeType === 1; el = el.parentElement) {
      if (el.scrollTop > 0) return true
      if (getComputedStyle(el).touchAction === "none") return true
    }
    const root = document.scrollingElement || document.documentElement
    return !!root && root.scrollTop > 0
  }
  addEventListener("touchstart", e => {
    if (e.touches.length === 1) host.postMessage(blocked(e.target) ? "0" : "1")
  }, { capture: true, passive: true })
})()"""

        // isForbiddenHost is the pure host-string check that the webview's
        // interceptor calls for every request. Separated from the init-block
        // closure so a JVM unit test can exercise it without Robolectric.
        //
        // The renderer (Chromium, WHATWG URL spec) and the JVM disagree on
        // non-canonical IPv4 literals: Java reads "0177.0.0.1" as decimal
        // 177.0.0.1 (public) while Chromium reads it as octal 127.0.0.1
        // (loopback). Same for hex labels (0x7f.0.0.1), bare integers
        // (2130706433) and shorthand (127.1). Since the decision cannot be
        // delegated to either parser, ANY IPv4-like host that is not a
        // canonical four-octet decimal quad (0–255, no leading zeros) is
        // blocked outright; only canonical quads are resolved and checked
        // against the forbidden-address rules.
        // Matches all-numeric / hex IPv4-like literals including WHATWG
        // zero-digit hex labels ("0x" evaluates to 0 per WHATWG URL spec).
        private val IPV4_LIKE_RE = Regex("^([0-9]+|0x[0-9a-f]*)(\\.([0-9]+|0x[0-9a-f]*))*$")
        internal fun isForbiddenHost(rawHost: String): Boolean {
            var host = rawHost.trim().trimEnd('.').trim('[', ']').lowercase()
            val pct = host.indexOf('%')
            if (pct >= 0) host = host.substring(0, pct)
            if (host.isEmpty()) return false
            if (host == "localhost" || host.endsWith(".localhost")) return true
            if (host.startsWith("10.0.2.")) return true
            if (host.contains(':')) {
                // IPv6 literal (brackets already stripped): resolve and
                // apply the shared forbidden-address rules; unparseable
                // fails closed
                val addr = runCatching { java.net.InetAddress.getByName(host) }.getOrNull()
                    ?: return true // fail closed
                return isForbiddenAddress(addr)
            }
            // IPv4-like: all-numeric/hex labels or a bare integer. Only a
            // canonical quad may be interpreted — everything else is a
            // parser-differential trap and is blocked regardless of how
            // the JVM would read it.
            if (IPV4_LIKE_RE.matches(host)) {
                val parts = host.split('.')
                val canonical = parts.size == 4 && parts.all { p ->
                    p.length <= 3 && (p.length == 1 || p[0] != '0') &&
                        (p.toIntOrNull() ?: -1) in 0..255
                }
                if (!canonical) return true // fail closed
                val addr = runCatching { java.net.InetAddress.getByName(host) }.getOrNull()
                    ?: return true // fail closed
                return isForbiddenAddress(addr)
            }
            // real hostname (contains letters): not an IP literal
            return false
        }
    }
}
