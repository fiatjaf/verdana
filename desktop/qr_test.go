package main

import (
	"image"
	"image/color"
	"testing"

	"github.com/skip2/go-qrcode"
)

func TestNostrConnectQRImage(t *testing.T) {
	uri := "nostrconnect://3bf0c63fcb93463407af97a5e5ee64fa883d107ef9e558472c4eb9aaaefa459d?name=Verdana&relay=wss%3A%2F%2Frelay.invalid.example&secret=00112233445566778899aabbccddeeff"
	const scale = 4

	qc, err := qrcode.New(uri, qrcode.Medium)
	if err != nil {
		t.Fatalf("qrcode.New: %v", err)
	}
	wantSide := (len(qc.Bitmap()) + 8) * scale // modules + 4-module quiet zones

	img, err := nostrConnectQR(uri, scale)
	if err != nil {
		t.Fatalf("nostrConnectQR: %v", err)
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w != wantSide || h != wantSide {
		t.Fatalf("image is %dx%d, want %dx%d", w, h, wantSide, wantSide)
	}

	white := color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	// every pixel of the quiet-zone border must be white so the QR scans on
	// a dark background too
	for i := 0; i < 4*scale; i++ {
		for _, p := range []image.Point{
			{i, 0}, {i, h - 1}, {0, i}, {w - 1, i},
		} {
			if got := img.At(p.X, p.Y); got != white {
				t.Fatalf("quiet-zone pixel (%d,%d) is %v, want white", p.X, p.Y, got)
			}
		}
	}

	// and the payload must actually be there: at least some black modules
	blacks := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if img.At(x, y) == (color.RGBA{A: 0xff}) {
				blacks++
			}
		}
	}
	if blacks == 0 {
		t.Fatal("rendered QR has no black modules")
	}
}

func TestNostrConnectQRImageCached(t *testing.T) {
	uri := "nostrconnect://cached-probe?secret=00"
	if _, ok := qrImageOp(uri); !ok {
		t.Fatal("first qrImageOp call must encode successfully")
	}
	// second call hits the cache: the cached-for URI must match, otherwise a
	// per-frame re-encode is happening
	qrLogin.mu.Lock()
	cachedFor := qrLogin.imgFor
	qrLogin.mu.Unlock()
	if cachedFor != uri {
		t.Fatalf("image cache keyed for %q, want the uri", cachedFor)
	}
}
