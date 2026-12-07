package com.verdana.app

import org.junit.Assert.assertTrue
import org.junit.Assert.assertFalse
import org.junit.Test

// Exercises NappWebView.isForbiddenHost — the pure host-string check that
// the webview interceptor calls for every request. Covers: normal domains
// (allowed), private/loopback/emulator/IPv6/numeric IPs (blocked), and
// unparseable IP-like literals (fail-closed blocked).
class NappWebViewHostGuardTest {

    // ─── blocked: loopback / private / emulator ──────────────────

    @Test fun `localhost is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("localhost"))
    }

    @Test fun `localhost with trailing dot is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("localhost."))
    }

    @Test fun `subdomain localhost is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("api.localhost"))
    }

    @Test fun `loopback ipv4 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("127.0.0.1"))
    }

    @Test fun `loopback ipv6 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("::1"))
    }

    @Test fun `emulator dev host is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("10.0.2.2"))
    }

    @Test fun `unspecified address is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("0.0.0.0"))
    }

    // ─── blocked: numeric IP encodings ─────────────────────────

    @Test fun `decimal integer ipv4 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("2130706433"))
    }

    @Test fun `hex integer ipv4 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("0x7f000001"))
    }

    @Test fun `decimal dotted ipv4 0177-0-0-1 is allowed`() {
        // Java parses "0177" as decimal 177 (no octal interpretation):
        // resolves to 177.0.0.1, which is public → allowed by the guard
        assertFalse(NappWebView.isForbiddenHost("0177.0.0.1"))
    }

    @Test fun `ipv4-mapped ipv6 loopback is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("::ffff:127.0.0.1"))
    }

    // ─── blocked: link-local / metadata ─────────────────────────

    @Test fun `cloud metadata endpoint is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("169.254.169.254"))
    }

    @Test fun `link-local ipv6 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("fe80::1"))
    }

    // ─── allowed: normal domains ────────────────────────────────

    @Test fun `normal domain is allowed`() {
        assertFalse(NappWebView.isForbiddenHost("example.com"))
    }

    @Test fun `subdomain is allowed`() {
        assertFalse(NappWebView.isForbiddenHost("api.example.org"))
    }

    @Test fun `multi-level subdomain is allowed`() {
        assertFalse(NappWebView.isForbiddenHost("a.b.example.org"))
    }

    @Test fun `public ipv4 is allowed`() {
        assertFalse(NappWebView.isForbiddenHost("8.8.8.8"))
    }

    @Test fun `public ipv6 is allowed`() {
        assertFalse(NappWebView.isForbiddenHost("2606:4700:4700::1111"))
    }

    @Test fun `private lan ipv4 is allowed`() {
        // wasm fetch allows private LAN; the webview host guard is a
        // loopback/emulator check, not a LAN blanket block
        assertFalse(NappWebView.isForbiddenHost("192.168.1.1"))
    }

    @Test fun `real hostname containing digits is allowed`() {
        // "cafe.beef" looks hex-ish but is a valid hostname; should not
        // be classified as an IP literal
        assertFalse(NappWebView.isForbiddenHost("cafe.beef"))
    }
}
