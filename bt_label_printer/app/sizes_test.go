package main

import "testing"

func TestLabelSizes(t *testing.T) {
	for _, s := range labelSizes {
		w, h := sizeMM(s.ID, 60, 40)
		cfg := LabelConfig{WidthMM: w, HeightMM: h, GapMM: 2}
		pw, ph := cfg.Dots()
		lay := Layout{W: pw, H: ph, Margin: dots(marginMM(3, h))}
		if _, err := TestLabel(lay, cfg, 0, 0); err != nil {
			t.Errorf("test label %s: %v", s.ID, err)
		}
		if _, err := RenderText("# Bin 1\nQR: https://inventory.home.example/l/K7D2QX", lay); err != nil && h > 20 {
			t.Errorf("bin label %s: %v", s.ID, err)
		}
	}
	if !isJadensName("KNAON-1234") || !isJadensName("Y41BT") || isJadensName("Y41BT_BLE") {
		t.Error("KNAON name detection")
	}
}
