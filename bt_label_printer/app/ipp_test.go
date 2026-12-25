package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/png"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIPPCodecRoundTrip(t *testing.T) {
	m := &ippMsg{Major: 2, Minor: 0, Code: opPrintJob, ReqID: 42, Groups: []ippGroup{
		{tagOperation, []ippAttr{
			iStr(tagCharset, "attributes-charset", "utf-8"),
			iKey("requested-attributes", "printer-name", "media-col-database"),
		}},
		{tagJob, []ippAttr{
			iInt("copies", 3),
			iCol("media-col", []ippAttr{iCol("media-size", []ippAttr{iInt("x-dimension", 10000), iInt("y-dimension", 15000)}), iKey("media-source", "main")}),
			iRes("printer-resolution", 203),
			iRange("copies-supported", 1, 100),
		}},
	}}
	enc := m.encode()
	back, err := decodeIPP(bytes.NewReader(append(enc, []byte("%PDF-Daten")...)))
	if err != nil {
		t.Fatal(err)
	}
	if back.Code != opPrintJob || back.ReqID != 42 || back.Major != 2 {
		t.Errorf("Kopf falsch: %+v", back)
	}
	if n, _ := back.num("copies"); n != 3 {
		t.Errorf("copies = %d", n)
	}
	if got := back.strs("requested-attributes"); len(got) != 2 || got[1] != "media-col-database" {
		t.Errorf("mehrere Werte falsch: %v", got)
	}
	a, _ := back.attr(tagJob, "media-col")
	col := a.Values[0].V.([]ippAttr)
	size := col[0].Values[0].V.([]ippAttr)
	if col[0].Name != "media-size" || size[1].Values[0].V.(int32) != 15000 || col[1].Values[0].V.(string) != "main" {
		t.Errorf("verschachtelte Collection falsch: %+v", col)
	}
	if !bytes.Equal(back.encode(), enc) {
		t.Error("erneutes Kodieren weicht ab")
	}
}

func TestSelectPages(t *testing.T) {
	pages := []*Page{{Notes: []string{"1"}}, {Notes: []string{"2"}}, {Notes: []string{"3"}}, {Notes: []string{"4"}}}
	got := selectPages(pages, []ippRange{{2, 3}})
	if len(got) != 2 || got[0].Notes[0] != "2" || got[1].Notes[0] != "3" {
		t.Errorf("Seitenbereich 2–3 falsch: %d Seiten", len(got))
	}
	if len(selectPages(pages, nil)) != 4 {
		t.Error("ohne Bereich müssen alle Seiten bleiben")
	}
}

func TestMediaName(t *testing.T) {
	if mediaName(100, 150) != "om_small-photo_100x150mm" || mediaName(101.6, 152.4) != "na_index-4x6_4x6in" || mediaName(50, 30) != "om_50x30mm_50x30mm" {
		t.Errorf("Mediennamen: %s / %s", mediaName(100, 150), mediaName(101.6, 152.4))
	}
}

func newIPPTest(t *testing.T) (*ippServer, *Queue, *httptest.Server) {
	dir := t.TempDir()
	st := openStore(filepath.Join(dir, "state.json"), Settings{Density: 6, Speed: 3, Profile: profAuto})
	cfg := func() LabelConfig { return LabelConfig{WidthMM: 100, HeightMM: 150, GapMM: 2, Density: 6, Speed: 3} }
	q := newQueue(newSimPrinter(filepath.Join(dir, "sim")), st, cfg)
	go q.Run(0)
	s := newIPPServer(q, func() Layout { return testLayout }, cfg, "JADENS Test", "12:34:56:78:9A:BC", "8099")
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, q, ts
}

func ippCall(t *testing.T, url string, req *ippMsg, doc []byte) *ippMsg {
	t.Helper()
	body := append(req.encode(), doc...)
	resp, err := http.Post(url+"/ipp/print", "application/ipp", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	m, err := decodeIPP(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func opReq(code uint16, attrs ...ippAttr) *ippMsg {
	op := append([]ippAttr{
		iStr(tagCharset, "attributes-charset", "utf-8"),
		iStr(tagLanguage, "attributes-natural-language", "en"),
		iStr(tagURI, "printer-uri", "ipp://localhost/ipp/print"),
	}, attrs...)
	return &ippMsg{Major: 2, Minor: 0, Code: code, ReqID: 7, Groups: []ippGroup{{tagOperation, op}}}
}

func TestIPPGetPrinterAttributes(t *testing.T) {
	_, _, ts := newIPPTest(t)
	resp := ippCall(t, ts.URL, opReq(opGetPrinterAttribs), nil)
	if resp.Code != stOK || resp.ReqID != 7 {
		t.Fatalf("Status 0x%04x", resp.Code)
	}
	for _, name := range []string{"printer-uri-supported", "document-format-supported", "media-col-database", "urf-supported", "pwg-raster-document-resolution-supported", "printer-uuid"} {
		if _, ok := resp.attr(tagPrinter, name); !ok {
			t.Errorf("Attribut %s fehlt", name)
		}
	}
	a, _ := resp.attr(tagPrinter, "media-default")
	if a.Values[0].V.(string) != "om_small-photo_100x150mm" {
		t.Errorf("media-default %v", a.Values[0].V)
	}
	// Filter auf einzelne Attribute
	resp = ippCall(t, ts.URL, opReq(opGetPrinterAttribs, iKey("requested-attributes", "printer-name")), nil)
	if len(resp.Groups) < 2 || len(resp.Groups[1].Attrs) != 1 {
		t.Errorf("Filter wirkt nicht: %d Gruppen", len(resp.Groups))
	}
	// unbekannte Operation
	if r := ippCall(t, ts.URL, opReq(0x0031), nil); r.Code != stOpNotSupported {
		t.Errorf("unbekannte Operation: 0x%04x", r.Code)
	}
}

func TestIPPPrintJobPNGAndCreateSend(t *testing.T) {
	s, q, ts := newIPPTest(t)
	g := whiteGray(812, 1218)
	for i := 0; i < 812*200; i++ {
		g.Pix[i] = 0
	}
	var img bytes.Buffer
	png.Encode(&img, g)

	resp := ippCall(t, ts.URL, opReq(opPrintJob, iStr(tagName, "job-name", "Foto"), iStr(tagMimeType, "document-format", "image/png")), img.Bytes())
	if resp.Code != stOK {
		t.Fatalf("Print-Job: 0x%04x", resp.Code)
	}
	if id, _ := resp.num("job-id"); id != 1 {
		// job-id steht in der Job-Gruppe
		if a, ok := resp.attr(tagJob, "job-id"); !ok || a.Values[0].V.(int32) != 1 {
			t.Errorf("job-id fehlt")
		}
	}
	// Create-Job + Send-Document (so drucken Macs und iPhones gern)
	cr := ippCall(t, ts.URL, opReq(opCreateJob, iStr(tagName, "job-name", "Zwei")), nil)
	a, _ := cr.attr(tagJob, "job-id")
	id := int(a.Values[0].V.(int32))
	sd := ippCall(t, ts.URL, opReq(opSendDocument, iInt("job-id", id), iBool("last-document", true), iStr(tagMimeType, "document-format", "application/octet-stream")), img.Bytes())
	if sd.Code != stOK {
		t.Fatalf("Send-Document: 0x%04x", sd.Code)
	}
	waitFor(t, func() bool { return q.store.labels() >= 2 })
	waitFor(t, func() bool { st, _ := s.jobState(s.job(id)); return st == 9 })
	jobs := ippCall(t, ts.URL, opReq(opGetJobs, iKey("which-jobs", "completed")), nil)
	if len(jobs.Groups) != 3 {
		t.Errorf("Get-Jobs: %d Gruppen statt 1+2", len(jobs.Groups))
	}
	// Müll als Dokument
	bad := ippCall(t, ts.URL, opReq(opPrintJob, iStr(tagMimeType, "document-format", "application/octet-stream")), []byte("kein Bild"))
	if bad.Code != stFormatUnsupported {
		t.Errorf("Müll: 0x%04x", bad.Code)
	}
}

func TestIPPCancelWaitingJob(t *testing.T) {
	s, q, ts := newIPPTest(t)
	// Warteschlange blockieren: erst einreihen, dann abbrechen, bevor Run sie sieht
	q.mu.Lock()
	j := s.newJob(opReq(opCreateJob))
	qj := &Job{Name: "x", pages: []*Mono{NewMono(8, 8)}}
	q.pending = append(q.pending, qj)
	qj.State = jsWaiting
	q.mu.Unlock()
	j.qjob = qj
	r := ippCall(t, ts.URL, opReq(opCancelJob, iInt("job-id", j.id)), nil)
	if r.Code != stOK {
		t.Fatalf("Cancel: 0x%04x", r.Code)
	}
	if st, _ := s.jobState(j); st != 7 {
		t.Errorf("Zustand %d statt 7", st)
	}
}

// ---------------------------------------------------------------- Raster

// packLine kodiert eine Zeile nur mit wörtlichen Blöcken (gültig für PWG und URF).
func packLine(line []byte, unit int) []byte {
	out := []byte{0} // Zeile einmal
	for i := 0; i < len(line); {
		n := min(128, (len(line)-i)/unit)
		out = append(out, byte(257-n))
		out = append(out, line[i:i+n*unit]...)
		i += n * unit
	}
	return out
}

func encodePWG(g *image.Gray, dpi int) []byte {
	w, h := g.Rect.Dx(), g.Rect.Dy()
	hdr := make([]byte, 1796)
	copy(hdr, "PwgRaster")
	put := func(off, v int) { binary.BigEndian.PutUint32(hdr[off:], uint32(v)) }
	put(276, dpi)
	put(280, dpi)
	put(372, w)
	put(376, h)
	put(384, 8)
	put(388, 8)
	put(392, w)
	put(400, 18) // sGray
	b := append([]byte("RaS2"), hdr...)
	for y := 0; y < h; y++ {
		b = append(b, packLine(g.Pix[y*g.Stride:y*g.Stride+w], 1)...)
	}
	return b
}

func encodeURF(g *image.Gray, dpi int) []byte {
	w, h := g.Rect.Dx(), g.Rect.Dy()
	b := append([]byte("UNIRAST\x00"), 0, 0, 0, 1)
	ph := make([]byte, 32)
	ph[0] = 8
	binary.BigEndian.PutUint32(ph[12:], uint32(w))
	binary.BigEndian.PutUint32(ph[16:], uint32(h))
	binary.BigEndian.PutUint32(ph[20:], uint32(dpi))
	b = append(b, ph...)
	for y := 0; y < h; y++ {
		b = append(b, packLine(g.Pix[y*g.Stride:y*g.Stride+w], 1)...)
	}
	return b
}

func TestRasterDecoders(t *testing.T) {
	g := whiteGray(300, 450)
	for y := 100; y < 200; y++ {
		for x := 50; x < 250; x++ {
			g.Pix[y*g.Stride+x] = 0
		}
	}
	for name, data := range map[string][]byte{"PWG": encodePWG(g, 300), "URF": encodeURF(g, 300)} {
		var pages []rasterPage
		var err error
		if name == "PWG" {
			pages, err = decodePWG(data)
		} else {
			pages, err = decodeURF(data)
		}
		if err != nil || len(pages) != 1 {
			t.Fatalf("%s: %v (%d Seiten)", name, err, len(pages))
		}
		p := pages[0]
		if p.DPI != 300 || !bytes.Equal(p.Gray.Pix, g.Pix) {
			t.Errorf("%s: Bild oder Auflösung falsch (dpi %d)", name, p.DPI)
		}
	}
	// Wiederholung und Lauf: Zeile 3-mal, 4 gleiche Pixel
	raw, err := unpackLines(bufioReader([]byte{2, 3, 0x00}), 4, 3, 1, 0xff, false)
	if err != nil || !bytes.Equal(raw, make([]byte, 12)) {
		t.Errorf("Lauf/Wiederholung: %v % x", err, raw)
	}
	// URF: 0x80 füllt den Rest weiß
	raw, err = unpackLines(bufioReader([]byte{0, 0xff, 0x10, 0x20, 0x80}), 4, 1, 1, 0xff, true)
	if err != nil || !bytes.Equal(raw, []byte{0x10, 0x20, 0xff, 0xff}) {
		t.Errorf("URF-Füllen: %v % x", err, raw)
	}
}

// Ein A4-Versandschein, den das Handy im Druckdialog auf die 4×6-Seite verkleinert hat:
// Der Inhalt füllt nur einen kleinen Teil der Seite und muss wieder groß werden.
func TestDialogEnlargesShrunkLabel(t *testing.T) {
	const dpi = 300
	g := whiteGray(4*dpi*100/254+1, 6*dpi*100/254+1) // 4×6 Zoll bei 300 dpi
	// A4 auf 4×6 verkleinert: Label (quer) oben, nur ~45 % der Breite × 15 % der Höhe
	for y := 40; y < 220; y++ {
		for x := 40; x < 1150; x++ {
			if y == 40 || y == 219 || x == 40 || x == 1149 || (x > 200 && x < 600 && y > 80 && y < 180) {
				g.Pix[y*g.Stride+x] = 0
			}
		}
	}
	pages, err := RenderDocument(encodePWG(g, dpi), profDialog, testLayout)
	if err != nil {
		t.Fatal(err)
	}
	notes := strings.Join(pages[0].Notes, ", ")
	if !strings.Contains(notes, "cropped") || !strings.Contains(notes, "rotated") {
		t.Errorf("verkleinertes Label nicht cropped/gedreht: %s", notes)
	}
	// Gefüllte 4×6-Seite bleibt ganz
	full := whiteGray(1200, 1800)
	for i := range full.Pix {
		if i%7 == 0 {
			full.Pix[i] = 0
		}
	}
	pages, _ = RenderDocument(encodePWG(full, dpi), profDialog, testLayout)
	if strings.Contains(strings.Join(pages[0].Notes, ","), "cropped") {
		t.Error("volle Seite wurde zugeschnitten")
	}
	_ = time.Second
}

// Jede IPP-Anfrage landet im Log, Fehler immer, wiederholte Erfolge gedrosselt.
func TestIPPRequestLog(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	s := &ippServer{}
	r := httptest.NewRequest("POST", "/ipp/print", nil)
	r.RemoteAddr = "10.8.0.2:40000"
	r.Header.Set("User-Agent", "Android")
	s.logRequest(r, "Get-Printer-Attributes", true, "Status 0x0000")
	s.logRequest(r, "Get-Printer-Attributes", true, "Status 0x0000")
	s.logRequest(r, "Print-Job", false, "Status 0x040A")
	s.logRequest(r, "Print-Job", false, "Status 0x040A")
	out := buf.String()
	if strings.Count(out, "Get-Printer-Attributes") != 1 || strings.Count(out, "ERROR") != 2 || !strings.Contains(out, "10.8.0.2") || !strings.Contains(out, "Android") {
		t.Errorf("Log:\n%s", out)
	}
}
