package com.verdana.app

import org.junit.Assert.assertTrue
import org.junit.Assert.assertFalse
import org.junit.Test

// Exercises NappWebView.isForbiddenHost — the pure host-string check that
// the webview interceptor calls for every request. Covers: normal domains
// (allowed), private/loopback/emulator/IPv6/numeric IPs (blocked), and
// non-canonical IPv4 literals (fail-closed blocked — the JVM and the
// Chromium renderer parse these differently, e.g. Java reads "0177.0.0.1"
// as decimal 177.0.0.1 while WHATWG reads it as octal 127.0.0.1).
class NappWebViewHostGuardTest {

    // ─── blocked: loopback / private-range / emulator ────────────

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

    @Test fun `bracketed loopback ipv6 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("[::1]"))
    }

    @Test fun `bracketed ipv4-mapped loopback is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("[::ffff:127.0.0.1]"))
    }

    @Test fun `emulator dev host is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("10.0.2.2"))
    }

    @Test fun `unspecified address is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("0.0.0.0"))
    }

    // ─── blocked: non-canonical IPv4 encodings (parser differential) ──

    @Test fun `leading-zero octets are blocked regardless of jvm parse`() {
        // Java parses "0177" as decimal 177 (→ 177.0.0.1, public);
        // Chromium/WHATWG parses it as octal 127 (→ 127.0.0.1, loopback).
        // The guard must not trust either parse and fail closed instead.
        assertTrue(NappWebView.isForbiddenHost("0177.0.0.1"))
    }

    @Test fun `another leading-zero octet form is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("010.0.0.1"))
    }

    @Test fun `hex mixed octets are blocked`() {
        assertTrue(NappWebView.isForbiddenHost("0x7f.0.0.1"))
    }

    @Test fun `whatwg empty hex labels are blocked`() {
        // WHATWG URL spec evaluates bare "0x" IPv4 labels as 0:
        // "0x7f.0x.0x.1" -> 127.0.0.1
        assertTrue(NappWebView.isForbiddenHost("0x7f.0x.0x.1"))
        assertTrue(NappWebView.isForbiddenHost("0x"))
    }

    @Test fun `decimal integer ipv4 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("2130706433"))
    }

    @Test fun `hex integer ipv4 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("0x7f000001"))
    }

    @Test fun `shorthand two-octet ipv4 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("127.1"))
    }

    @Test fun `out-of-range octets are blocked`() {
        assertTrue(NappWebView.isForbiddenHost("999.1.1.1"))
    }

    // ─── blocked: link-local / metadata ─────────────────────────

    @Test fun `cloud metadata endpoint is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("169.254.169.254"))
    }

    @Test fun `link-local ipv6 is blocked`() {
        assertTrue(NappWebView.isForbiddenHost("fe80::1"))
    }

    // ─── allowed: normal domains and canonical public literals ──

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

    @Test fun `canonical public ipv4 quad is allowed`() {
        // canonical no-leading-zero quads are the ONLY IPv4 form we
        // interpret; they follow the shared forbidden-address rules
        assertFalse(NappWebView.isForbiddenHost("1.1.1.1"))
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
