package main

import (
	"fmt"
	"image"
	"log"
	"math"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/common"
	"github.com/makiuchi-d/gozxing/datamatrix"
	dmdetector "github.com/makiuchi-d/gozxing/datamatrix/detector"
	"github.com/makiuchi-d/gozxing/qrcode"
	qrdetector "github.com/makiuchi-d/gozxing/qrcode/detector"
)

// Warum das Ganze: Beim Verkleinern (z. B. GLS-Label von A4 auf 4×6 ≈ 73 %) fallen
// die Module eines Datamatrix-Codes auf krumme Punktzahlen (2,7 Punkte). Manche Module
// werden dann 2, andere 3 Punkte breit, und der Code ist kaum noch scanbar. Deshalb
// wird jeder gefundene 2D-Code aus einer hochaufgelösten Kopie abgetastet und mit
// genau ganzzahligen Punkten pro Modul neu gezeichnet. Am Drucker getestet: vorher
// „nur nach mehreren Versuchen“, nachher „scannt super“.

type codeKind struct {
	name   string
	reader gozxing.Reader
	// dimension liefert Modulanzahl und Symbol-Rechteck (in Pixeln der Vorlage)
	dimension func(bm *gozxing.BitMatrix) (n int, box rect, err error)
}

var codeKinds = []codeKind{
	{"Datamatrix", datamatrix.NewDataMatrixReader(), dmDimension},
	{"QR-Code", qrcode.NewQRCodeReader(), qrDimension},
}

var decodeHints = map[gozxing.DecodeHintType]interface{}{gozxing.DecodeHintType_TRY_HARDER: true}

func pointsBox(pts []gozxing.ResultPoint) (x0, y0, x1, y1 float64) {
	x0, y0, x1, y1 = math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, p := range pts {
		x0, y0 = math.Min(x0, p.GetX()), math.Min(y0, p.GetY())
		x1, y1 = math.Max(x1, p.GetX()), math.Max(y1, p.GetY())
	}
	return
}

// dmDimension: Der Datamatrix-Detektor liefert die Eckmodule (Modulmitten) und das Raster.
func dmDimension(bm *gozxing.BitMatrix) (int, rect, error) {
	d, err := dmdetector.NewDetector(bm)
	if err != nil {
		return 0, rect{}, err
	}
	r, err := d.Detect()
	if err != nil {
		return 0, rect{}, err
	}
	return squareBox(r, 0.5)
}

// qrDimension: Beim QR-Code liefert der Detektor die Mitten der Suchmuster (3,5 Module vom Rand).
func qrDimension(bm *gozxing.BitMatrix) (int, rect, error) {
	r, err := qrdetector.NewDetector(bm).Detect(nil)
	if err != nil {
		return 0, rect{}, err
	}
	pts := r.GetPoints()
	if len(pts) > 3 {
		r = common.NewDetectorResult(r.GetBits(), pts[:3]) // Ausrichtungsmuster ignorieren
	}
	return squareBox(r, 3.5)
}

// squareBox rechnet aus Detektorpunkten und Modulanzahl das Symbolrechteck aus.
// inset = Abstand der Punkte vom Symbolrand in Modulen.
func squareBox(r *common.DetectorResult, inset float64) (int, rect, error) {
	n := r.GetBits().GetWidth()
	if r.GetBits().GetHeight() != n {
		return 0, rect{}, fmt.Errorf("rectangular code (%d×%d) is not redrawn", n, r.GetBits().GetHeight())
	}
	x0, y0, x1, y1 := pointsBox(r.GetPoints())
	span := float64(n) - 2*inset
	px, py := (x1-x0)/span, (y1-y0)/span
	if px <= 0 || py <= 0 || math.Abs(px/py-1) > 0.1 {
		return 0, rect{}, fmt.Errorf("code is tilted or distorted")
	}
	return n, rect{x0 - inset*px, y0 - inset*py, float64(n) * px, float64(n) * py}, nil
}

// candidate ist ein dichter, ungefähr quadratischer Fleck – vielleicht ein 2D-Code.
type candidate struct{ x0, y0, x1, y1 int }

// findCandidates sucht im Etikettenbild zusammenhängende dichte Flecken.
func findCandidates(m *Mono) []candidate {
	const grow = 2
	w, h := m.W, m.H
	// Dilatation: Module eines Codes verschmelzen zu einer Fläche, Text bleibt in Zeilen
	tmp := make([]bool, w*h)
	for y := 0; y < h; y++ {
		run := -1 << 30
		for x := -grow; x < w+grow; x++ {
			if x+grow < w && m.Get(x+grow, y) {
				run = x + grow
			}
			if x >= 0 && x < w && x-run <= 2*grow {
				tmp[y*w+x] = true
			}
		}
	}
	grown := make([]bool, w*h)
	for x := 0; x < w; x++ {
		run := -1 << 30
		for y := -grow; y < h+grow; y++ {
			if y+grow < h && tmp[(y+grow)*w+x] {
				run = y + grow
			}
			if y >= 0 && y < h && y-run <= 2*grow {
				grown[y*w+x] = true
			}
		}
	}
	seen := make([]bool, w*h)
	var out []candidate
	stack := []int{}
	for i := range grown {
		if !grown[i] || seen[i] {
			continue
		}
		c := candidate{w, h, -1, -1}
		stack = append(stack[:0], i)
		seen[i] = true
		for len(stack) > 0 {
			j := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			x, y := j%w, j/w
			c.x0, c.y0, c.x1, c.y1 = min(c.x0, x), min(c.y0, y), max(c.x1, x), max(c.y1, y)
			for _, nb := range [4]int{j - 1, j + 1, j - w, j + w} {
				if nb < 0 || nb >= len(grown) || seen[nb] || !grown[nb] {
					continue
				}
				if (nb == j-1 && x == 0) || (nb == j+1 && x == w-1) {
					continue
				}
				seen[nb] = true
				stack = append(stack, nb)
			}
		}
		bw, bh := c.x1-c.x0+1, c.y1-c.y0+1
		if bw < 20 || bh < 20 || bw > w*9/10 || bh > h*9/10 {
			continue
		}
		if r := float64(bw) / float64(bh); r < 0.7 || r > 1.43 {
			continue
		}
		black := 0
		for y := c.y0; y <= c.y1; y++ {
			for x := c.x0; x <= c.x1; x++ {
				if m.Get(x, y) {
					black++
				}
			}
		}
		if d := float64(black) / float64(bw*bh); d < 0.2 || d > 0.8 {
			continue
		}
		out = append(out, c)
	}
	return out
}

func grayCrop(g *image.Gray, x0, y0, x1, y1 int) *image.Gray {
	b := g.Bounds()
	x0, y0 = max(x0, b.Min.X), max(y0, b.Min.Y)
	x1, y1 = min(x1, b.Max.X), min(y1, b.Max.Y)
	if x1 <= x0 || y1 <= y0 {
		return nil
	}
	return cropGray(g, rect{float64(x0), float64(y0), float64(x1 - x0), float64(y1 - y0)})
}

func decodeGray(img image.Image, r gozxing.Reader) (*gozxing.Result, *gozxing.BinaryBitmap, error) {
	bmp, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(gozxing.NewLuminanceSourceFromImage(img)))
	if err != nil {
		return nil, nil, err
	}
	res, err := r.Decode(bmp, decodeHints)
	r.Reset()
	return res, bmp, err
}

// regenerateCodes zeichnet alle erkannten 2D-Codes in m neu. hi ist dieselbe
// Fläche k-mal so hoch aufgelöst. Liefert Notizen für das Protokoll.
// scale: Maßstab des Dokuments. Ab Originalgröße (≥ 100 %) wird ein Code nie kleiner
// als im Original (Frankiercodes haben Mindestmodulgrößen) – dann wird notfalls aufgerundet.
// 0 = unbekannt (Bilder ohne Größe).
func regenerateCodes(m *Mono, hi *image.Gray, k, scale float64, debug bool) []string {
	var notes []string
	for _, c := range findCandidates(m) {
		note, ok := regenerateOne(m, hi, k, c, scale, debug)
		if note != "" && (ok || debug) {
			notes = append(notes, note)
		}
	}
	return notes
}

func regenerateOne(m *Mono, hi *image.Gray, k float64, c candidate, scale float64, debug bool) (string, bool) {
	size := max(c.x1-c.x0, c.y1-c.y0)
	pad := size/5 + 4
	ox, oy := int(float64(c.x0-pad)*k), int(float64(c.y0-pad)*k)
	crop := grayCrop(hi, ox, oy, int(float64(c.x1+pad)*k), int(float64(c.y1+pad)*k))
	if crop == nil {
		return "", false
	}
	ox, oy = max(ox, 0), max(oy, 0)
	for _, kind := range codeKinds {
		res, bmp, err := decodeGray(crop, kind.reader)
		if err != nil {
			continue
		}
		text := res.GetText()
		bm, err := bmp.GetBlackMatrix()
		if err != nil {
			return "", false
		}
		n, box, err := kind.dimension(bm)
		if err != nil {
			return fmt.Sprintf("%s detected but not redrawn: %v", kind.name, err), false
		}
		box = refineBox(crop, box, n)
		pitch := box.W / float64(n) // Pixel der Vorlage pro Modul
		dots := pitch / k           // Druckpunkte pro Modul im Etikett
		if dots < 1.6 {
			return fmt.Sprintf("%s %d×%d: modules too small (%.1f dots)", kind.name, n, n, dots), false
		}
		// alte Lage im Etikett
		ocx := (float64(ox) + box.X + box.W/2) / k
		ocy := (float64(oy) + box.Y + box.H/2) / k
		old := rect{ocx - box.W/k/2, ocy - box.H/k/2, box.W / k, box.H / k}
		// Modulgröße wählen: gerundet; bei Originalgröße nie kleiner als vorher.
		// Größer werden darf ein Code nur, wenn rundherum frei ist.
		choices := []int{int(math.Round(dots))}
		if scale >= 0.99 && float64(choices[0]) < dots/scale-0.05 { // kleiner als im Original
			choices = []int{int(math.Ceil(dots)), choices[0]}
		}
		mod := 0
		for _, c := range choices {
			if c < 2 || float64(c*n) > old.W*1.25 {
				continue
			}
			if free(m, old, float64(c*n)) {
				mod = c
				break
			}
		}
		if mod == 0 {
			return fmt.Sprintf("%s %d×%d: no room to redraw, printed the original", kind.name, n, n), false
		}
		// Module in der hochaufgelösten Vorlage abtasten (Mitte jedes Moduls, 3×3-Mehrheit)
		grid := make([]bool, n*n)
		for r := 0; r < n; r++ {
			for col := 0; col < n; col++ {
				cx := box.X + (float64(col)+0.5)*pitch
				cy := box.Y + (float64(r)+0.5)*pitch
				dark := 0
				for dy := -1; dy <= 1; dy++ {
					for dx := -1; dx <= 1; dx++ {
						x := min(max(int(cx+float64(dx)*pitch/4), 0), crop.Rect.Dx()-1)
						y := min(max(int(cy+float64(dy)*pitch/4), 0), crop.Rect.Dy()-1)
						if crop.Pix[y*crop.Stride+x] < 128 {
							dark++
						}
					}
				}
				grid[r*n+col] = dark >= 5
			}
		}
		// neu zeichnen, mittig an der alten Stelle
		sz := mod * n
		x0, y0 := int(math.Round(ocx-float64(sz)/2)), int(math.Round(ocy-float64(sz)/2))
		backup := m.Clone()
		// alte und neue Fläche leeren: Wird der Code kleiner, blieben sonst Reste des alten
		// als Rand stehen und zerstörten die Ruhezone (bei 130 % gesehen, 4,4 → 4 Punkte)
		m.Fill(int(math.Floor(old.X))-1, int(math.Floor(old.Y))-1, int(math.Ceil(old.X+old.W))+1, int(math.Ceil(old.Y+old.H))+1, false)
		m.Fill(x0-1, y0-1, x0+sz+1, y0+sz+1, false)
		for r := 0; r < n; r++ {
			for col := 0; col < n; col++ {
				if grid[r*n+col] {
					m.Fill(x0+col*mod, y0+r*mod, x0+(col+1)*mod, y0+(r+1)*mod, true)
				}
			}
		}
		// Gegenprobe: genau die neu gezeichneten Module, freigestellt auf Weiß (Nachbarn wie
		// Logos oder Text würden den Detektor sonst stören), doppelt vergrößert
		q := 4 * mod
		check := NewMono(sz+2*q, sz+2*q)
		for y := 0; y < sz; y++ {
			for x := 0; x < sz; x++ {
				if m.Get(x0+x, y0+y) {
					check.Set(q+x, q+y, true)
				}
			}
		}
		ok := false
		if r2, _, err := decodeGray(resizeNearest(check.Image(), 2), kind.reader); err == nil && r2.GetText() == text {
			ok = true
		}
		// zweite Probe: im fertigen Etikett mit echter Umgebung (2 Module Ruhezone)
		if ok {
			qz := 2 * mod
			sub := grayCrop(m.Image(), x0-qz, y0-qz, x0+sz+qz, y0+sz+qz)
			if sub == nil {
				ok = false
			} else if r3, _, err := decodeGray(resizeNearest(sub, 2), kind.reader); err != nil || r3.GetText() != text {
				ok = false
				log.Printf("%s %d×%d: not readable on the finished label, keeping the original", kind.name, n, n)
			}
		}
		if debug {
			log.Printf("%s %d×%d: source %.0f,%.0f %.0f×%.0f px (k=%.1f), %.2f → %d dots/module, target %d,%d", kind.name, n, n, box.X, box.Y, box.W, box.H, k, dots, mod, x0, y0)
		}
		if !ok {
			copy(m.Bits, backup.Bits)
			log.Printf("%s %d×%d: check failed, keeping the original", kind.name, n, n)
			return fmt.Sprintf("%s %d×%d: check failed, printed the original", kind.name, n, n), false
		}
		if debug {
			log.Printf("%s %d×%d redrawn: %.2f → %d dots/module, content %q", kind.name, n, n, dots, mod, text)
		}
		return fmt.Sprintf("%s %d×%d redrawn (%.1f → %d dots/module)", kind.name, n, n, dots, mod), true
	}
	return "", false
}

// free prüft, ob ein auf size Punkte vergrößerter Code (mittig auf old) nichts
// außerhalb des alten Codes überdecken würde (1 Punkt Ruhezone eingerechnet).
func free(m *Mono, old rect, size float64) bool {
	cx, cy := old.X+old.W/2, old.Y+old.H/2
	x0, y0 := int(math.Floor(cx-size/2))-1, int(math.Floor(cy-size/2))-1
	x1, y1 := int(math.Ceil(cx+size/2))+1, int(math.Ceil(cy+size/2))+1
	ox0, oy0 := int(math.Floor(old.X))-1, int(math.Floor(old.Y))-1
	ox1, oy1 := int(math.Ceil(old.X+old.W))+1, int(math.Ceil(old.Y+old.H))+1
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if x >= ox0 && x < ox1 && y >= oy0 && y < oy1 {
				continue
			}
			if m.Get(x, y) {
				return false
			}
		}
	}
	return true
}

// refineBox korrigiert das Symbolrechteck anhand der echten Kanten. Die Detektorpunkte
// liegen manchmal einige Pixel daneben (gemessen: 361 statt 353 px bei einer
// Internetmarke), über 26 Module summiert sich das auf ein halbes Modul. Jede Randzeile
// und -spalte eines Datamatrix- oder QR-Codes ist zu mindestens ~40 % dunkel
// (Suchmuster durchgehend, Taktleiste abwechselnd), Nachbarn außerhalb kaum.
func refineBox(g *image.Gray, box rect, n int) rect {
	p := box.W / float64(n)
	x0, y0 := max(int(box.X-p), 0), max(int(box.Y-p), 0)
	x1, y1 := min(int(box.X+box.W+p), g.Rect.Dx()-1), min(int(box.Y+box.H+p), g.Rect.Dy()-1)
	dark := func(x, y int) bool { return g.Pix[y*g.Stride+x] < 128 }
	need := 0.3 * box.H
	first, last := -1, -1
	for x := x0; x <= x1; x++ {
		c := 0
		for y := int(box.Y); y < int(box.Y+box.H) && y < g.Rect.Dy(); y++ {
			if dark(x, y) {
				c++
			}
		}
		if float64(c) >= need {
			if first < 0 {
				first = x
			}
			last = x
		}
	}
	top, bottom := -1, -1
	for y := y0; y <= y1; y++ {
		c := 0
		for x := int(box.X); x < int(box.X+box.W) && x < g.Rect.Dx(); x++ {
			if dark(x, y) {
				c++
			}
		}
		if float64(c) >= need {
			if top < 0 {
				top = y
			}
			bottom = y
		}
	}
	if first < 0 || top < 0 {
		return box
	}
	r := rect{float64(first), float64(top), float64(last - first + 1), float64(bottom - top + 1)}
	if math.Abs(r.W/box.W-1) > 0.15 || math.Abs(r.H/box.H-1) > 0.15 || math.Abs(r.W/r.H-1) > 0.05 {
		return box // unplausibel, lieber beim Detektor bleiben
	}
	return r
}

func resizeNearest(g *image.Gray, f int) *image.Gray {
	w, h := g.Rect.Dx(), g.Rect.Dy()
	out := image.NewGray(image.Rect(0, 0, w*f, h*f))
	for y := 0; y < h*f; y++ {
		for x := 0; x < w*f; x++ {
			out.Pix[y*out.Stride+x] = g.Pix[(y/f)*g.Stride+x/f]
		}
	}
	return out
}
