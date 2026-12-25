package main

import (
	"bytes"
	"fmt"
	"image/png"
	"os/exec"
	"strings"
	"testing"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/datamatrix"
)

var testLayout = Layout{W: 800, H: 1200, Margin: 24, OffX: -8, OffY: 8, Codes: true}

// A4-Seite (Graustufen, 2 px/mm) wie ein Versandschein: Label oben, darunter eine
// Schnittlinie mit Abstand und Falzmarken in der Seitenmitte.
func TestContentBoxIgnoresCutLineAndFoldMarks(t *testing.T) {
	const px = 2.0
	g := whiteGray(420, 594)
	fill := func(x0, y0, x1, y1 int) {
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				g.Pix[y*g.Stride+x] = 0
			}
		}
	}
	fill(20, 20, 400, 22) // Rahmen oben
	fill(20, 200, 400, 202)
	fill(20, 20, 22, 202)
	fill(398, 20, 400, 202)
	fill(60, 80, 140, 160)   // Inhalt
	fill(0, 214, 420, 215)   // Schnittlinie 6 mm unter dem Label
	fill(0, 297, 10, 298)    // Falzmarke links
	fill(410, 297, 420, 298) // Falzmarke rechts
	r, ok := contentBox(g, px)
	if !ok {
		t.Fatal("kein Inhalt gefunden")
	}
	if r.Y > 20 || r.Y+r.H < 202 || r.Y+r.H > 210 || r.X > 20 || r.X+r.W < 400 {
		t.Errorf("Ausschnitt %+v passt nicht zum Label (20..400 × 20..202)", r)
	}
}

func TestPlacementRotatesLandscape(t *testing.T) {
	rot, s := placement(1567, 715, profCrop, testLayout)
	if !rot {
		t.Error("Querformat-Label muss gedreht werden")
	}
	if s < 0.72 || s > 0.74 {
		t.Errorf("Maßstab %.3f, erwartet ≈0,73 (wie am Drucker getestet)", s)
	}
	rot, s = placement(800, 1200, profFit, testLayout)
	if rot || s > 0.97 || s < 0.9 {
		t.Errorf("4×6-Seite: rot=%v s=%.2f", rot, s)
	}
}

func TestA4UndoCapsDialogEnlargement(t *testing.T) {
	u := a4Undo(testLayout) // 100×150: A4 wurde mit 0,476 verkleinert
	if u < 2.1 || u > 2.2 {
		t.Errorf("a4Undo = %.2f, erwartet ≈2,16", u)
	}
	// kleiner Inhalt (Frankierung 47×26 mm auf der Dialogseite) wird nicht beliebig groß
	_, s := placement(47*8, 26*8, profCropFit, testLayout)
	if s > u+0.001 {
		t.Errorf("Vergrößerung %.2f über der Grenze %.2f", s, u)
	}
}

// Ein kleines PDF-Label (Einschreiben 96×54 mm) wird bis 130 % vergrößert, nicht mehr.
func TestAutoEnlargesUpTo130(t *testing.T) {
	_, s := placement(96*8, 54*8, profCrop, testLayout)
	if s < 1.299 || s > 1.3001 {
		t.Errorf("Maßstab %.3f, erwartet 1,3", s)
	}
	_, s = placement(30*8, 20*8, profCrop, testLayout) // ganz klein: trotzdem nur 130 %
	if s > 1.3001 {
		t.Errorf("Maßstab %.3f über 130 %%", s)
	}
	_, s = placement(1567, 630, profCrop, testLayout) // GLS: bleibt verkleinert
	if s > 0.75 {
		t.Errorf("GLS-Maßstab %.3f", s)
	}
}

func TestLabelLike(t *testing.T) {
	if !labelLike(283.5, 425.2, testLayout) || !labelLike(288, 432, testLayout) || !labelLike(425, 283, testLayout) {
		t.Error("100×150 mm / 4×6 Zoll nicht als Etikettenformat erkannt")
	}
	if labelLike(595, 842, testLayout) {
		t.Error("A4 als Etikett erkannt")
	}
}

func TestRenderImageAndCompose(t *testing.T) {
	// Querformat-Bild 600×300 mit Rahmen → gedreht und eingepasst
	g := whiteGray(600, 300)
	for x := 0; x < 600; x++ {
		g.Pix[x] = 0
		g.Pix[299*g.Stride+x] = 0
	}
	var b bytes.Buffer
	png.Encode(&b, g)
	pages, err := RenderDocument(b.Bytes(), profFit, testLayout)
	if err != nil {
		t.Fatal(err)
	}
	m := pages[0].Mono
	if m.W != 800 || m.H != 1200 {
		t.Fatalf("Seite %d×%d", m.W, m.H)
	}
	if !strings.Contains(strings.Join(pages[0].Notes, ","), "rotated") {
		t.Errorf("nicht gedreht: %v", pages[0].Notes)
	}
	if m.CountBlack() == 0 {
		t.Error("leeres Etikett")
	}
}

// Ein Foto in einem PDF (Handy-Druckdialog) muss gerastert werden, nicht hart geschnitten.
func TestPDFPhotoIsDithered(t *testing.T) {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skip("pdftoppm nicht installiert")
	}
	// Grauverlauf aus vielen Streifen als Vektorgrafik (wirkt wie ein Foto)
	var c strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&c, "%.3f g %.2f 20 2.84 385 re f\n", float64(i)/100, 20+float64(i)*2.4)
	}
	pages, err := RenderDocument(buildPDF(283.46, 425.2, c.String()), profDialog, testLayout)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(pages[0].Notes, ","), "dithered") {
		t.Errorf("Foto im PDF nicht gerastert: %v", pages[0].Notes)
	}
	// Ein Verlauf gerastert: ungefähr zwischen 20 % und 80 % schwarz, nicht alles oder nichts
	m := pages[0].Mono
	frac := float64(m.CountBlack()) / float64(m.W*m.H)
	if frac < 0.15 || frac > 0.6 {
		t.Errorf("Schwärzung %.2f unplausibel", frac)
	}
}

// Ein kleines Bild ohne Größenangabe (wie das 388×498-GIF vom Handy) wird aufs Etikett
// vergrößert, nicht in 1:1-Bildpunkten klein gedruckt.
func TestSmallImageIsEnlarged(t *testing.T) {
	g := whiteGray(388, 498)
	for i := range g.Pix {
		g.Pix[i] = uint8(i % 251) // fotoartig
	}
	var b bytes.Buffer
	png.Encode(&b, g)
	pages, err := RenderDocument(b.Bytes(), profAuto, testLayout)
	if err != nil {
		t.Fatal(err)
	}
	m := pages[0].Mono
	x0, y0, x1, y1 := m.W, m.H, 0, 0
	for y := 0; y < m.H; y++ {
		for x := 0; x < m.W; x++ {
			if m.Get(x, y) {
				x0, y0, x1, y1 = min(x0, x), min(y0, y), max(x1, x), max(y1, y)
			}
		}
	}
	if w := x1 - x0; w < 700 {
		t.Errorf("Bild nur %d Punkte breit (%v) – soll aufs Etikett eingepasst werden", w, pages[0].Notes)
	}
}

// raster mode: „Schwarz-weiß“ schneidet auch Fotos hart, „Graustufen“ rastert auch Grafik.
func TestRasterModes(t *testing.T) {
	photo := whiteGray(400, 600)
	for i := range photo.Pix {
		photo.Pix[i] = uint8(60 + i%120) // viele Mitteltöne
	}
	graphic := whiteGray(400, 600)
	for i := 0; i < 400*200; i++ {
		graphic.Pix[i] = 0
	}
	if !wantDither(rasterAuto, photo) || wantDither(rasterAuto, graphic) {
		t.Error("Automatisch: Foto rastern, Grafik hart")
	}
	if wantDither(rasterThreshold, photo) || !wantDither(rasterDither, graphic) {
		t.Error("feste Modi werden nicht beachtet")
	}
	var b bytes.Buffer
	png.Encode(&b, photo)
	lay := testLayout
	lay.Raster = rasterThreshold
	pages, err := RenderDocument(b.Bytes(), profFit, lay)
	if err != nil || strings.Contains(strings.Join(pages[0].Notes, ","), "dithered") {
		t.Errorf("Schwarz-weiß hat trotzdem gerastert: %v %v", err, pages[0].Notes)
	}
}

func TestRenderRejectsUnknown(t *testing.T) {
	if _, err := RenderDocument([]byte("hallo"), profAuto, testLayout); err == nil {
		t.Error("Text ohne Format akzeptiert")
	}
}

// ---------------------------------------------------------------- PDF (braucht pdftoppm)

// buildPDF erzeugt ein minimales PDF mit einer Seite und dem gegebenen Zeicheninhalt.
func buildPDF(w, h float64, content string) []byte {
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %g %g] /Contents 4 0 R /Resources << >> >>", w, h),
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	var offs []int
	for i, o := range objs {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

// Ein A4-Versandschein wie bei GLS: Label quer oben, Datamatrix mit 0,457-mm-Modulen.
func TestRenderA4ShippingLabelPDF(t *testing.T) {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skip("pdftoppm nicht installiert")
	}
	const pt = 72 / 25.4 // Punkte pro mm
	var c strings.Builder
	rectMM := func(x, y, w, h float64) { // y von oben gemessen
		fmt.Fprintf(&c, "%.3f %.3f %.3f %.3f re f\n", x*pt, (297-y-h)*pt, w*pt, h*pt)
	}
	// Rahmen 198×80 mm
	rectMM(6, 10, 198, 0.4)
	rectMM(6, 90, 198, 0.4)
	rectMM(6, 10, 0.4, 80.4)
	rectMM(203.6, 10, 0.4, 80.4)
	rectMM(20, 20, 60, 12) // Block wie „K70 3 DE 100“
	// Datamatrix 44×44 mit 0,457 mm/Modul
	text := "ADE 750DE 1002764999875276a45etiaZOKASKO6 Synthetisch 0001"
	bm, err := datamatrix.NewDataMatrixWriter().Encode(text, gozxing.BarcodeFormat_DATA_MATRIX, 0, 0,
		map[gozxing.EncodeHintType]interface{}{gozxing.EncodeHintType_MARGIN: 0})
	if err != nil {
		t.Fatal(err)
	}
	n := bm.GetWidth()
	for r := 0; r < n; r++ {
		for col := 0; col < n; col++ {
			if bm.Get(col, r) {
				rectMM(120+float64(col)*0.457, 40+float64(r)*0.457, 0.457, 0.457)
			}
		}
	}
	rectMM(0, 96, 210, 0.3)    // Schnittlinie
	rectMM(0, 148.5, 5, 0.3)   // Falzmarke
	rectMM(205, 148.5, 5, 0.3) // Falzmarke
	pdf := buildPDF(595.28, 841.89, c.String())

	pages, err := RenderDocument(pdf, profAuto, testLayout)
	if err != nil {
		t.Fatal(err)
	}
	notes := strings.Join(pages[0].Notes, " | ")
	t.Log(notes)
	for _, want := range []string{"cropped", "redrawn", "rotated"} {
		if !strings.Contains(notes, want) {
			t.Errorf("erwartet %q in %q", want, notes)
		}
	}
	// Der Code muss im fertigen Etikett lesbar sein (Suche über das ganze Etikett in Kacheln).
	if !findText(pages[0].Mono, text) {
		t.Error("Datamatrix im fertigen Etikett nicht lesbar")
	}
}

// findText sucht wie das Add-on selbst: Kandidaten finden, eng ausschneiden, decodieren.
// gozxing liest gedrehte Datamatrix-Codes nicht (Prüfsummenfehler, Handy-Scanner und
// zxing-cpp schon), deshalb werden alle vier Lagen probiert.
func findText(m *Mono, text string) bool {
	for rot := 0; rot < 4; rot++ {
		img := m.Image()
		for _, c := range findCandidates(m) {
			sub := grayCrop(img, c.x0-12, c.y0-12, c.x1+13, c.y1+13)
			if sub == nil {
				continue
			}
			if r, _, err := decodeGray(resizeNearest(sub, 2), codeKinds[0].reader); err == nil && r.GetText() == text {
				return true
			}
		}
		m = m.RotateCW()
	}
	return false
}
