package com.verdana.app

import java.net.InetAddress
import org.junit.Test
import org.junit.Assert.assertTrue
import org.junit.Assert.assertFalse

// Exercises isForbiddenAddress — the shared forbidden-address rules that
// both the webview host guard (NappWebView.isForbiddenRequestHost) and the
// remote-image fetcher (SafeImages.fetchImageBitmap) rely on.
class SafeImagesTest {

    // private / loopback / link-local / unspecified / multicast — all blocked
    private val blocked = listOf(
        "127.0.0.1", "127.255.255.255", "::1",
        "0.0.0.0", "0.1.2.3",                    // 0.0.0.0/8
        "255.255.255.255",                        // limited broadcast
        "169.254.169.254",                        // cloud metadata
        "fe80::1",                                // link-local v6
        "224.0.0.1", "ff02::1",                   // multicast
        "::ffff:127.0.0.1",                       // v4-mapped loopback
        "::ffff:169.254.169.254",                 // v4-mapped metadata
        "64:ff9b::127.0.0.1",                     // NAT64 well-known → loopback
        "64:ff9b:1::127.0.0.1",                   // NAT64 local → loopback
        "::127.0.0.1",                            // v4-compat loopback
    )

    // public addresses — must NOT be blocked
    private val allowed = listOf(
        "8.8.8.8", "1.1.1.1",
        "192.168.1.1", "10.0.0.1", "172.16.0.1", // private LAN (wasm fetch allows)
        "2001:db8::1",                            // public v6
        "2606:4700:4700::1111",                   // public v6 (Cloudflare)
    )

    @Test
    fun forbiddenAddressesAreBlocked() {
        for (ip in blocked) {
            val addr = InetAddress.getByName(ip)
            assertTrue("expected $ip to be forbidden", isForbiddenAddress(addr))
        }
    }

    @Test
    fun publicAddressesAreAllowed() {
        for (ip in allowed) {
            val addr = InetAddress.getByName(ip)
            assertFalse("expected $ip to be allowed", isForbiddenAddress(addr))
        }
    }
}
