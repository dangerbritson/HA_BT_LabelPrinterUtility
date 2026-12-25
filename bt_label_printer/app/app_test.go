package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"image/png"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestParseMarkup(t *testing.T) {
	items := parseMarkup("# Kiste 12\nSchrauben M4\n---\nqr: https://x.y\nBC: K-012\n\n")
	kinds := ""
	for _, it := range items {
		kinds += it.kind + " "
	}
	if kinds != "h p hr qr bc " {
		t.Errorf("Markup falsch erkannt: %q", kinds)
	}
	if items[3].text != "https://x.y" {
		t.Errorf("QR-Inhalt %q", items[3].text)
	}
}

func TestRenderTextFitsAndHasUmlauts(t *testing.T) {
	p, err := RenderText("# Größe & Übersicht\nÄpfel, Öl, Straße – sehr langer Text, der umbrochen werden muss, weil er nicht in eine Zeile passt.\nQR: https://homeassistant.lan:8123\nBC: KISTE-012", testLayout)
	if err != nil {
		t.Fatal(err)
	}
	if p.Mono.W != 800 || p.Mono.H != 1200 || p.Mono.CountBlack() < 1000 {
		t.Errorf("Text-Etikett unplausibel: %d×%d, %d schwarz", p.Mono.W, p.Mono.H, p.Mono.CountBlack())
	}
	// sehr viel Text wird verkleinert statt abgeschnitten
	long := strings.Repeat("Zeile mit Inhalt\n", 40)
	if _, err := RenderText(long, testLayout); err != nil {
		t.Errorf("langer Text: %v", err)
	}
	if _, err := RenderText(strings.Repeat("x\n", 2000), testLayout); err == nil {
		t.Error("viel zu langer Text hätte abgelehnt werden müssen")
	}
}

func TestTestLabelFrame(t *testing.T) {
	p, err := TestLabel(testLayout, LabelConfig{WidthMM: 100, HeightMM: 150, GapMM: 2, Density: 6, Speed: 3}, -1, 1)
	if err != nil {
		t.Fatal(err)
	}
	// Rahmen 2 mm vom Rand, mit Versatz −8/+8 Punkte
	if !p.Mono.Get(16-8, 600) || !p.Mono.Get(400, 16+8) || p.Mono.Get(4, 600) {
		t.Error("Kalibrierrahmen sitzt falsch")
	}
}

func TestStoreOptionChangeWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := openStore(path, Settings{Density: 6, Speed: 3, Profile: profAuto})
	s.update(func(p *persisted) { p.Settings.Density = 4; p.LabelsPrinted = 7 }) // in HA geändert
	s = openStore(path, Settings{Density: 6, Speed: 3, Profile: profAuto})       // Neustart, Option gleich
	if s.settings().Density != 4 || s.labels() != 7 {
		t.Errorf("HA-Einstellung/Zähler nicht behalten: %+v", s.st)
	}
	s = openStore(path, Settings{Density: 8, Speed: 3, Profile: profAuto}) // Option geändert
	if s.settings().Density != 8 {
		t.Errorf("geänderte Option muss gewinnen, Dichte %d", s.settings().Density)
	}
}

func newTestServer(t *testing.T) (*Server, *Queue, string) {
	dir := t.TempDir()
	st := openStore(filepath.Join(dir, "state.json"), Settings{Density: 6, Speed: 3, Profile: profAuto})
	cfg := func() LabelConfig { return LabelConfig{WidthMM: 100, HeightMM: 150, GapMM: 2, Density: 6, Speed: 3} }
	q := newQueue(newSimPrinter(filepath.Join(dir, "sim")), st, cfg)
	go q.Run(0)
	srv := &Server{q: q, layout: func() Layout { return testLayout }, settings: st.settings,
		buttons: func(string) error { return nil }, info: func() map[string]any { return map[string]any{} }}
	return srv, q, filepath.Join(dir, "sim")
}

func TestRESTPrintTextAndStatus(t *testing.T) {
	srv, q, simDir := newTestServer(t)
	h := srv.routes()

	body, _ := json.Marshal(map[string]any{"text": "# Hallo\nWelt", "copies": 2})
	req := httptest.NewRequest("POST", "/api/print", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("Druck per JSON: %d %s", rec.Code, rec.Body)
	}
	waitFor(t, func() bool { return q.store.labels() >= 2 })
	if files, _ := filepath.Glob(filepath.Join(simDir, "*.png")); len(files) == 0 {
		t.Error("Simulator hat kein Etikett geschrieben")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/status", nil))
	var st struct {
		Printer QueueState `json:"printer"`
	}
	json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Printer.Labels < 2 || len(st.Printer.Jobs) == 0 || st.Printer.Jobs[0].State != jsDone {
		t.Errorf("Status unplausibel: %+v", st.Printer)
	}
}

func TestRESTPreviewMultipartPNG(t *testing.T) {
	srv, _, _ := newTestServer(t)
	g := whiteGray(400, 600)
	for i := 0; i < 400*100; i++ {
		g.Pix[i] = 0
	}
	var img bytes.Buffer
	png.Encode(&img, g)
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	fw, _ := w.CreateFormFile("file", "bild.png")
	fw.Write(img.Bytes())
	w.WriteField("profile", "fit")
	w.Close()
	req := httptest.NewRequest("POST", "/api/preview", &b)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("Vorschau: %d %s", rec.Code, rec.Body)
	}
	var res struct {
		Pages  int      `json:"pages"`
		Images []string `json:"images"`
	}
	json.Unmarshal(rec.Body.Bytes(), &res)
	if res.Pages != 1 || len(res.Images) != 1 || !strings.HasPrefix(res.Images[0], "data:image/png;base64,") {
		t.Errorf("Vorschau unplausibel: %d Seiten", res.Pages)
	}
	// raster mode per Parameter
	req = httptest.NewRequest("POST", "/api/preview?raster=quatsch", strings.NewReader("x"))
	req.Header.Set("Content-Type", "application/pdf")
	rec = httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "raster mode") {
		t.Errorf("unbekannter raster mode: %d %s", rec.Code, rec.Body)
	}
	// unbekanntes Profil
	req = httptest.NewRequest("POST", "/api/print?profile=quatsch", strings.NewReader("x"))
	req.Header.Set("Content-Type", "application/pdf")
	rec = httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unbekanntes Profil: %d", rec.Code)
	}
}

// Während eines Auftrags muss der Status „druckt“ sein, danach wieder „bereit“.
func TestStatusPrintingDuringJob(t *testing.T) {
	_, q, _ := newTestServer(t)
	var seen []string
	var mu sync.Mutex
	q.onEvent = func() {
		mu.Lock()
		seen = append(seen, q.State().Status)
		mu.Unlock()
	}
	q.Submit(&Job{Name: "x", pages: []*Mono{NewMono(800, 1200)}})
	waitFor(t, func() bool { return q.store.labels() >= 1 && q.State().Status == stReady })
	mu.Lock()
	defer mu.Unlock()
	printing := false
	for _, s := range seen {
		printing = printing || s == stPrinting
	}
	if !printing {
		t.Errorf("Status „druckt“ nie gemeldet: %v", seen)
	}
}

func TestRetrySkipsPrinterOff(t *testing.T) {
	calls := 0
	err := retry(func() error { calls++; return errPrinterOff })
	if !errors.Is(err, errPrinterOff) || calls != 1 {
		t.Errorf("ausgeschalteter Drucker: %d Versuche, Fehler %v", calls, err)
	}
	if !offErrno(unix.EHOSTDOWN) || offErrno(unix.ECONNREFUSED) || offErrno(unix.ETIMEDOUT) {
		t.Error("offErrno falsch: nur „host is down“/„unreachable“ heißt aus")
	}
	calls = 0
	retry(func() error { calls++; return errNoConnect })
	if calls != 1 || !unreachable(errNoConnect) {
		t.Error("keine Verbindung: kein zweiter Versuch innerhalb desselben Auftrags")
	}
}

func TestLoadOptionsDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.json")
	os.WriteFile(p, []byte(`{"mac":"12:34:56:78:9A:BC","density":5,"raw9100":false}`), 0o644)
	o := loadOptions(p)
	if o.Density != 5 || o.Speed != 2 || *o.Raw9100 || !*o.RedrawCodes || o.Channel != 0 || o.OffsetXmm != 0 || o.OffsetYmm != 0 || o.Compression != "none" || !*o.KeepConnected {
		t.Errorf("Optionen: %+v", o)
	}
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("Zeitüberschreitung")
}

// connectTimeout trägt RFCOMM und SDP – hier mit TCP auf dem eigenen Rechner geprüft.
func TestConnectTimeout(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	fd, _ := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	defer unix.Close(fd)
	if err := connectTimeout(fd, &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}, 2*time.Second); err != nil {
		t.Fatalf("Verbindung: %v", err)
	}
	if fl, _ := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); fl&unix.O_NONBLOCK != 0 {
		t.Error("Socket muss danach wieder blockierend sein")
	}
	ln.Close()
	fd2, _ := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	defer unix.Close(fd2)
	if err := connectTimeout(fd2, &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}, 2*time.Second); err == nil || errors.Is(err, errPrinterOff) {
		t.Errorf("abgelehnte Verbindung muss als echter Fehler kommen, nicht als „aus“: %v", err)
	}
}

// Das Textfeld der Oberfläche ist leer und zeigt das Beispiel nur als Platzhalter.
func TestTextFieldEmptyWithPlaceholder(t *testing.T) {
	b, _ := webFS.ReadFile("web/index.html")
	html := string(b)
	i := strings.Index(html, `<textarea id="text"`)
	if i < 0 {
		t.Fatal("Textfeld fehlt")
	}
	tag := html[i:]
	tag = tag[:strings.Index(tag, "</textarea>")]
	if !strings.Contains(tag, "placeholder=") || !strings.HasSuffix(tag, ">") {
		t.Errorf("Textfeld vorausgefüllt oder ohne Platzhalter: %q", tag)
	}
}
