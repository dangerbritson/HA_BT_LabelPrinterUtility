package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func keptHeader(secret, body string, at time.Time) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(mac.Sum(nil)))
}

func TestKeptWebhook(t *testing.T) {
	st := openStore(filepath.Join(t.TempDir(), "s.json"), Settings{Density: 6, Speed: 2, Size: "2x2"})
	q := newQueue(newSimPrinter(t.TempDir()), st, func() LabelConfig { return LabelConfig{WidthMM: 50.8, HeightMM: 50.8} })
	s := &Server{q: q, layout: func() Layout { return Layout{W: 406, H: 406} }, settings: st.settings, kept: &keptReceiver{secret: "test-only"}}
	body := `{"event":"label.print","name":"Bin 1","short_code":"K7D2QX","label_url":"https://kept.example.invalid/l/K7D2QX","copies":2}`
	send := func(sig string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/kept", strings.NewReader(body))
		r.Header.Set("Kept-Signature", sig)
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		return w
	}
	good := keptHeader("test-only", body, time.Now())
	for name, c := range map[string]struct {
		sig  string
		code int
	}{
		"none":  {"", 401},
		"wrong": {keptHeader("other", body, time.Now()), 401},
		"old":   {keptHeader("test-only", body, time.Now().Add(-time.Hour)), 401},
	} {
		if w := send(c.sig); w.Code != c.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := send(good); w.Code != 200 || len(q.pending) != 1 || q.pending[0].Copies != 2 {
		t.Fatalf("good request: %d %s", w.Code, w.Body)
	}
	if w := send(good); w.Code != 200 || len(q.pending) != 1 {
		t.Errorf("repeat printed twice: %d", len(q.pending))
	}
	s.kept.secret = ""
	if w := send(good); w.Code != 403 {
		t.Errorf("without secret: %d", w.Code)
	}
}

func TestBinLabelAllSizes(t *testing.T) {
	logo := image.NewGray(image.Rect(0, 0, 100, 90)) // solid black
	if p := os.Getenv("LOGO"); p != "" {
		b, _ := os.ReadFile(p)
		logo, _ = prepareLogo(b)
	}
	for _, s := range labelSizes {
		wm, hm := sizeMM(s.ID, 60, 40)
		w, h := LabelConfig{WidthMM: wm, HeightMM: hm}.Dots()
		for i, name := range []string{"Bin 1", "Cables, adapters and chargers from the garage shelf"} {
			p, err := RenderBinLabel(name, "K7D2QX", "https://inventory.home.example/l/K7D2QX", logo, Layout{W: w, H: h})
			if err != nil {
				t.Errorf("%s %q: %v", s.ID, name, err)
				continue
			}
			if dir := os.Getenv("LABELS"); dir != "" {
				f, _ := os.Create(fmt.Sprintf("%s/%s-%d.png", dir, s.ID, i))
				png.Encode(f, p.Mono.Image())
				f.Close()
			}
		}
	}
}
