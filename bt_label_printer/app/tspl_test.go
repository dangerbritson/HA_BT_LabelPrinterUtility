package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestBuildJobRoundTrip(t *testing.T) {
	cfg := LabelConfig{WidthMM: 100, HeightMM: 150, GapMM: 2, Density: 6, Speed: 3}
	w, h := cfg.Dots()
	if w != 800 || h != 1200 {
		t.Fatalf("Etikett %d×%d statt 800×1200", w, h)
	}
	m := NewMono(w, h)
	m.Fill(0, 0, w/2, 100, true) // linke Hälfte oben schwarz
	job := BuildJob(cfg, m, 2)
	for _, want := range []string{"SIZE 100 mm,150 mm\r\n", "GAP 2 mm,0 mm\r\n", "DIRECTION 0\r\n", "DENSITY 6\r\n", "SPEED 3\r\n", "CLS\r\n", "BITMAP 0,0,100,1200,3,", "PRINT 1,2\r\n"} {
		if !bytes.Contains(job, []byte(want)) {
			t.Errorf("Auftrag enthält nicht %q", want)
		}
	}
	// komprimiert deutlich kleiner als roh
	if len(job) > 5000 {
		t.Errorf("Auftrag %d Bytes – Kompression greift nicht", len(job))
	}
	back, err := decodeJobBitmap(job)
	if err != nil {
		t.Fatal(err)
	}
	// Modus 3: Bit 1 = schwarz (am Drucker geprüft) – links oben schwarz, rechts weiß
	if !back.Get(10, 10) || back.Get(w-10, 10) || back.Get(10, 500) {
		t.Error("Bit-Bedeutung oder Inhalt falsch")
	}
	if !bytes.Equal(back.Bits, m.Bits) {
		t.Error("Bitmap nach Entpacken verändert")
	}
}

func TestBitmapPayloadEnd(t *testing.T) {
	m := NewMono(16, 4)
	m.Fill(0, 0, 8, 4, true)
	job := BuildJob(LabelConfig{WidthMM: 2, HeightMM: 1, GapMM: 2, Density: 6, Speed: 3}, m, 1)
	end := bitmapPayloadEnd(job)
	if !strings.HasPrefix(string(job[end:]), "\r\nPRINT") {
		t.Errorf("Ende der BITMAP-Daten falsch: %q", job[end:])
	}
	raw := []byte("CLS\r\nBITMAP 0,0,2,3,0,123456\r\nPRINT 1\r\n")
	if e := bitmapPayloadEnd(raw); string(raw[e:e+2]) != "\r\n" {
		t.Errorf("Modus 0: Ende falsch bei %d", e)
	}
	if bitmapPayloadEnd([]byte("TEXT 1,1")) != 0 {
		t.Error("ohne BITMAP muss 0 kommen")
	}
}

func TestDecodeStatus(t *testing.T) {
	for b, want := range map[byte]string{0x00: stReady, 0x20: stPrinting, 0x01: stHeadOpen, 0x04: stPaperOut,
		0x24: stPaperOut, 0x02: stPaperJam, 0x10: stPaused, 0x80: stError} {
		if got := decodeStatus(b); got != want {
			t.Errorf("Status %#02x: %q statt %q", b, got, want)
		}
	}
}

func TestParseMAC(t *testing.T) {
	a, err := parseMAC("12:34:56:78:9A:BC")
	if err != nil || a != [6]byte{0xbc, 0x9a, 0x78, 0x56, 0x34, 0x12} {
		t.Errorf("MAC falsch umgedreht: %x %v", a, err)
	}
	if _, err := parseMAC("12:34:56"); err == nil {
		t.Error("kurze MAC akzeptiert")
	}
}

func TestMonoRotate(t *testing.T) {
	m := NewMono(3, 2)
	m.Set(0, 0, true) // links oben
	r := m.RotateCW()
	if r.W != 2 || r.H != 3 || !r.Get(1, 0) || r.CountBlack() != 1 {
		t.Error("Drehung im Uhrzeigersinn falsch")
	}
}
