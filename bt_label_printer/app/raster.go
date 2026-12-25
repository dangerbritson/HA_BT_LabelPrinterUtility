package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
)

// Rasterformate aus dem Druckdialog: PWG Raster (Windows, Linux, Android) und
// Apple Raster/URF (iPhone, Mac). Beide komprimieren zeilenweise ähnlich wie PackBits.
// Ergebnis ist je Seite ein Graustufenbild plus Auflösung.

type rasterPage struct {
	Gray *image.Gray
	DPI  int
}

func isPWGRaster(b []byte) bool { return bytes.HasPrefix(b, []byte("RaS2")) }
func isURF(b []byte) bool       { return bytes.HasPrefix(b, []byte("UNIRAST\x00")) }

const maxRasterPixels = 60e6 // Schutz gegen unsinnige Kopfdaten

// decodePWG liest alle Seiten eines PWG-Raster-Dokuments.
func decodePWG(data []byte) ([]rasterPage, error) {
	r := bufio.NewReader(bytes.NewReader(data))
	var sync [4]byte
	if _, err := io.ReadFull(r, sync[:]); err != nil || string(sync[:]) != "RaS2" {
		return nil, errors.New("PWG: not RaS2")
	}
	var pages []rasterPage
	hdr := make([]byte, 1796)
	for len(pages) < maxPages {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if err == io.EOF && len(pages) > 0 {
				return pages, nil
			}
			return pages, fmt.Errorf("PWG page header: %w", err)
		}
		u := func(off int) int { return int(binary.BigEndian.Uint32(hdr[off:])) }
		dpi := u(276)
		w, h := u(372), u(376)
		bpc, bpp, bpl, cs := u(384), u(388), u(392), u(400)
		if w <= 0 || h <= 0 || w*h > maxRasterPixels || bpl <= 0 {
			return nil, fmt.Errorf("PWG: impossible page %d×%d", w, h)
		}
		if !(bpp == 1 || bpp == 8 || bpp == 24) || (bpp == 1 && bpc != 1) {
			return nil, fmt.Errorf("PWG: %d bits per pixel not supported", bpp)
		}
		unit := max(bpp/8, 1)
		// Weiß: bei „black“ (3) und 1 Bit ist 0 weiß, bei sGray/sRGB ist 0xff weiß
		white := byte(0xff)
		if cs == 3 || bpp == 1 {
			white = 0x00
		}
		raw, err := unpackLines(r, bpl, h, unit, white, false)
		if err != nil {
			return nil, fmt.Errorf("PWG page %d: %w", len(pages)+1, err)
		}
		pages = append(pages, rasterPage{toGrayRaster(raw, w, h, bpl, bpp, cs == 3 || bpp == 1), dpi})
		if _, err := r.Peek(1); err == io.EOF {
			return pages, nil
		}
	}
	return pages, nil
}

// decodeURF liest Apple Raster (UNIRAST).
func decodeURF(data []byte) ([]rasterPage, error) {
	r := bufio.NewReader(bytes.NewReader(data))
	head := make([]byte, 12)
	if _, err := io.ReadFull(r, head); err != nil || string(head[:8]) != "UNIRAST\x00" {
		return nil, errors.New("URF: not UNIRAST")
	}
	n := int(binary.BigEndian.Uint32(head[8:]))
	if n <= 0 || n > maxPages {
		n = maxPages
	}
	var pages []rasterPage
	ph := make([]byte, 32)
	for len(pages) < n {
		if _, err := io.ReadFull(r, ph); err != nil {
			if len(pages) > 0 {
				return pages, nil
			}
			return nil, fmt.Errorf("URF page header: %w", err)
		}
		bpp := int(ph[0])
		w := int(binary.BigEndian.Uint32(ph[12:]))
		h := int(binary.BigEndian.Uint32(ph[16:]))
		dpi := int(binary.BigEndian.Uint32(ph[20:]))
		if w <= 0 || h <= 0 || w*h > maxRasterPixels {
			return nil, fmt.Errorf("URF: impossible page %d×%d", w, h)
		}
		if bpp != 8 && bpp != 24 && bpp != 32 {
			return nil, fmt.Errorf("URF: %d bits per pixel not supported", bpp)
		}
		unit := bpp / 8
		raw, err := unpackLines(r, w*unit, h, unit, 0xff, true)
		if err != nil {
			return nil, fmt.Errorf("URF page %d: %w", len(pages)+1, err)
		}
		pages = append(pages, rasterPage{toGrayRaster(raw, w, h, w*unit, bpp, false), dpi})
	}
	return pages, nil
}

// unpackLines entpackt h Zeilen à bpl Bytes. Jede Zeile beginnt mit einem
// Wiederholungszähler (Zeile n+1-mal), dann Läufe: c < 0x80 → nächstes Pixel c+1-mal,
// c > 0x80 → 257−c Pixel wörtlich. Bei URF füllt 0x80 den Rest der Zeile mit Weiß.
func unpackLines(r *bufio.Reader, bpl, h, unit int, white byte, urf bool) ([]byte, error) {
	out := make([]byte, bpl*h)
	line := make([]byte, bpl)
	px := make([]byte, unit)
	for y := 0; y < h; {
		rep, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		x := 0
		for x < bpl {
			c, err := r.ReadByte()
			if err != nil {
				return nil, err
			}
			switch {
			case c == 0x80 && urf:
				for ; x < bpl; x++ {
					line[x] = white
				}
			case c < 0x80:
				if _, err := io.ReadFull(r, px); err != nil {
					return nil, err
				}
				for i := 0; i <= int(c) && x < bpl; i++ {
					x += copy(line[x:], px)
				}
			default:
				n := (257 - int(c)) * unit
				if x+n > bpl {
					n = bpl - x
				}
				if _, err := io.ReadFull(r, line[x:x+n]); err != nil {
					return nil, err
				}
				x += n
			}
		}
		for i := 0; i <= int(rep) && y < h; i++ {
			copy(out[y*bpl:], line)
			y++
		}
	}
	return out, nil
}

// toGrayRaster wandelt Rasterzeilen in Graustufen (0 = schwarz).
func toGrayRaster(raw []byte, w, h, bpl, bpp int, inkIsOne bool) *image.Gray {
	g := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		row := raw[y*bpl:]
		for x := 0; x < w; x++ {
			var v byte
			switch bpp {
			case 1:
				if row[x/8]&(0x80>>(x%8)) != 0 {
					v = 0
				} else {
					v = 255
				}
			case 8:
				v = row[x]
				if inkIsOne {
					v = 255 - v
				}
			default: // 24/32 Bit RGB
				p := row[x*(bpp/8):]
				v = byte((299*int(p[0]) + 587*int(p[1]) + 114*int(p[2])) / 1000)
			}
			g.Pix[y*g.Stride+x] = v
		}
	}
	return g
}

// bufioReader ist eine kleine Hilfe für Tests und Aufrufer mit Byte-Slices.
func bufioReader(b []byte) *bufio.Reader { return bufio.NewReader(bytes.NewReader(b)) }
