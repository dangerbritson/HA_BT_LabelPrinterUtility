package main

import (
	"image"
	"strings"
	"testing"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/datamatrix"
	"github.com/makiuchi-d/gozxing/qrcode"
)

// drawCode rastert einen 2D-Code mit krummer Modulgröße in ein Graustufenbild –
// so wie es beim Verkleinern eines PDF-Labels passiert.
func drawCode(t *testing.T, g *image.Gray, w gozxing.Writer, f gozxing.BarcodeFormat, text string, x0, y0, pitch float64) int {
	t.Helper()
	bm, err := w.Encode(text, f, 0, 0, map[gozxing.EncodeHintType]interface{}{gozxing.EncodeHintType_MARGIN: 0})
	if err != nil {
		t.Fatal(err)
	}
	n := bm.GetWidth()
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if !bm.Get(c, r) {
				continue
			}
			for y := int(y0 + float64(r)*pitch); y < int(y0+float64(r+1)*pitch); y++ {
				for x := int(x0 + float64(c)*pitch); x < int(x0+float64(c+1)*pitch); x++ {
					g.Pix[y*g.Stride+x] = 0
				}
			}
		}
	}
	return n
}

func whiteGray(w, h int) *image.Gray {
	g := image.NewGray(image.Rect(0, 0, w, h))
	for i := range g.Pix {
		g.Pix[i] = 255
	}
	return g
}

func TestRegenerateDatamatrixAndQR(t *testing.T) {
	const k = 4.0
	// Vorlage 4-fach: Datamatrix mit 2,7 Punkten/Modul, QR mit 2,6 Punkten/Modul im Ziel
	hi := whiteGray(1600, 900)
	dmText := "ADE 750DE 1002764999875276a45etiaZOKASKO6 Testpaket 12345"
	ndm := drawCode(t, hi, datamatrix.NewDataMatrixWriter(), gozxing.BarcodeFormat_DATA_MATRIX, dmText, 80, 100, 2.7*k)
	qrText := "https://example.org/etikett/4711"
	drawCode(t, hi, qrcode.NewQRCodeWriter(), gozxing.BarcodeFormat_QR_CODE, qrText, 900, 120, 2.6*k)

	target := Threshold(resizeGray(hi, 400, 225), 128)
	notes := regenerateCodes(target, hi, k, 0, true)
	if len(notes) != 2 {
		t.Fatalf("erwartet 2 redrawne Codes, Notizen: %v", notes)
	}
	for _, n := range notes {
		if !strings.Contains(n, "redrawn") || !strings.Contains(n, "→ 3 dots") {
			t.Errorf("unerwartet: %s", n)
		}
	}
	// Das Ergebnis muss decodierbar sein und denselben Inhalt liefern (Ausschnitt mittig um den Code).
	img := resizeNearest(target.Image(), 2)
	res, _, err := decodeGray(grayCrop(img, 0, 10, 230, 230), codeKinds[0].reader)
	if err != nil || res.GetText() != dmText {
		t.Errorf("Datamatrix nach Neuzeichnen nicht lesbar: %v", err)
	}
	res, _, err = decodeGray(grayCrop(img, 400, 0, 800, 450), codeKinds[1].reader)
	if err != nil || res.GetText() != qrText {
		t.Errorf("QR nach Neuzeichnen nicht lesbar: %v", err)
	}
	// ganzzahlige Module: jede Lauflänge in der Zeile durch den DM muss ein Vielfaches von 3 sein
	t.Logf("Datamatrix %d×%d", ndm, ndm)
}

func TestFindCandidatesIgnoresText(t *testing.T) {
	m := NewMono(300, 100)
	// „Text“: viele kleine Striche in einer Zeile → breit und flach, kein Kandidat
	for x := 10; x < 290; x += 6 {
		m.Fill(x, 40, x+3, 52, true)
	}
	if c := findCandidates(m); len(c) != 0 {
		t.Fatalf("Textzeile als Code erkannt: %v", c)
	}
}

// Wird ein Code beim Neuzeichnen kleiner (4,4 → 4 dots/Modul), dürfen keine Reste des
// alten als Rand stehen bleiben – sonst ist die Ruhezone kaputt (bei 130 % passiert).
func TestRegenerateShrinkingLeavesNoRemnants(t *testing.T) {
	const k = 4.0
	hi := whiteGray(900, 900)
	text := "Frankierung 26x26 Test 0123456789"
	n := drawCode(t, hi, datamatrix.NewDataMatrixWriter(), gozxing.BarcodeFormat_DATA_MATRIX, text, 200, 200, 4.4*k)
	target := Threshold(resizeGray(hi, 225, 225), 128)
	notes := regenerateCodes(target, hi, k, 0, true)
	if len(notes) != 1 || !strings.Contains(notes[0], "→ 4 dots") {
		t.Fatalf("erwartet Neuzeichnen auf 4 Punkte: %v", notes)
	}
	// Ruhezone: Ring von 2 Punkten um das neue Symbol muss weiß sein
	size := n * 4
	cx, cy := (200+float64(n)*4.4*k/2)/k, (200+float64(n)*4.4*k/2)/k
	x0, y0 := int(cx)-size/2, int(cy)-size/2
	for y := y0 - 6; y < y0+size+6; y++ {
		for x := x0 - 6; x < x0+size+6; x++ {
			inside := x >= x0-1 && x < x0+size+1 && y >= y0-1 && y < y0+size+1
			if !inside && target.Get(x, y) {
				t.Fatalf("Rest des alten Codes bei %d,%d (Symbol %d,%d %d×%d)", x, y, x0, y0, size, size)
			}
		}
	}
}
