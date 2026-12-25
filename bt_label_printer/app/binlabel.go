package main

// The bin label: ringed logo and name on top, QR code, short ID.

import (
	"errors"
	"fmt"
	"image"
	"image/draw"
	"math"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

func boldFace(size float64) (font.Face, error) {
	return opentype.NewFace(fontBold, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
}

// fitName returns the face and at most two lines for the name, as large as fits.
func fitName(name string, w, maxSize int) (font.Face, []string, error) {
	for size := float64(maxSize); ; size *= 0.92 {
		face, err := boldFace(size)
		if err != nil {
			return nil, nil, err
		}
		lines := wrap(face, name, w)
		oneLine := len(lines) == 1 && size >= float64(maxSize)*0.6
		wrapped := len(lines) <= 2 && size <= float64(maxSize)*0.6
		if oneLine || wrapped || size*0.92 < math.Max(16, float64(maxSize)*0.38) {
			if len(lines) > 2 { // keep it readable and cut off the rest
				lines = lines[:2]
				r := []rune(lines[1])
				for len(r) > 1 && font.MeasureString(face, string(r)+"…").Ceil() > w {
					r = r[:len(r)-1]
				}
				lines[1] = string(r) + "…"
			}
			return face, lines, nil
		}
		face.Close()
	}
}

func drawText(g *image.Gray, face font.Face, s string, x, baseline int) {
	d := &font.Drawer{Dst: g, Src: image.Black, Face: face, Dot: fixed.P(x, baseline)}
	d.DrawString(s)
}

func capHeight(face font.Face) int {
	b, _ := font.BoundString(face, "B")
	return (b.Max.Y - b.Min.Y).Ceil()
}

// drawHeader draws the logo and the name inside area and returns the height used.
func drawHeader(g *image.Gray, name string, logo *image.Gray, area image.Rectangle, maxSize int) (int, error) {
	dia, textX := 0, area.Min.X
	if logo != nil {
		dia = maxSize * 72 / 84 // 9 mm next to the default heading size
		textX += dia + dia/4
	}
	face, lines, err := fitName(name, area.Max.X-textX, maxSize)
	if err != nil {
		return 0, err
	}
	defer face.Close()
	cap, lineH := capHeight(face), face.Metrics().Height.Ceil()
	block := cap + (len(lines)-1)*lineH
	first := max(dia, block)
	mid := area.Min.Y + first/2
	for i, line := range lines {
		drawText(g, face, line, textX, mid-block/2+cap+i*lineH)
	}
	if logo != nil {
		drawRingedLogo(g, logo, area.Min.X, mid-dia/2, dia)
	}
	return first, nil
}

func drawQR(g *image.Gray, bm *gozxing.BitMatrix, x, y, mod int) {
	drawMatrix(g, bm, x, y, mod, 1)
}

// RenderBinLabel draws a label for something with a name, a short ID and a link.
func RenderBinLabel(name, code, url string, logo *image.Gray, lay Layout) (*Page, error) {
	if err := loadFonts(); err != nil {
		return nil, err
	}
	w, h := lay.W, lay.H
	g := image.NewGray(image.Rect(0, 0, w, h))
	draw.Draw(g, g.Bounds(), image.White, image.Point{}, draw.Src)

	var bm *gozxing.BitMatrix
	if url != "" {
		var err error
		bm, err = qrcode.NewQRCodeWriter().Encode(url, gozxing.BarcodeFormat_QR_CODE, 0, 0,
			map[gozxing.EncodeHintType]interface{}{gozxing.EncodeHintType_MARGIN: 0})
		if err != nil {
			return nil, fmt.Errorf("QR code: %w", err)
		}
	}
	s := float64(min(w, h)) / 406
	pad := max(8, int(24*s))
	codeFace, err := boldFace(max(18, 40*s))
	if err != nil {
		return nil, err
	}
	defer codeFace.Close()
	codeW := font.MeasureString(codeFace, code).Ceil()

	switch {
	case h < 160: // under 2 cm high: no room for a readable QR code
		face, lines, err := fitName(name, w-2*pad, h*30/100)
		if err != nil {
			return nil, err
		}
		defer face.Close()
		drawText(g, face, lines[0], pad, pad+capHeight(face))
		big, err := boldFace(float64(h) * 0.38)
		if err != nil {
			return nil, err
		}
		defer big.Close()
		drawText(g, big, code, pad, h-pad-h/10)

	case w*10 >= h*13: // wide label: text on the left, QR code on the right
		qrW := 0
		if bm != nil {
			mod := max(2, min((h-2*pad)/bm.GetWidth(), w*45/100/bm.GetWidth()))
			qrW = mod * bm.GetWidth()
			drawQR(g, bm, w-pad-qrW, (h-qrW)/2, mod)
		}
		area := image.Rect(pad, pad, w-qrW-2*pad, h-pad)
		if _, err := drawHeader(g, name, logo, area, max(24, int(68*s))); err != nil {
			return nil, err
		}
		drawText(g, codeFace, code, pad, h-pad)

	default: // square or tall: header, QR code, short ID
		used, err := drawHeader(g, name, logo, image.Rect(pad, pad+int(6*s), w-pad, h), int(84*s))
		if err != nil {
			return nil, err
		}
		codeH := capHeight(codeFace)
		top := pad + int(6*s) + used + int(24*s)
		room := h - pad - codeH - int(14*s) - top
		y := top
		if bm != nil {
			mod := min(max(2, int(6*s)), room/bm.GetWidth(), (w-2*pad)/bm.GetWidth())
			if mod < 2 {
				return nil, errors.New("the QR code does not fit on this label size")
			}
			qrW := mod * bm.GetWidth()
			y += max(0, h-w) / 3 // tall labels: move the code towards the middle
			drawQR(g, bm, (w-qrW)/2, y, mod)
			y += qrW
		}
		drawText(g, codeFace, code, (w-codeW)/2, y+int(14*s)+codeH)
	}

	page := NewMono(w, h)
	page.Blit(Threshold(g, 140), lay.OffX, lay.OffY)
	return &Page{Mono: page, Notes: []string{"bin label"}}, nil
}
