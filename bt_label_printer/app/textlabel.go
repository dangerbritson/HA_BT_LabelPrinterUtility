package main

import (
	_ "embed"
	"fmt"
	"image"
	"image/draw"
	"strings"
	"sync"
	"time"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/oned"
	"github.com/makiuchi-d/gozxing/qrcode"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Text-Etiketten (notify aus Home Assistant, Textfeld in der Oberfläche).
//
// Markup, eine Angabe pro Zeile:
//
//	# Überschrift     große, fette Zeile
//	QR: inhalt        QR-Code
//	BC: inhalt        Barcode (Code 128) mit Klartext darunter
//	---               Trennlinie
//	alles andere      normaler Text, wird umbrochen
//
// Alles wird in Go gerastert; Codes bekommen ganzzahlige Module wie beim PDF-Druck.

//go:embed fonts/CascadiaMono-Regular.ttf
var cascadiaRegular []byte

//go:embed fonts/CascadiaMono-Bold.ttf
var cascadiaBold []byte

var (
	fontOnce          sync.Once
	fontReg, fontBold *opentype.Font
	errFontParse      error
)

func loadFonts() error {
	fontOnce.Do(func() {
		if fontReg, errFontParse = opentype.Parse(cascadiaRegular); errFontParse == nil {
			fontBold, errFontParse = opentype.Parse(cascadiaBold)
		}
	})
	return errFontParse
}

type textItem struct {
	kind string // "h", "p", "qr", "bc", "hr"
	text string
}

func parseMarkup(msg string) []textItem {
	var items []textItem
	for _, line := range strings.Split(strings.ReplaceAll(msg, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		up := strings.ToUpper(t)
		switch {
		case strings.HasPrefix(t, "#"):
			items = append(items, textItem{"h", strings.TrimSpace(strings.TrimLeft(t, "#"))})
		case strings.HasPrefix(up, "QR:"):
			items = append(items, textItem{"qr", strings.TrimSpace(t[3:])})
		case strings.HasPrefix(up, "BC:"):
			items = append(items, textItem{"bc", strings.TrimSpace(t[3:])})
		case t == "---":
			items = append(items, textItem{"hr", ""})
		default:
			items = append(items, textItem{"p", t}) // auch Leerzeilen (Abstand)
		}
	}
	// Leerzeilen am Ende weglassen
	for len(items) > 0 && items[len(items)-1].kind == "p" && items[len(items)-1].text == "" {
		items = items[:len(items)-1]
	}
	return items
}

// RenderText setzt eine Nachricht auf ein Etikett. Die Schriftgröße wird so lange
// verkleinert, bis alles passt.
func RenderText(msg string, lay Layout) (*Page, error) {
	if err := loadFonts(); err != nil {
		return nil, err
	}
	items := parseMarkup(msg)
	if len(items) == 0 {
		return nil, fmt.Errorf("empty text")
	}
	w, h := lay.W-2*lay.Margin, lay.H-2*lay.Margin
	var lastErr error
	for size := 56.0; size >= 14; size *= 0.9 {
		g, used, err := layoutText(items, w, h, size)
		if err != nil {
			lastErr = err
			continue
		}
		if used <= h {
			content := Threshold(g.SubImage(image.Rect(0, 0, w, h)).(*image.Gray), 128)
			page := NewMono(lay.W, lay.H)
			page.Blit(content, lay.Margin+lay.OffX, lay.Margin+lay.OffY)
			return &Page{Mono: page, Notes: []string{fmt.Sprintf("text, font size %.0f", size)}}, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("text does not fit on the label")
}

// layoutText zeichnet alles untereinander; liefert die benötigte Höhe.
func layoutText(items []textItem, w, h int, size float64) (*image.Gray, int, error) {
	// großzügige Zeichenfläche, abgeschnitten wird erst am Ende
	g := image.NewGray(image.Rect(0, 0, w, h*3))
	draw.Draw(g, g.Bounds(), image.White, image.Point{}, draw.Src)
	y := 0
	gap := int(size * 0.35)
	for i, it := range items {
		if i > 0 {
			y += gap
		}
		if y > h*2 {
			return g, y, nil
		}
		switch it.kind {
		case "h", "p":
			f, s := fontReg, size
			if it.kind == "h" {
				f, s = fontBold, size*1.5
			}
			face, err := opentype.NewFace(f, &opentype.FaceOptions{Size: s, DPI: 72, Hinting: font.HintingFull})
			if err != nil {
				return nil, 0, err
			}
			lineH := face.Metrics().Height.Ceil()
			if it.text == "" {
				y += lineH / 2
				continue
			}
			for _, line := range wrap(face, it.text, w) {
				d := &font.Drawer{Dst: g, Src: image.Black, Face: face,
					Dot: fixed.P(0, y+face.Metrics().Ascent.Ceil())}
				d.DrawString(line)
				y += lineH
			}
			face.Close()
		case "hr":
			t := max(2, int(size/14))
			draw.Draw(g, image.Rect(0, y, w, y+t), image.Black, image.Point{}, draw.Src)
			y += t
		case "qr":
			bm, err := qrcode.NewQRCodeWriter().Encode(it.text, gozxing.BarcodeFormat_QR_CODE, 0, 0,
				map[gozxing.EncodeHintType]interface{}{gozxing.EncodeHintType_MARGIN: 0, gozxing.EncodeHintType_CHARACTER_SET: "UTF-8"})
			if err != nil {
				return nil, 0, fmt.Errorf("QR-Code: %w", err)
			}
			n := bm.GetWidth()
			// Modulgröße mit der Schrift skalieren, ganzzahlig, höchstens halbe Breite
			mod := max(3, min(int(size/5), w/2/n))
			drawMatrix(g, bm, (w-n*mod)/2, y, mod, 1)
			y += n * mod
		case "bc":
			bm, err := oned.NewCode128Writer().Encode(it.text, gozxing.BarcodeFormat_CODE_128, 0, 0, nil)
			if err != nil {
				return nil, 0, fmt.Errorf("Barcode: %w", err)
			}
			n := bm.GetWidth()
			mod := max(2, min(4, w/n))
			if n*2 > w {
				return nil, 0, fmt.Errorf("barcode %q is too long for the label", it.text)
			}
			bh := int(size * 2.2)
			drawMatrix(g, bm, (w-n*mod)/2, y, mod, bh)
			y += bh
			face, _ := opentype.NewFace(fontReg, &opentype.FaceOptions{Size: size * 0.7, DPI: 72, Hinting: font.HintingFull})
			adv := font.MeasureString(face, it.text).Ceil()
			d := &font.Drawer{Dst: g, Src: image.Black, Face: face, Dot: fixed.P((w-adv)/2, y+face.Metrics().Ascent.Ceil()+2)}
			d.DrawString(it.text)
			y += face.Metrics().Height.Ceil() + 2
			face.Close()
		}
	}
	return g, y, nil
}

// drawMatrix zeichnet eine Barcode-Matrix; bei 1D-Codes (Höhe 1) wird jede Spalte hoch gezogen.
func drawMatrix(g *image.Gray, bm *gozxing.BitMatrix, x0, y0, mod, barH int) {
	for r := 0; r < bm.GetHeight(); r++ {
		for c := 0; c < bm.GetWidth(); c++ {
			if !bm.Get(c, r) {
				continue
			}
			hgt := mod
			if bm.GetHeight() == 1 {
				hgt = barH
			}
			draw.Draw(g, image.Rect(x0+c*mod, y0+r*mod, x0+(c+1)*mod, y0+r*mod+hgt), image.Black, image.Point{}, draw.Src)
		}
	}
}

// wrap bricht Text an Wortgrenzen um (zu lange Wörter zeichenweise).
func wrap(face font.Face, text string, w int) []string {
	var lines []string
	cur := ""
	fits := func(s string) bool { return font.MeasureString(face, s).Ceil() <= w }
	for _, word := range strings.Fields(text) {
		try := word
		if cur != "" {
			try = cur + " " + word
		}
		if fits(try) {
			cur = try
			continue
		}
		if cur != "" {
			lines = append(lines, cur)
		}
		cur = ""
		for !fits(word) {
			rs := []rune(word)
			i := len(rs) - 1
			for i > 1 && !fits(string(rs[:i])) {
				i--
			}
			lines = append(lines, string(rs[:i]))
			word = string(rs[i:])
		}
		cur = word
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

// TestLabel: Rahmen 2 mm vom Rand (zum Prüfen der Kalibrierung) plus Einstellungen.
func TestLabel(lay Layout, cfg LabelConfig, offXmm, offYmm float64) (*Page, error) {
	comp := "zlib"
	if cfg.NoCompression {
		comp = "off"
	}
	msg := fmt.Sprintf("# Test label\n%s\n---\nDensity %d · speed %d\nOffset %+.1f mm / %+.1f mm · compression %s\nLabel %s × %s mm, gap %s mm\n\nThe frame should sit 2 mm from every edge.\n\nQR: Test label %s",
		time.Now().Format("2006-01-02 15:04"), cfg.Density, cfg.Speed, offXmm, offYmm, comp,
		mm(cfg.WidthMM), mm(cfg.HeightMM), mm(cfg.GapMM), time.Now().Format("2006-01-02T15:04:05"))
	l := lay
	l.Margin = max(lay.Margin, 40) // 5 mm, so the text does not touch the frame
	if cfg.HeightMM < 40 {         // short labels: size only, no QR code
		msg = fmt.Sprintf("Test %s × %s mm", mm(cfg.WidthMM), mm(cfg.HeightMM))
		l.Margin = 24
	}
	p, err := RenderText(msg, l)
	if err != nil {
		return nil, err
	}
	// Rahmen 2 mm vom Rand, 2 Punkte stark, mit Versatz wie alles andere
	m := p.Mono
	x0, y0 := 16+lay.OffX, 16+lay.OffY
	x1, y1 := lay.W-16+lay.OffX, lay.H-16+lay.OffY
	m.Fill(x0, y0, x1, y0+2, true)
	m.Fill(x0, y1-2, x1, y1, true)
	m.Fill(x0, y0, x0+2, y1, true)
	m.Fill(x1-2, y0, x1, y1, true)
	p.Notes = []string{"Test label"}
	return p, nil
}
