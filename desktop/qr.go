package main

import (
	"fmt"
	"image"
	"image/color"
	"sync"
	"time"

	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
	"github.com/skip2/go-qrcode"
)

// qrLogin is the widget state of the desktop's nostrconnect QR login panel.
// The widgets live across frames; the QR image is encoded once per URI and
// cached (paint.ImageOp), never re-encoded per frame.
var qrLogin struct {
	connect, copyURI, cancel, renew widget.Clickable

	mu     sync.Mutex
	imgFor string
	img    paint.ImageOp
}

// nostrConnectQR renders uri as black modules on an explicit white
// background with a 4-module quiet-zone border, so it scans reliably in both
// launcher themes (scale = pixels per module).
func nostrConnectQR(uri string, scale int) (*image.RGBA, error) {
	qc, err := qrcode.New(uri, qrcode.Medium)
	if err != nil {
		return nil, err
	}
	grid := qc.Bitmap()
	quiet := 4
	modules := len(grid) + quiet*2
	size := modules * scale
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	white := color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	black := color.RGBA{A: 0xff}
	for y := 0; y < size; y++ {
		row := (y / scale) - quiet
		inRow := row >= 0 && row < len(grid)
		for x := 0; x < size; x++ {
			col := (x / scale) - quiet
			if inRow && col >= 0 && col < len(grid[row]) && grid[row][col] {
				img.SetRGBA(x, y, black)
			} else {
				img.SetRGBA(x, y, white)
			}
		}
	}
	return img, nil
}

// qrImageOp returns the cached Gio image op for uri, encoding on first use.
func qrImageOp(uri string) (paint.ImageOp, bool) {
	qrLogin.mu.Lock()
	defer qrLogin.mu.Unlock()
	if qrLogin.imgFor == uri {
		return qrLogin.img, true
	}
	img, err := nostrConnectQR(uri, 6)
	if err != nil {
		return paint.ImageOp{}, false
	}
	qrLogin.imgFor = uri
	qrLogin.img = paint.NewImageOp(img)
	return qrLogin.img, true
}

var (
	qrTickerMu   sync.Mutex
	qrTickerStop chan struct{}
)

// ensureQRInvalidateTicker wakes the Gio window once a second while the QR
// panel is on screen so its countdown ticks.
func ensureQRInvalidateTicker() {
	qrTickerMu.Lock()
	defer qrTickerMu.Unlock()
	if qrTickerStop != nil {
		return
	}
	stop := make(chan struct{})
	qrTickerStop = stop
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if gioWin != nil {
					gioWin.Invalidate()
				}
			}
		}
	}()
}

// stopQRInvalidateTicker stops the countdown ticker. Safe to call any time.
func stopQRInvalidateTicker() {
	qrTickerMu.Lock()
	defer qrTickerMu.Unlock()
	if qrTickerStop != nil {
		close(qrTickerStop)
		qrTickerStop = nil
	}
}

// layoutNostrConnectQR is the inline panel of an active QR login: the QR, a
// countdown, and copy/cancel (or, expired, new-QR) controls. The status and
// error lines stay with layoutLogin.
func layoutNostrConnectQR(gtx layout.Context, th *material.Theme, uri string, expiry int64) layout.Dimensions {
	remaining := int(time.Until(time.Unix(expiry, 0)).Seconds() + 0.99)
	if remaining <= 0 {
		stopQRInvalidateTicker()
	} else {
		ensureQRInvalidateTicker()
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: unit.Dp(16)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			l := material.Body2(th, "Scan with Amber or another NIP-46 signer")
			l.Color = currentTheme().subtle
			return l.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			imgOp, ok := qrImageOp(uri)
			if !ok {
				return layout.Dimensions{}
			}
			sz := gtx.Dp(unit.Dp(240))
			gtx.Constraints.Max = image.Point{X: sz, Y: sz}
			gtx.Constraints.Min = image.Point{}
			return widget.Image{Src: imgOp, Fit: widget.Contain, Position: layout.Center}.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			msg := "Expired — generate a new QR"
			if remaining > 0 {
				msg = fmt.Sprintf("Expires in %ds — scan it with your signer app", remaining)
			}
			l := material.Body2(th, msg)
			l.Color = currentTheme().subtle
			return l.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			controls := []layout.FlexChild{}
			pointer.CursorPointer.Add(gtx.Ops)
			controls = append(controls, layout.Rigid(material.Button(th, &qrLogin.copyURI, "Copy URI").Layout))
			controls = append(controls, layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout))
			pointer.CursorPointer.Add(gtx.Ops)
			if remaining > 0 {
				controls = append(controls, layout.Rigid(material.Button(th, &qrLogin.cancel, "Cancel").Layout))
			} else {
				controls = append(controls, layout.Rigid(material.Button(th, &qrLogin.renew, "New QR").Layout))
			}
			return layout.Flex{}.Layout(gtx, controls...)
		}),
	)
}
