package main

// Optional personal logo, uploaded on the web page and kept in /data (never in the repository).

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"sync"

	xdraw "golang.org/x/image/draw"
)

type logoStore struct {
	path string
	mu   sync.Mutex
	img  *image.Gray
}

func openLogo(path string) *logoStore {
	l := &logoStore{path: path}
	if b, err := os.ReadFile(path); err == nil {
		l.img, _ = prepareLogo(b)
	}
	return l
}

func (l *logoStore) get() *image.Gray {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.img
}

// prepareLogo flattens the picture onto white and crops it to its dark pixels.
func prepareLogo(b []byte) (*image.Gray, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width > 4000 || cfg.Height > 4000 {
		return nil, errors.New("use a PNG or JPEG no larger than 4000 × 4000 pixels")
	}
	src, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	sb := src.Bounds()
	g := image.NewGray(image.Rect(0, 0, sb.Dx(), sb.Dy()))
	draw.Draw(g, g.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(g, g.Bounds(), src, sb.Min, draw.Over)
	ink := image.Rectangle{}
	for y := 0; y < sb.Dy(); y++ {
		for x := 0; x < sb.Dx(); x++ {
			if g.GrayAt(x, y).Y < 128 {
				ink = ink.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	if ink.Empty() {
		return nil, errors.New("the picture has no dark areas to print")
	}
	return g.SubImage(ink).(*image.Gray), nil
}

// drawRingedLogo draws the logo inside a circle of diameter dia with its top left corner at x0,y0.
func drawRingedLogo(dst *image.Gray, logo *image.Gray, x0, y0, dia int) {
	r := float64(dia) / 2
	cx, cy := float64(x0)+r, float64(y0)+r
	stroke := math.Max(2, float64(dia)/24)
	for y := y0; y < y0+dia; y++ {
		for x := x0; x < x0+dia; x++ {
			d := math.Hypot(float64(x)+0.5-cx, float64(y)+0.5-cy)
			if d <= r && d >= r-stroke {
				dst.SetGray(x, y, color.Gray{})
			}
		}
	}
	// scale so that the farthest dark pixel stays just inside the ring
	b := logo.Bounds()
	mx, my := float64(b.Min.X+b.Max.X)/2, float64(b.Min.Y+b.Max.Y)/2
	far := 1.0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if logo.GrayAt(x, y).Y < 128 {
				far = math.Max(far, math.Hypot(float64(x)+0.5-mx, float64(y)+0.5-my))
			}
		}
	}
	k := (r - stroke - float64(dia)/36) / far
	w, h := int(float64(b.Dx())*k), int(float64(b.Dy())*k)
	to := image.Rect(int(cx)-w/2, int(cy)-h/2, int(cx)-w/2+w, int(cy)-h/2+h)
	xdraw.CatmullRom.Scale(dst, to, logo, b, xdraw.Over, nil)
}

func (s *Server) handleLogo(w http.ResponseWriter, r *http.Request) {
	l := s.logo
	if l == nil {
		httpError(w, http.StatusNotFound, errors.New("logo storage not available"))
		return
	}
	if r.Method == http.MethodDelete {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.img = nil
		os.Remove(l.path)
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		httpError(w, http.StatusBadRequest, errors.New("choose a picture first"))
		return
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 5<<20))
	if err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	img, err := prepareLogo(b)
	if err != nil {
		httpError(w, http.StatusUnprocessableEntity, err)
		return
	}
	var out bytes.Buffer
	png.Encode(&out, img)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.WriteFile(l.path, out.Bytes(), 0o600); err != nil {
		httpError(w, http.StatusInternalServerError, err)
		return
	}
	l.img = img
	writeJSON(w, map[string]any{"ok": true})
}
