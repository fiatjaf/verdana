package com.verdana.app

import android.graphics.Bitmap
import android.graphics.BitmapFactory
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import java.io.ByteArrayOutputStream
import java.net.HttpURLConnection
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.net.URL
import javax.net.ssl.HttpsURLConnection
import javax.net.ssl.SSLSocketFactory

// Shared, hardened image decoding and remote-image fetching. Every decode of
// napp-controlled bytes and every remote image fetch in the app goes through
// this file — no raw BitmapFactory.decodeByteArray or openConnection on
// napp-controlled URLs anywhere else (senior-dev findings F-02/F-05).

internal const val MAX_IMAGE_BYTES = 16 * 1024 * 1024
internal const val MAX_IMAGE_PIXELS = 16L * 1024 * 1024
internal const val MAX_IMAGE_DIM = 16384

// decodeSafeBitmap header-gates before decode: a decompression bomb (huge
// declared dimensions, tiny compressed body) is refused before BitmapFactory
// allocates for it.
internal fun ByteArray.decodeSafeBitmap(): Bitmap? {
    if (size == 0 || size > MAX_IMAGE_BYTES) return null
    val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
    BitmapFactory.decodeByteArray(this, 0, size, bounds)
    val w = bounds.outWidth
    val h = bounds.outHeight
    if (w <= 0 || h <= 0 || w > MAX_IMAGE_DIM || h > MAX_IMAGE_DIM) return null
    if (w.toLong() * h.toLong() > MAX_IMAGE_PIXELS) return null
    return BitmapFactory.decodeByteArray(this, 0, size)
}

internal fun ByteArray.decodeSafeImageBitmap(): ImageBitmap? =
    decodeSafeBitmap()?.asImageBitmap()

// isForbiddenAddress covers loopback, link-local (DHCP / cloud metadata),
// unspecified, multicast, RFC 1122 0.0.0.0/8 ("this network" — 0.1.2.3
// routes to loopback on Linux/Android), limited broadcast
// 255.255.255.255, and IPv4 embedded in IPv6 (v4-compat ::/96, v4-mapped
// ::ffff:0:0/96, NAT64 64:ff9b::/96 and 64:ff9b:1::/48).
internal fun isForbiddenAddress(addr: InetAddress): Boolean {
    if (addr.isLoopbackAddress ||
        addr.isLinkLocalAddress ||
        addr.isAnyLocalAddress ||
        addr.isMulticastAddress
    ) {
        return true
    }
    val bytes = addr.address
    if (bytes.size == 4) {
        if (bytes[0] == 0.toByte()) return true // 0.0.0.0/8
        if (bytes.all { it == 0xff.toByte() }) return true // 255.255.255.255
    }
    if (bytes.size == 16) {
        val isV4Compat = (0 until 12).all { bytes[it] == 0.toByte() }
        val isV4Mapped = (0 until 10).all { bytes[it] == 0.toByte() } &&
            bytes[10] == 0xff.toByte() && bytes[11] == 0xff.toByte()
        val isNat64WellKnown = bytes[0] == 0x00.toByte() && bytes[1] == 0x64.toByte() &&
            bytes[2] == 0xff.toByte() && bytes[3] == 0x9b.toByte() &&
            (4 until 12).all { bytes[it] == 0.toByte() }
        val isNat64Local = bytes[0] == 0x00.toByte() && bytes[1] == 0x64.toByte() &&
            bytes[2] == 0xff.toByte() && bytes[3] == 0x9b.toByte() &&
            bytes[4] == 0x00.toByte() && bytes[5] == 0x01.toByte()
        if (isV4Compat || isV4Mapped || isNat64WellKnown || isNat64Local) {
            val embedded = InetAddress.getByAddress(bytes.copyOfRange(12, 16))
            return isForbiddenAddress(embedded)
        }
    }
    return false
}

// validateImageURL resolves the host once and hands back the validated URL
// together with the exact address it validated: the caller connects to THAT
// address, so a rebinding DNS answer between validation and connect is dead
// (F-05 TOCTOU).
private data class ValidatedTarget(val url: URL, val pinnedIP: InetAddress)

private fun validateImageURL(raw: String, prevScheme: String? = null): ValidatedTarget? {
    val parsed = URL(raw.trim())
    val scheme = parsed.protocol.lowercase()
    if (scheme != "https" && scheme != "http") return null
    if (prevScheme == "https" && scheme != "https") return null
    val host = parsed.host.trimEnd('.').lowercase()
    if (host.isEmpty() || host == "localhost" || host.endsWith(".localhost")) return null
    val addrs = InetAddress.getAllByName(host)
    if (addrs.isEmpty() || addrs.any { isForbiddenAddress(it) }) return null
    return ValidatedTarget(parsed, addrs[0])
}

// Connects directly to pinnedIP — killing the rebinding TOCTOU — while
// preserving TLS SNI and certificate hostname verification for the host the
// user's browser-side code actually asked for.
private class PinnedSSLSocketFactory(
    private val pinnedIP: InetAddress,
    private val originalHost: String,
    private val connectTimeoutMs: Int,
) : SSLSocketFactory() {
    private val delegate = getDefault() as SSLSocketFactory

    override fun getDefaultCipherSuites(): Array<String> = delegate.defaultCipherSuites
    override fun getSupportedCipherSuites(): Array<String> = delegate.supportedCipherSuites

    override fun createSocket(s: Socket, host: String, port: Int, autoClose: Boolean): Socket =
        delegate.createSocket(s, originalHost, port, autoClose)

    override fun createSocket(host: String, port: Int): Socket = connectPinned(port)
    override fun createSocket(host: String, port: Int, localHost: InetAddress, localPort: Int): Socket =
        connectPinned(port)
    override fun createSocket(host: InetAddress, port: Int): Socket = connectPinned(port)
    override fun createSocket(address: InetAddress, port: Int, localAddress: InetAddress, localPort: Int): Socket =
        connectPinned(port)

    private fun connectPinned(port: Int): Socket {
        val raw = Socket()
        raw.connect(InetSocketAddress(pinnedIP, port), connectTimeoutMs)
        return delegate.createSocket(raw, originalHost, port, true)
    }
}

// fetchImageBitmap pulls a remote image with the SSRF guard re-run on every
// redirect hop (each hop is validated and dialed pinned), a 16 MB body cap,
// and the header-first decompression gate on the downloaded bytes. Call it
// from a background dispatcher only.
internal fun fetchImageBitmap(url: String): ImageBitmap? {
    return try {
        var target = validateImageURL(url) ?: return null
        var conn: HttpURLConnection? = null
        try {
            for (hop in 0 until 5) {
                val u = target.url
                val c: HttpURLConnection = if (u.protocol.equals("https", ignoreCase = true)) {
                    // Android's HttpsURLConnectionImpl pre-connects a plain
                    // socket (its own DNS resolution) and only then wraps it
                    // in TLS — an SSLSocketFactory alone cannot pin the
                    // address. Dial the validated IP through the URL (no
                    // second lookup), carry the original host in the Host
                    // header, keep SNI and certificate verification on the
                    // original host.
                    val ipHost = target.pinnedIP.hostAddress?.let {
                        if (it.contains(':')) "[$it]" else it
                    } ?: return null
                    val pinnedURL = URL("https", ipHost, u.port, u.file)
                    (pinnedURL.openConnection() as? HttpsURLConnection)?.apply {
                        sslSocketFactory = PinnedSSLSocketFactory(target.pinnedIP, u.host, 8000)
                        hostnameVerifier = javax.net.ssl.HostnameVerifier { _, session ->
                            javax.net.ssl.HttpsURLConnection.getDefaultHostnameVerifier()
                                .verify(u.host, session)
                        }
                        val hostHeader = if (u.port > 0 && u.port != 443) "${u.host}:${u.port}" else u.host
                        setRequestProperty("Host", hostHeader)
                    } ?: return null
                } else {
                    // http:// pins the connection to the validated IP and
                    // carries the original host in the Host header
                    val ipHost = target.pinnedIP.hostAddress?.let {
                        if (it.contains(':')) "[$it]" else it
                    } ?: return null
                    val pinnedURL = URL("http", ipHost, u.port, u.file)
                    (pinnedURL.openConnection() as? HttpURLConnection)?.apply {
                        val hostHeader = if (u.port > 0 && u.port != 80) "${u.host}:${u.port}" else u.host
                        setRequestProperty("Host", hostHeader)
                    } ?: return null
                }
                conn = c
                c.connectTimeout = 8000
                c.readTimeout = 8000
                c.instanceFollowRedirects = false
                when (c.responseCode) {
                    301, 302, 303, 307, 308 -> {
                        val loc = c.getHeaderField("Location") ?: return null
                        val next = URL(u, loc).toString()
                        val prevScheme = u.protocol.lowercase()
                        c.disconnect()
                        conn = null
                        target = validateImageURL(next, prevScheme) ?: return null
                        continue
                    }
                    200 -> {}
                    else -> return null
                }
                if (c.contentLengthLong > MAX_IMAGE_BYTES) return null
                val out = ByteArrayOutputStream()
                val buf = ByteArray(16384)
                var total = 0
                c.inputStream.use { stream ->
                    while (true) {
                        val n = stream.read(buf)
                        if (n < 0) break
                        total += n
                        if (total > MAX_IMAGE_BYTES) return null
                        out.write(buf, 0, n)
                    }
                }
                return out.toByteArray().decodeSafeImageBitmap()
            }
            null
        } finally {
            conn?.disconnect()
        }
    } catch (_: Exception) {
        null
    }
}
