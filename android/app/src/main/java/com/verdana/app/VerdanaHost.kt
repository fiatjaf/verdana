package com.verdana.app

import android.app.ActivityManager
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.util.Log
import android.widget.Toast
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import mobile.Mobile
import mobile.UI
import java.util.concurrent.ConcurrentHashMap

// VerdanaHost is the process-wide implementation of the backend's mobile.UI
// interface: the one place the Go side talks to. It deliberately outlives
// every activity — a napp's window is its own activity now, and the backend
// has to be able to reach a window that is being brought back or torn down
// independently of the launcher.
//
// VerdanaApplication brings it up before anything else runs; from there on
// the launcher (MainActivity) and the napp windows (NappActivity) are just
// two kinds of screen reading the same state.
object VerdanaHost : UI {

    // the launcher snapshot and the pending question, republished as compose
    // state so both kinds of screen redraw from the backend
    var state by mutableStateOf(emptyState())
        private set

    var prompt by mutableStateOf<Prompt?>(null)
        private set

    // the napp windows that are alive right now, by instance id
    private val windows = ConcurrentHashMap<String, NappActivity>()

    // messages that got here before their window's activity finished starting
    private val outbox = ConcurrentHashMap<String, ArrayDeque<String>>()

    // windows Android restored after killing the process, waiting for the
    // backend to open them again (see NappActivity.recover), and the ones
    // the user left before it did
    private val recovering = ConcurrentHashMap<String, NappActivity>()
    private val abandoned = ConcurrentHashMap.newKeySet<String>()

    private var started = false
    private var appContext: Context? = null

    private fun emptyState() = LauncherState(
        phase = "loading", loginErr = "", loginStatus = "", profileName = "", profilePicture = "",
        pubkey = "", fetchErr = "", fetching = false, theme = "light",
        relays = emptyList(), installed = emptyList(), discovery = emptyList(),
        busy = emptyList(), windows = emptyList(),
    )

    // start brings the backend up, once. Everything it needs is here or in
    // the app context, so it does not matter which activity the user got the
    // process started from.
    fun start(context: Context) {
        if (started) return
        started = true
        appContext = context.applicationContext

        try {
            Mobile.start(context.filesDir.absolutePath, this)
        } catch (e: Exception) {
            Log.e("Verdana", "backend failed to start", e)
        }

        // napps follow the system dark mode from day one
        val mode = context.resources.configuration.uiMode and
            android.content.res.Configuration.UI_MODE_NIGHT_MASK
        val initial = if (mode == android.content.res.Configuration.UI_MODE_NIGHT_YES) {
            "dark"
        } else {
            "light"
        }
        setCurrentThemeName(initial)
        Mobile.setTheme(initial, themeVarsJSON(themeByName(initial)))

        // the backend kept the records of the windows from before the
        // process died; only the ones still in Recents can come back
        Mobile.keepWindows(org.json.JSONArray(survivingWindows(context)).toString())
    }

    // survivingWindows is the instance of every napp window Android still
    // has a task for
    private fun survivingWindows(context: Context): List<String> {
        val am = context.getSystemService(Context.ACTIVITY_SERVICE) as? ActivityManager ?: return listOf()
        return try {
            am.appTasks.mapNotNull { task ->
                task.taskInfo.baseIntent?.data
                    ?.takeIf { it.scheme == WINDOW_SCHEME && it.host == "napp" }
                    ?.lastPathSegment
            }
        } catch (e: Exception) {
            Log.w("Verdana", "could not list the surviving windows", e)
            listOf()
        }
    }

    // ─── windows ─────────────────────────────────────────────────────

    // windowUri is what makes every napp its own document: Android keys the
    // task off the intent's data, so a different instance is a different task
    // and the same instance comes back to the task already showing it.
    fun windowUri(instance: String): Uri = Uri.parse("$WINDOW_SCHEME://napp/$instance")

    private fun launchWindow(instance: String, specJSON: String) {
        val ctx = appContext ?: return
        val intent = Intent(ctx, NappActivity::class.java).apply {
            data = windowUri(instance)
            putExtra(NappActivity.EXTRA_SPEC, specJSON)
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_NEW_DOCUMENT)
        }
        try {
            ctx.startActivity(intent)
        } catch (e: Exception) {
            Log.e("Verdana", "could not open a window for $instance", e)
            Toast.makeText(ctx, "Could not open the napp window", Toast.LENGTH_SHORT).show()
        }
    }

    // claim makes a window's activity the one the backend talks to, and
    // says whether it got that role. A false means another activity is
    // already running this instance: the caller is a duplicate task and
    // should go away instead of becoming a second window for one napp.
    internal fun claim(window: NappActivity): Boolean {
        synchronized(windows) {
            val existing = windows[window.instance]
            if (existing != null && existing != window) return false
            windows[window.instance] = window
        }
        val queued = outbox.remove(window.instance)
        if (queued != null) queued.forEach { window.deliver(it) }
        return true
    }

    // awaitRecovery parks a restored window until the backend opens its
    // instance again: that open builds it instead of starting an activity
    internal fun awaitRecovery(window: NappActivity) {
        recovering[window.instance] = window
    }

    // stopRecovery is a restored window going away before it was rebuilt;
    // gaveUp when the user left it, so the backend's open, if it still comes,
    // closes the instance instead of popping up a new window
    internal fun stopRecovery(window: NappActivity, gaveUp: Boolean) {
        if (recovering.remove(window.instance, window) && gaveUp) abandoned.add(window.instance)
    }

    internal fun unregister(instance: String, window: NappActivity) {
        windows.remove(instance, window)
        outbox.remove(instance)
    }

    // surface brings an open napp's task back to the front. The system does
    // the switching; all this does is find the task that window is in.
    fun surface(instance: String) {
        val ctx = appContext ?: return
        val am = ctx.getSystemService(Context.ACTIVITY_SERVICE) as? ActivityManager ?: return
        // the live window's own task, so this never picks up a duplicate
        // task still on its way out (they share the same intent data)
        val owned = windows[instance]?.taskId
        val task = am.appTasks.firstOrNull {
            it.taskInfo.id == owned || it.taskInfo.baseIntent?.data == windowUri(instance)
        } ?: return
        task.moveToFront()
    }

    // answer files a prompt's answer. skip is the indexes of the items
    // (relays) the user unticked. The prompt's answerToken goes along: the
    // backend drops answers without it.
    fun answer(p: Prompt, ok: Boolean, scope: String, skip: List<Int> = listOf()) {
        prompt = null
        Mobile.answerPrompt(p.id, p.answerToken, ok, 0, scope, skip.joinToString(","))
    }

    // promptFor is the question this window has to cover, or null: a prompt
    // fired by a napp belongs over that napp's own screen, one fired by the
    // launcher belongs wherever the launcher happens to be.
    fun promptFor(instance: String): Prompt? {
        val p = prompt ?: return null
        // strictly the asking window's own prompt: launcher questions
        // (blank instance) belong to MainActivity's promptFor(""), never to
        // a napp window — a napp must not answer the launcher's questions
        return if (p.instance == instance) p else null
    }

    fun toggleTheme() {
        val next = if (state.theme == "dark") "light" else "dark"
        Mobile.setTheme(next, themeVarsJSON(themeByName(next)))
        setCurrentThemeName(next)
    }

    // ─── mobile.UI ───────────────────────────────────────────────────
    // Every one of these may be called from any thread.

    override fun openWindow(instance: String, specJSON: String) {
        val ctx = appContext ?: return
        ctx.startActivityOnMain {
            val restored = recovering.remove(instance)
            val picker = windows[instance]?.takeIf { it.isPicking() }
            when {
                // the napp picked in a picker opens in it (see NappActivity.become)
                picker != null -> picker.become(specJSON)
                restored != null -> restored.rebuild(specJSON)
                abandoned.remove(instance) -> Mobile.windowClosed(instance)
                else -> launchWindow(instance, specJSON)
            }
        }
    }

    override fun sendToWindow(instance: String, msgJSON: String) {
        val window = windows[instance]
        if (window != null) {
            window.deliver(msgJSON)
        } else {
            // the window is on its way up: hold the message until it is up
            synchronized(outbox) {
                outbox.computeIfAbsent(instance) { ArrayDeque() }.addLast(msgJSON)
            }
        }
    }

    override fun closeWindow(instance: String) {
        // the window is on its way out either way: anything still queued
        // for it is never going to be delivered
        outbox.remove(instance)
        windows[instance]?.finishWindow()
    }

    override fun stateChanged() {
        // the snapshot is taken inside the posted runnable: a read here
        // (off-main, between Go notifications) could let an older snapshot
        // overwrite newer UI state (F-10)
        android.os.Handler(android.os.Looper.getMainLooper()).post {
            val snapshot = Mobile.state()
            val before = state.unhandledAction
            state = parseState(snapshot)
            // an action nobody handles, fired from a napp window or a link:
            // the launcher, where the notice offering to find a napp for it
            // is, comes to the front, once per notice
            val action = state.unhandledAction
            if (action.isNotEmpty() && action != before) showLauncher()
        }
    }

    private fun showLauncher() {
        val ctx = appContext ?: return
        ctx.startActivity(
            Intent(ctx, MainActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_REORDER_TO_FRONT),
        )
    }

    override fun promptsChanged() {
        appContext?.startActivityOnMain {
            // read inside the posted runnable, like stateChanged: the value
            // handed to the UI must be the latest the Go side has
            val current = Mobile.currentPrompt()
            val p = parsePrompt(current)
            prompt = p
            // A question a napp asked belongs over that napp's window, and a
            // question nobody is looking at cannot be answered: bring its
            // window to the front, the way the old tab switcher used to
            // force-switch to the prompt.
            if (p != null && p.instance.isNotBlank()) {
                val owner = windows[p.instance]
                if (owner != null && !owner.onScreen()) surface(p.instance)
            }
        }
    }

    override fun copyText(text: String) {
        val ctx = appContext ?: return
        ctx.startActivityOnMain {
            val cm = ctx.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
            cm.setPrimaryClip(ClipData.newPlainText("text", text))
            Toast.makeText(ctx, "Copied", Toast.LENGTH_SHORT).show()
        }
    }

    override fun saveFile(name: String, data: ByteArray): String {
        val ctx = appContext ?: throw java.io.IOException("verdana is not started")
        // MediaStore-downloaded folder, no storage permission needed
        val values = android.content.ContentValues().apply {
            put(android.provider.MediaStore.Downloads.DISPLAY_NAME, name)
            put(android.provider.MediaStore.Downloads.MIME_TYPE, mimeGuess(name))
        }
        val resolver = ctx.contentResolver
        val uri = resolver.insert(android.provider.MediaStore.Downloads.EXTERNAL_CONTENT_URI, values)
            ?: throw java.io.IOException("could not create download entry")
        resolver.openOutputStream(uri)?.use { it.write(data) }
            ?: throw java.io.IOException("could not open download stream")
        return name
    }

    override fun saveFileTarget(): String = "your Downloads folder"

    override fun openLink(url: String) {
        val ctx = appContext ?: return
        // only http(s) leaves the app: a napp must not be able to fire
        // arbitrary intents (content:, file:, intent:...) at Android
        val uri = android.net.Uri.parse(url.trim())
        val scheme = uri.scheme?.lowercase()
        if (scheme != "https" && scheme != "http") {
            // this callback runs on a Go/JNI thread: UI work must hop to main
            appContext?.startActivityOnMain {
                android.widget.Toast.makeText(appContext, "Refusing non-http link", android.widget.Toast.LENGTH_SHORT).show()
            }
            return
        }
        ctx.startActivityOnMain {
            try {
                ctx.startActivity(
                    Intent(Intent.ACTION_VIEW, Uri.parse(url))
                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                )
            } catch (e: Exception) {
                Toast.makeText(ctx, "No browser to open $url", Toast.LENGTH_SHORT).show()
            }
        }
    }

    override fun wasmInvalidate(instance: String) {
        windows[instance]?.wasmInvalidate()
    }

    // amberRequest is the Go side's one entry into the phone's signer app:
    // launch the request off the main thread and answer how it went. The
    // signer's answer itself arrives later, through the launcher callback,
    // which calls Mobile.answerAmber.
    override fun amberRequest(
        id: String,
        op: String,
        payload: String,
        pubkey: String,
        counterpart: String,
        pkg: String,
    ): Boolean {
        val done = java.util.concurrent.Semaphore(0)
        var went = false
        appContext?.startActivityOnMain {
            went = Amber.request(op, payload, pubkey, counterpart, pkg, id)
            done.release()
        }
        // startActivityOnMain posts when off the main thread; the Go caller
        // needs the answer of "did it launch", which is the only thing that
        // can be known this early, so wait for just that
        done.tryAcquire(java.util.concurrent.TimeUnit.SECONDS.toNanos(5), java.util.concurrent.TimeUnit.NANOSECONDS)
        return went
    }

    private fun mimeGuess(name: String): String = when {
        name.endsWith(".html") -> "text/html"
        name.endsWith(".png") -> "image/png"
        name.endsWith(".jpg") || name.endsWith(".jpeg") -> "image/jpeg"
        name.endsWith(".json") -> "application/json"
        name.endsWith(".pdf") -> "application/pdf"
        name.endsWith(".txt") -> "text/plain"
        else -> "application/octet-stream"
    }
}

// WINDOW_SCHEME is the intent scheme that makes every napp its own document:
// Android keys the task off the intent's data, so verdana://napp/1a2b3c4d and
// verdana://napp/5e6f7a8b are two windows and the same one twice is one
// window brought back to the front.
const val WINDOW_SCHEME = "verdana"

// startActivityOnMain runs a block on the main looper, right away when the
// caller is already on it: the backend calls in from its own goroutines.
internal fun <T> Context.startActivityOnMain(block: () -> T) {
    if (android.os.Looper.myLooper() == android.os.Looper.getMainLooper()) {
        block()
    } else {
        android.os.Handler(android.os.Looper.getMainLooper()).post { block() }
    }
}
