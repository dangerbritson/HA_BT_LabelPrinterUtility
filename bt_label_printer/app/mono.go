package main

import (
	"image"
	"image/color"
)

// Mono ist ein 1-Bit-Bild, zeilenweise gepackt, höchstwertiges Bit links.
// Bit gesetzt = schwarzer Punkt. Das entspricht genau dem, was der Drucker
// im komprimierten BITMAP-Modus 3 erwartet.
type Mono struct {
	W, H, Stride int
	Bits         []byte
}

func NewMono(w, h int) *Mono {
	s := (w + 7) / 8
	return &Mono{W: w, H: h, Stride: s, Bits: make([]byte, s*h)}
}

func (m *Mono) Get(x, y int) bool {
	if x < 0 || y < 0 || x >= m.W || y >= m.H {
		return false
	}
	return m.Bits[y*m.Stride+x/8]&(0x80>>(x%8)) != 0
}

func (m *Mono) Set(x, y int, black bool) {
	if x < 0 || y < 0 || x >= m.W || y >= m.H {
		return
	}
	i, b := y*m.Stride+x/8, byte(0x80>>(x%8))
	if black {
		m.Bits[i] |= b
	} else {
		m.Bits[i] &^= b
	}
}

// Fill setzt ein Rechteck (x0,y0 inklusive, x1,y1 exklusive).
func (m *Mono) Fill(x0, y0, x1, y1 int, black bool) {
	for y := max(y0, 0); y < min(y1, m.H); y++ {
		for x := max(x0, 0); x < min(x1, m.W); x++ {
			m.Set(x, y, black)
		}
	}
}

func (m *Mono) Clone() *Mono {
	c := *m
	c.Bits = append([]byte(nil), m.Bits...)
	return &c
}

// Blit kopiert src an Position (dx,dy); Teile außerhalb werden abgeschnitten.
func (m *Mono) Blit(src *Mono, dx, dy int) {
	for y := 0; y < src.H; y++ {
		for x := 0; x < src.W; x++ {
			if src.Get(x, y) {
				m.Set(x+dx, y+dy, true)
			}
		}
	}
}

// RotateCW dreht um 90° im Uhrzeigersinn (Lesrichtung danach von oben nach unten).
func (m *Mono) RotateCW() *Mono {
	r := NewMono(m.H, m.W)
	for y := 0; y < m.H; y++ {
		for x := 0; x < m.W; x++ {
			if m.Get(x, y) {
				r.Set(m.H-1-y, x, true)
			}
		}
	}
	return r
}

// CountBlack zählt schwarze Punkte (für Tests und die Leer-Prüfung).
func (m *Mono) CountBlack() int {
	n := 0
	for _, b := range m.Bits {
		for ; b != 0; b &= b - 1 {
			n++
		}
	}
	return n
}

// Image liefert ein Graustufenbild (schwarz/weiß) für Vorschau und Barcode-Prüfung.
func (m *Mono) Image() *image.Gray {
	g := image.NewGray(image.Rect(0, 0, m.W, m.H))
	for y := 0; y < m.H; y++ {
		for x := 0; x < m.W; x++ {
			if !m.Get(x, y) {
				g.Pix[y*g.Stride+x] = 255
			}
		}
	}
	return g
}

// Threshold macht aus Graustufen ein 1-Bit-Bild: dunkler als t wird schwarz.
func Threshold(g *image.Gray, t uint8) *Mono {
	b := g.Bounds()
	m := NewMono(b.Dx(), b.Dy())
	for y := 0; y < m.H; y++ {
		row := g.Pix[(y+b.Min.Y-g.Rect.Min.Y)*g.Stride+(b.Min.X-g.Rect.Min.X):]
		for x := 0; x < m.W; x++ {
			if row[x] < t {
				m.Set(x, y, true)
			}
		}
	}
	return m
}

// Dither rastert Fotos mit Floyd-Steinberg, damit Grautöne erhalten bleiben.
func Dither(g *image.Gray) *Mono {
	b := g.Bounds()
	w, h := b.Dx(), b.Dy()
	buf := make([]float32, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			buf[y*w+x] = float32(g.GrayAt(b.Min.X+x, b.Min.Y+y).Y)
		}
	}
	m := NewMono(w, h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			old := buf[y*w+x]
			nv := float32(255)
			if old < 128 {
				nv = 0
				m.Set(x, y, true)
			}
			e := old - nv
			if x+1 < w {
				buf[y*w+x+1] += e * 7 / 16
			}
			if y+1 < h {
				if x > 0 {
					buf[(y+1)*w+x-1] += e * 3 / 16
				}
				buf[(y+1)*w+x] += e * 5 / 16
				if x+1 < w {
					buf[(y+1)*w+x+1] += e * 1 / 16
				}
			}
		}
	}
	return m
}

// toGray wandelt ein beliebiges Bild in Graustufen um (transparent = weiß).
func toGray(src image.Image) *image.Gray {
	if g, ok := src.(*image.Gray); ok {
		return g
	}
	b := src.Bounds()
	g := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			r, gg, bb, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			// auf Weiß abmischen
			l := (299*r + 587*gg + 114*bb) / 1000
			l = (l*a + 0xffff*(0xffff-a)) / 0xffff
			g.SetGray(x, y, color.Gray{Y: uint8(l >> 8)})
		}
	}
	return g
}
