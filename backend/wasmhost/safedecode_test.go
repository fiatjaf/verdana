package wasmhost

import "testing"

// The picker icon path (desktop/wasmchild/picker.go) decodes napp-authored
// icons through SafeDecodeImage: a bomb PNG declaring huge dimensions must
// be refused before image.Decode allocates for the header (F-17).
func TestSafeDecodeImageRejectsBombPNG(t *testing.T) {
	if _, err := SafeDecodeImage(bombPNG(t)); err == nil {
		t.Fatal("a 100000x100000 bomb PNG was accepted by SafeDecodeImage")
	}
	if _, err := SafeDecodeImage(nil); err == nil {
		t.Fatal("nil input was accepted")
	}
}
