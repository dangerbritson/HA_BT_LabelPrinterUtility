package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Profile legen fest, wie eine Seite auf das Etikett kommt.
const (
	profAuto   = "auto"   // Seite in Etikettengröße → ganz; sonst Inhalt ausschneiden
	profFit    = "fit"    // ganze Seite einpassen
	profActual = "actual" // Originalgröße, mittig
	profCrop   = "crop"   // nur den Inhalt (größter zusammenhängender Block) einpassen
)

var profiles = []string{profAuto, profFit, profActual, profCrop}

// Interne Profile (nicht in den Optionen):
const (
	// profDialog: Seiten aus dem Druckdialog (IPP). Das Gerät hat das Dokument schon auf
	// das Etikett verkleinert – füllt der Inhalt nur einen kleinen Teil der Seite (z. B. ein
	// A4-Versandschein auf 4×6 verkleinert), wird er ausgeschnitten und wieder vergrößert.
	profDialog = "dialog"
	// profCropFit: Inhalt ausschneiden und auch vergrößern
	profCropFit = "cropfit"
	// profCropAny: Inhalt ausschneiden und ganz einpassen (Bilder ohne echte Größe)
	profCropAny = "cropany"
)

// resolveProfile entscheidet für eine Seite, was „auto“ bzw. „dialog“ bedeutet.
// contentFrac liefert den Anteil des Inhalts an der Seitenfläche.
func resolveProfile(profile string, pageIsLabel bool, contentFrac func() float64) string {
	switch profile {
	case profAuto:
		if pageIsLabel {
			return profFit
		}
		return profCrop
	case profDialog:
		if !pageIsLabel {
			return profCrop
		}
		if contentFrac() < 0.5 {
			return profCropFit
		}
		return profFit
	}
	return profile
}

// Anzeigenamen für Home Assistant und die Oberfläche
var profileNames = map[string]string{
	profAuto:   "Automatic",
	profFit:    "Fit whole page",
	profActual: "Actual size",
	profCrop:   "Crop to content",
}

// Layout beschreibt das Etikett in Druckpunkten.
type Layout struct {
	W, H       int // Etikett
	Margin     int // Rand beim Einpassen
	OffX, OffY int // Kalibrierung (positiv = nach rechts / unten)
	Codes      bool
	Debug      bool
	Raster     string // auto | threshold | dither
}

// Rastermodus: Der Drucker kennt nur Schwarz und Weiß. „Graustufen“ heißt Rastern
// (Floyd-Steinberg), „Schwarz-weiß“ harter Schwellwert (scharfe Codes und Schrift).
const (
	rasterAuto      = "auto"
	rasterThreshold = "threshold"
	rasterDither    = "dither"
)

var rasterModes = []string{rasterAuto, rasterThreshold, rasterDither}

var rasterNames = map[string]string{
	rasterAuto:      "Automatic",
	rasterThreshold: "Black and white",
	rasterDither:    "Grayscale",
}

func validRaster(m string) bool { return m == rasterAuto || m == rasterThreshold || m == rasterDither }

// wantDither entscheidet, ob eine Seite gerastert wird.
func wantDither(mode string, g *image.Gray) bool {
	switch mode {
	case rasterDither:
		return true
	case rasterThreshold:
		return false
	}
	return isPhoto(g)
}

// Page ist eine fertig gerasterte Etikettenseite.
type Page struct {
	Mono  *Mono
	Notes []string // was gemacht wurde (Zuschnitt, Drehung, neu gezeichnete Codes …)
}

const maxPages = 50

func isPDF(b []byte) bool { return bytes.HasPrefix(bytes.TrimLeft(b, "\x00\t\r\n "), []byte("%PDF")) }

// RenderDocument rastert PDF oder Bild zu Etikettenseiten.
func RenderDocument(data []byte, profile string, lay Layout) ([]*Page, error) {
	if profile == "" {
		profile = profAuto
	}
	if isPDF(data) {
		return renderPDF(data, profile, lay)
	}
	var raster []rasterPage
	var err error
	switch {
	case isPWGRaster(data):
		raster, err = decodePWG(data)
	case isURF(data):
		raster, err = decodeURF(data)
	default:
		img, _, derr := image.Decode(bytes.NewReader(data))
		if derr != nil {
			return nil, errors.New("unknown format, expected PDF, PNG, JPEG, GIF, PWG or Apple raster")
		}
		raster = []rasterPage{{Gray: toGray(img)}}
	}
	if err != nil {
		return nil, err
	}
	var pages []*Page
	for _, rp := range raster {
		p, err := renderImage(rp.Gray, rp.DPI, profile, lay)
		if err != nil {
			return nil, err
		}
		pages = append(pages, p)
	}
	return pages, nil
}

// ------------------------------------------------------------ Geometrie

// rect in einer beliebigen Einheit (Punkte, Pixel)
type rect struct{ X, Y, W, H float64 }

// labelLike: Hat die Seite (ungefähr) das Seitenverhältnis und die Größe des Etiketts?
func labelLike(wPt, hPt float64, lay Layout) bool {
	lw, lh := float64(lay.W)/dotsPerMM*72/25.4, float64(lay.H)/dotsPerMM*72/25.4
	if wPt > hPt != (lw > lh) {
		lw, lh = lh, lw
	}
	return math.Abs(wPt/lw-1) < 0.08 && math.Abs(hPt/lh-1) < 0.08
}

// placement berechnet Drehung und Maßstab, mit dem ein Inhalt von cw×ch Punkten
// (bei 203 dpi gemessen) in das Etikett passt.
func placement(cw, ch float64, profile string, lay Layout) (rotate bool, scale float64) {
	bw, bh := float64(lay.W-2*lay.Margin), float64(lay.H-2*lay.Margin)
	labelPortrait := lay.H >= lay.W
	rotate = (cw > ch*1.05) == labelPortrait && math.Abs(cw-ch) > 0.05*max(cw, ch)
	if rotate {
		cw, ch = ch, cw
	}
	if profile == profActual {
		return rotate, 1
	}
	scale = math.Min(bw/cw, bh/ch)
	switch {
	case (profile == profCrop || profile == profAuto) && scale > maxEnlarge:
		scale = maxEnlarge // höchstens 130 %: kleine Labels füllen das Etikett besser, ohne aufgeblasen zu wirken
	case profile == profCropFit:
		// Höchstens die Verkleinerung des Druckdialogs rückgängig machen: Der Client hat
		// eine A4-Hochformatseite aufs Etikett gestaucht. So kommen Versandlabels und
		// Frankierungen (Internetmarke) wieder etwa in Originalgröße heraus.
		if undo := a4Undo(lay); scale > undo {
			scale = undo
		}
	}
	return rotate, scale
}

// maxEnlarge: So weit dürfen ausgeschnittene PDF-Inhalte im Profil „Automatisch“ wachsen,
// wenn auf dem Etikett Platz ist (Wunsch des Nutzers, vorher 100 %).
const maxEnlarge = 1.3

// a4Undo: Kehrwert des Faktors, mit dem ein Druckdialog A4 hochkant aufs Etikett verkleinert.
func a4Undo(lay Layout) float64 {
	wmm, hmm := float64(lay.W)/dotsPerMM, float64(lay.H)/dotsPerMM
	a4w, a4h := 210.0, 297.0
	if wmm > hmm {
		a4w, a4h = a4h, a4w
	}
	return 1.03 / math.Min(wmm/a4w, hmm/a4h) // 3 % Luft für Ränder des Clients
}

// compose dreht den gerasterten Inhalt bei Bedarf und setzt ihn mittig (plus Versatz) aufs Etikett.
func compose(content *Mono, rotate bool, lay Layout) *Mono {
	if rotate {
		content = content.RotateCW()
	}
	page := NewMono(lay.W, lay.H)
	page.Blit(content, (lay.W-content.W)/2+lay.OffX, (lay.H-content.H)/2+lay.OffY)
	return page
}

// ------------------------------------------------------------ Inhaltserkennung

// contentBox findet den Hauptinhalt einer Seite (Graustufen, beliebige Auflösung,
// px Pixel pro mm). Zeilen mit Tinte werden zu Blöcken zusammengefasst; einzelne
// dünne Linien mit Abstand (Schnittlinien, Falzmarken) zählen nicht, Blöcke mit
// weniger als 8 mm Abstand gehören zusammen, gewählt wird der mit der meisten Tinte.
func contentBox(g *image.Gray, px float64) (rect, bool) {
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	dark := func(x, y int) bool { return g.Pix[y*g.Stride+x] < 160 }
	rowInk := make([]int, h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if dark(x, y) {
				rowInk[y]++
			}
		}
	}
	type block struct{ y0, y1, ink int }
	var blocks []block
	gapSmall := int(2*px + 0.5)
	for y := 0; y < h; {
		if rowInk[y] < 2 {
			y++
			continue
		}
		b := block{y0: y}
		empty := 0
		for ; y < h; y++ {
			if rowInk[y] >= 2 {
				empty = 0
				b.y1 = y
				b.ink += rowInk[y]
			} else if empty++; empty > gapSmall {
				break
			}
		}
		blocks = append(blocks, b)
	}
	// dünne Linien (≤ 1 mm) mit Abstand zu allem anderen verwerfen
	thin := int(px + 0.5)
	var kept []block
	for _, b := range blocks {
		if b.y1-b.y0+1 > thin {
			kept = append(kept, b)
		}
	}
	if len(kept) == 0 {
		kept = blocks
	}
	if len(kept) == 0 {
		return rect{}, false
	}
	// benachbarte Blöcke (< 8 mm Abstand) zusammenfassen, den mit der meisten Tinte nehmen
	gapBig := int(8 * px)
	var groups []block
	for _, b := range kept {
		if n := len(groups); n > 0 && b.y0-groups[n-1].y1 <= gapBig {
			groups[n-1].y1 = b.y1
			groups[n-1].ink += b.ink
			continue
		}
		groups = append(groups, b)
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].ink > groups[j].ink })
	best := groups[0]
	x0, x1 := w, -1
	for y := best.y0; y <= best.y1; y++ {
		for x := 0; x < w; x++ {
			if dark(x, y) {
				x0, x1 = min(x0, x), max(x1, x)
			}
		}
	}
	m := px // 1 mm Luft
	r := rect{X: float64(x0) - m, Y: float64(best.y0) - m, W: float64(x1-x0+1) + 2*m, H: float64(best.y1-best.y0+1) + 2*m}
	r.X, r.Y = math.Max(r.X, 0), math.Max(r.Y, 0)
	r.W, r.H = math.Min(r.W, float64(w)-r.X), math.Min(r.H, float64(h)-r.Y)
	return r, true
}

// ------------------------------------------------------------ PDF

// renderPDF rastert jede Seite zweimal mit pdftoppm: grob zum Vermessen und dann
// genau in der Zielauflösung (ohne Kantenglättung, damit Codes scharf bleiben).
func renderPDF(data []byte, profile string, lay Layout) ([]*Page, error) {
	dir, err := os.MkdirTemp("", "jadens-pdf-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	pdf := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(pdf, data, 0o600); err != nil {
		return nil, err
	}
	const lowDPI = 50
	if err := run("pdftoppm", "-r", strconv.Itoa(lowDPI), "-gray", "-l", strconv.Itoa(maxPages), pdf, filepath.Join(dir, "low")); err != nil {
		return nil, err
	}
	lows, _ := filepath.Glob(filepath.Join(dir, "low-*.pgm"))
	sort.Slice(lows, func(i, j int) bool { return pageNo(lows[i]) < pageNo(lows[j]) })
	if len(lows) == 0 {
		return nil, errors.New("PDF has no pages")
	}
	var pages []*Page
	for i, lp := range lows {
		low, err := readPGM(lp)
		if err != nil {
			return nil, err
		}
		p, err := renderPDFPage(pdf, pageNo(lp), low, lowDPI, profile, lay)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", i+1, err)
		}
		pages = append(pages, p)
	}
	return pages, nil
}

func pageNo(path string) int {
	base := strings.TrimSuffix(filepath.Base(path), ".pgm")
	n, _ := strconv.Atoi(base[strings.LastIndex(base, "-")+1:])
	return n
}

func renderPDFPage(pdf string, n int, low *image.Gray, lowDPI float64, profile string, lay Layout) (*Page, error) {
	pg := &Page{}
	lw, lh := float64(low.Bounds().Dx()), float64(low.Bounds().Dy())
	wPt, hPt := lw/lowDPI*72, lh/lowDPI*72
	prof := resolveProfile(profile, labelLike(wPt, hPt, lay), func() float64 {
		r, ok := contentBox(low, lowDPI/25.4)
		if !ok {
			return 1
		}
		return r.W * r.H / (lw * lh)
	})
	// Ausschnitt in Punkten (1/72 Zoll)
	area := rect{0, 0, wPt, hPt}
	if prof == profCrop || prof == profCropFit {
		r, ok := contentBox(low, lowDPI/25.4)
		if !ok {
			return nil, errors.New("page is blank")
		}
		area = rect{r.X / lowDPI * 72, r.Y / lowDPI * 72, r.W / lowDPI * 72, r.H / lowDPI * 72}
		pg.Notes = append(pg.Notes, fmt.Sprintf("cropped %.0f×%.0f mm of content", area.W/72*25.4, area.H/72*25.4))
	}
	rot, scale := placement(area.W/72*203, area.H/72*203, prof, lay)
	dpi := 203 * scale
	x, y := int(area.X/72*dpi+0.5), int(area.Y/72*dpi+0.5)
	w, h := int(area.W/72*dpi+0.5), int(area.H/72*dpi+0.5)
	if w < 1 || h < 1 {
		return nil, errors.New("content too small")
	}
	target, err := renderCrop(pdf, n, dpi, x, y, w, h)
	if err != nil {
		return nil, err
	}
	if wantDither(lay.Raster, target) {
		// Foto im PDF (z. B. Bild vom Handy über den Druckdialog): rastern statt hart schneiden
		pg.Mono = compose(Dither(lighten(target)), rot, lay)
		if rot {
			pg.Notes = append(pg.Notes, "rotated")
		}
		pg.Notes = append(pg.Notes, "dithered (grayscale)", fmt.Sprintf("scale %.0f %%", scale*100))
		return pg, nil
	}
	content := Threshold(target, 128)
	if lay.Codes {
		// hochaufgelöste Kopie desselben Ausschnitts, um Barcodes sauber abzutasten
		k := 4.0
		for k > 1 && float64(w*h)*k*k > 40e6 {
			k--
		}
		if k >= 2 {
			hi, err := renderCrop(pdf, n, dpi*k, int(float64(x)*k), int(float64(y)*k), int(float64(w)*k), int(float64(h)*k))
			if err == nil {
				pg.Notes = append(pg.Notes, regenerateCodes(content, hi, k, scale, lay.Debug)...)
			} else {
				log.Printf("high-resolution copy failed: %v", err)
			}
		}
	}
	if rot {
		pg.Notes = append(pg.Notes, "rotated")
	}
	pg.Notes = append(pg.Notes, fmt.Sprintf("scale %.0f %%", scale*100))
	pg.Mono = compose(content, rot, lay)
	return pg, nil
}

func renderCrop(pdf string, page int, dpi float64, x, y, w, h int) (*image.Gray, error) {
	out := pdf + fmt.Sprintf("-crop-%d", page)
	err := run("pdftoppm", "-r", strconv.FormatFloat(dpi, 'f', 3, 64), "-gray", "-aa", "no", "-aaVector", "no",
		"-f", strconv.Itoa(page), "-l", strconv.Itoa(page), "-singlefile",
		"-x", strconv.Itoa(x), "-y", strconv.Itoa(y), "-W", strconv.Itoa(w), "-H", strconv.Itoa(h), pdf, out)
	if err != nil {
		return nil, err
	}
	defer os.Remove(out + ".pgm")
	return readPGM(out + ".pgm")
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("%s is not installed (poppler-utils)", name)
		}
		return fmt.Errorf("%s: %v %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// readPGM liest ein binäres PGM (P5, 8 Bit), wie es pdftoppm -gray schreibt.
func readPGM(path string) (*image.Gray, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var vals []int
	var magic string
	for len(vals) < 3 {
		var tok string
		if _, err := fmt.Fscan(r, &tok); err != nil {
			return nil, fmt.Errorf("PGM: %w", err)
		}
		if strings.HasPrefix(tok, "#") {
			r.ReadString('\n')
			continue
		}
		if magic == "" {
			magic = tok
			continue
		}
		v, err := strconv.Atoi(tok)
		if err != nil {
			return nil, fmt.Errorf("PGM: %w", err)
		}
		vals = append(vals, v)
	}
	if magic != "P5" || vals[2] != 255 {
		return nil, fmt.Errorf("PGM: format %s/%d not supported", magic, vals[2])
	}
	r.ReadByte() // ein Trennzeichen nach dem Kopf
	g := image.NewGray(image.Rect(0, 0, vals[0], vals[1]))
	if _, err := io.ReadFull(r, g.Pix); err != nil {
		return nil, fmt.Errorf("PGM: %w", err)
	}
	return g, nil
}

// ------------------------------------------------------------ Bilder

// renderImage passt ein Rasterbild aufs Etikett. dpi = 0: Auflösung unbekannt (PNG/JPEG),
// dann gilt bei „Originalgröße“ 1 Bildpunkt = 1 Druckpunkt.
func renderImage(g *image.Gray, dpi int, profile string, lay Layout) (*Page, error) {
	pg := &Page{}
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	// Pixel pro mm (für die Lückenerkennung) und Seitengröße
	px := float64(max(w, h)) / 210 // Annahme ohne Auflösung: etwa A4-Breite
	var isLabel bool
	if dpi > 0 {
		px = float64(dpi) / 25.4
		isLabel = labelLike(float64(w)/float64(dpi)*72, float64(h)/float64(dpi)*72, lay)
	} else {
		lr := float64(lay.W) / float64(lay.H)
		ir := float64(w) / float64(h)
		isLabel = math.Abs(ir/lr-1) < 0.08 || math.Abs(ir*lr-1) < 0.08
	}
	prof := resolveProfile(profile, isLabel, func() float64 {
		r, ok := contentBox(g, px)
		if !ok {
			return 1
		}
		return r.W * r.H / float64(w*h)
	})
	if dpi == 0 && prof == profCrop {
		// Ein PNG/GIF/JPEG hat keine echte Größe – „höchstens 100 %“ (gedacht für
		// Frankierungen in PDFs) ließe ein kleines Bild winzig (388×498 px → 48×62 mm).
		prof = profCropAny
	}
	area := rect{0, 0, float64(w), float64(h)}
	if prof == profCrop || prof == profCropFit || prof == profCropAny {
		if r, ok := contentBox(g, px); ok {
			area = r
			pg.Notes = append(pg.Notes, "cropped to content")
		}
	}
	// Bildpunkte → Druckpunkte bei Originalgröße
	toDots := 1.0
	if dpi > 0 {
		toDots = 203 / float64(dpi)
	}
	rot, scale := placement(area.W*toDots, area.H*toDots, prof, lay)
	f := scale * toDots // Bildpunkte → Etikettpunkte
	sub := cropGray(g, area)
	tw, th := max(1, int(area.W*f+0.5)), max(1, int(area.H*f+0.5))
	small := resizeGray(sub, tw, th)
	var content *Mono
	if wantDither(lay.Raster, small) {
		content = Dither(lighten(small))
		pg.Notes = append(pg.Notes, "dithered (grayscale)")
	} else {
		content = Threshold(small, 128)
		if lay.Codes && f < 0.67 {
			pg.Notes = append(pg.Notes, regenerateCodes(content, sub, 1/f, 0, lay.Debug)...)
		}
	}
	if rot {
		pg.Notes = append(pg.Notes, "rotated")
	}
	pg.Notes = append(pg.Notes, fmt.Sprintf("scale %.0f %%", scale*100))
	pg.Mono = compose(content, rot, lay)
	return pg, nil
}

func cropGray(g *image.Gray, r rect) *image.Gray {
	x0, y0 := int(r.X), int(r.Y)
	x1, y1 := int(r.X+r.W), int(r.Y+r.H)
	out := image.NewGray(image.Rect(0, 0, x1-x0, y1-y0))
	for y := y0; y < y1; y++ {
		copy(out.Pix[(y-y0)*out.Stride:], g.Pix[y*g.Stride+x0:y*g.Stride+x1])
	}
	return out
}

// resizeGray skaliert flächengemittelt (verkleinern) bzw. bilinear (vergrößern).
func resizeGray(g *image.Gray, tw, th int) *image.Gray {
	sw, sh := g.Bounds().Dx(), g.Bounds().Dy()
	out := image.NewGray(image.Rect(0, 0, tw, th))
	fx, fy := float64(sw)/float64(tw), float64(sh)/float64(th)
	for y := 0; y < th; y++ {
		for x := 0; x < tw; x++ {
			if fx >= 1 && fy >= 1 {
				x0, x1 := int(float64(x)*fx), max(int(float64(x+1)*fx), int(float64(x)*fx)+1)
				y0, y1 := int(float64(y)*fy), max(int(float64(y+1)*fy), int(float64(y)*fy)+1)
				sum, n := 0, 0
				for yy := y0; yy < min(y1, sh); yy++ {
					for xx := x0; xx < min(x1, sw); xx++ {
						sum += int(g.Pix[yy*g.Stride+xx])
						n++
					}
				}
				out.Pix[y*out.Stride+x] = uint8(sum / max(n, 1))
				continue
			}
			sx, sy := (float64(x)+0.5)*fx-0.5, (float64(y)+0.5)*fy-0.5
			x0, y0 := int(math.Floor(sx)), int(math.Floor(sy))
			ax, ay := sx-float64(x0), sy-float64(y0)
			at := func(xx, yy int) float64 {
				xx, yy = min(max(xx, 0), sw-1), min(max(yy, 0), sh-1)
				return float64(g.Pix[yy*g.Stride+xx])
			}
			v := at(x0, y0)*(1-ax)*(1-ay) + at(x0+1, y0)*ax*(1-ay) + at(x0, y0+1)*(1-ax)*ay + at(x0+1, y0+1)*ax*ay
			out.Pix[y*out.Stride+x] = uint8(v + 0.5)
		}
	}
	return out
}

// lighten hellt Fotos vor dem Rastern auf (Gamma 1,6): Thermodrucker drucken Punkte
// etwas breiter, als sie sind, ein Foto läuft sonst zu (am JD-668BT gesehen).
func lighten(g *image.Gray) *image.Gray {
	var lut [256]uint8
	for i := range lut {
		lut[i] = uint8(math.Round(255 * math.Pow(float64(i)/255, 1/1.6)))
	}
	out := image.NewGray(g.Rect)
	for i, v := range g.Pix {
		out.Pix[i] = lut[v]
	}
	return out
}

// isPhoto: viele Mitteltöne → Foto (rastern statt hartem Schwellwert).
func isPhoto(g *image.Gray) bool {
	mid := 0
	for _, v := range g.Pix {
		if v > 40 && v < 215 {
			mid++
		}
	}
	return float64(mid) > 0.15*float64(len(g.Pix))
}
