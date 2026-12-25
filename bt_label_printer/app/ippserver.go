package main

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// IPP-Server für den Druckdialog (IPP Everywhere / AirPrint / Mopria):
// Handys und PCs finden den Drucker per mDNS und drucken ohne Treiber.

const (
	opPrintJob          = 0x0002
	opValidateJob       = 0x0004
	opCreateJob         = 0x0005
	opSendDocument      = 0x0006
	opCancelJob         = 0x0008
	opCancelMyJobs      = 0x0039
	opGetJobAttributes  = 0x0009
	opGetJobs           = 0x000A
	opGetPrinterAttribs = 0x000B
	opCloseJob          = 0x003B
	opIdentifyPrinter   = 0x003C

	stOK                = 0x0000
	stOKIgnored         = 0x0001
	stBadRequest        = 0x0400
	stNotFound          = 0x0406
	stNotPossible       = 0x0404
	stFormatUnsupported = 0x040A
	stInternalError     = 0x0500
	stOpNotSupported    = 0x0501
	stVersionNotSupp    = 0x0503
)

var ippOperations = []int{opPrintJob, opValidateJob, opCreateJob, opSendDocument, opCancelJob, opCancelMyJobs,
	opGetJobAttributes, opGetJobs, opGetPrinterAttribs, opCloseJob, opIdentifyPrinter}

var ippFormats = []string{"application/pdf", "image/urf", "image/pwg-raster", "image/jpeg", "image/png", "application/octet-stream"}

type ippJob struct {
	id       int
	name     string
	user     string
	created  time.Time
	copies   int
	ranges   []ippRange // page-ranges, leer = alle Seiten
	canceled bool
	failed   string
	qjob     *Job
}

type ippServer struct {
	q        *Queue
	layout   func() Layout
	label    func() LabelConfig
	name     string // Anzeigename, z. B. „JADENS Etikettendrucker“
	uuid     string
	webPort  string
	started  time.Time
	dnsName  string // mDNS-Name (für die Kopfzeile)
	mu       sync.Mutex
	nextID   int
	jobs     map[int]*ippJob
	jobOrder []int
	seen     map[string]time.Time // Log: wann zuletzt je Gerät und Vorgang
	debug    bool
}

func newIPPServer(q *Queue, layout func() Layout, label func() LabelConfig, name, seed, webPort string) *ippServer {
	// stabile UUID (Version 5) aus MAC bzw. Name, damit Geräte den Drucker wiedererkennen
	h := sha1.Sum([]byte("bt-label-printer:" + seed))
	h[6] = h[6]&0x0f | 0x50
	h[8] = h[8]&0x3f | 0x80
	uuid := fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
	return &ippServer{q: q, layout: layout, label: label, name: name, uuid: uuid, webPort: webPort,
		started: time.Now(), jobs: map[int]*ippJob{}}
}

// ---------------------------------------------------------------- Medien

// mediaName liefert den PWG-Namen eines Etikettenformats.
func mediaName(wMM, hMM float64) string {
	if math.Abs(wMM-101.6) < 0.6 && math.Abs(hMM-152.4) < 0.6 {
		return "na_index-4x6_4x6in"
	}
	// Standardname aus PWG 5101.1 – eigene Namen wie om_100x150mm_… bringen den
	// CUPS-Filter „universal“ (cups-filters 2.0) zum Absturz
	if math.Abs(wMM-100) < 0.6 && math.Abs(hMM-150) < 0.6 {
		return "om_small-photo_100x150mm"
	}
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	return fmt.Sprintf("om_%sx%smm_%sx%smm", f(wMM), f(hMM), f(wMM), f(hMM))
}

type media struct {
	name string
	w, h int // hundertstel mm
}

func (s *ippServer) medias() []media {
	c := s.label()
	ms := []media{{mediaName(c.WidthMM, c.HeightMM), int(c.WidthMM * 100), int(c.HeightMM * 100)}}
	if ms[0].name != "na_index-4x6_4x6in" {
		ms = append(ms, media{"na_index-4x6_4x6in", 10160, 15240})
	}
	return ms
}

// mediaMargin: 1 mm Rand (hundertstel mm). Mit 0 nennt CUPS das Format „….Borderless“,
// setzt den Standard aber auf den Namen ohne Zusatz – daran stürzt der Filter
// „universal“ (cups-filters 2.0) ab. Der Drucker kann ohnehin nicht ganz randlos drucken.
const mediaMargin = 100

func mediaCol(m media) []ippAttr {
	return []ippAttr{
		iCol("media-size", []ippAttr{iInt("x-dimension", m.w), iInt("y-dimension", m.h)}),
		iInt("media-top-margin", mediaMargin), iInt("media-bottom-margin", mediaMargin),
		iInt("media-left-margin", mediaMargin), iInt("media-right-margin", mediaMargin),
		iKey("media-source", "main"), iKey("media-type", "labels"),
	}
}

// ---------------------------------------------------------------- Zustand

func (s *ippServer) printerState() (state int, reasons []string, msg string) {
	st := s.q.State()
	state, reasons, msg = 3, []string{"none"}, st.Status
	if st.Waiting > 0 {
		state = 4
	}
	switch st.Status {
	case stPaperOut:
		state, reasons = 5, []string{"media-empty-error"}
	case stHeadOpen:
		state, reasons = 5, []string{"cover-open-error"}
	case stPaperJam:
		state, reasons = 5, []string{"media-jam-error"}
	case stPaused:
		state, reasons = 5, []string{"paused"}
	case stError:
		state, reasons = 5, []string{"other-error"}
	case stUnreachable:
		reasons = []string{"offline-report"}
	}
	return
}

func (s *ippServer) printerURI(r *http.Request) string {
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return "ipp://" + host + "/ipp/print"
}

func (s *ippServer) printerAttributes(r *http.Request) []ippAttr {
	state, reasons, msg := s.printerState()
	ms := s.medias()
	var names []string
	var cols [][]ippAttr
	var sizes [][]ippAttr
	for _, m := range ms {
		names = append(names, m.name)
		cols = append(cols, mediaCol(m))
		sizes = append(sizes, []ippAttr{iInt("x-dimension", m.w), iInt("y-dimension", m.h)})
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	more := "http://" + host + ":" + s.webPort + "/"
	queued := s.q.State().Waiting
	return []ippAttr{
		iStr(tagCharset, "charset-configured", "utf-8"),
		iStr(tagCharset, "charset-supported", "utf-8"),
		iBool("color-supported", false),
		iKey("compression-supported", "none"),
		iInt("copies-default", 1),
		iRange("copies-supported", 1, 100),
		iStr(tagMimeType, "document-format-default", "application/octet-stream"),
		iEnum("finishings-default", 3),
		iEnum("finishings-supported", 3),
		iStr(tagMimeType, "document-format-supported", ippFormats...),
		iStr(tagLanguage, "generated-natural-language-supported", "de", "en"),
		iKey("identify-actions-default", "display"),
		iKey("identify-actions-supported", "display"),
		iKey("ipp-features-supported", "ipp-everywhere"),
		iKey("ipp-versions-supported", "1.1", "2.0"),
		iKey("job-creation-attributes-supported", "copies", "media", "media-col", "orientation-requested", "print-color-mode", "print-quality", "print-scaling", "sides"),
		iBool("job-ids-supported", true),
		iRange("jpeg-k-octets-supported", 0, 65536),
		iInt("media-bottom-margin-supported", mediaMargin),
		iInt("media-left-margin-supported", mediaMargin),
		iInt("media-right-margin-supported", mediaMargin),
		iInt("media-top-margin-supported", mediaMargin),
		iCol("media-col-database", cols...),
		iCol("media-col-default", cols[0]),
		iCol("media-col-ready", cols[0]),
		iKey("media-col-supported", "media-size", "media-top-margin", "media-bottom-margin", "media-left-margin", "media-right-margin", "media-source", "media-type"),
		iKey("media-default", names[0]),
		iKey("media-ready", names[0]),
		iCol("media-size-supported", sizes...),
		iKey("media-source-supported", "main"),
		iKey("media-supported", names...),
		iKey("media-type-supported", "labels"),
		iBool("multiple-document-jobs-supported", false),
		iInt("multiple-operation-time-out", 60),
		iKey("multiple-operation-time-out-action", "abort-job"),
		iKey("overrides-supported", "document-number", "pages"),
		iBool("preferred-attributes-supported", false),
		iBool("page-ranges-supported", true),
		iKey("print-content-optimize-default", "auto"),
		iKey("print-content-optimize-supported", "auto"),
		iKey("print-rendering-intent-default", "auto"),
		iKey("print-rendering-intent-supported", "auto"),
		iTime("printer-config-change-date-time", s.started),
		iInt("printer-config-change-time", 1),
		ippAttr{"printer-geo-location", []ippValue{{tagUnknown, nil}}},
		iKey("printer-get-attributes-supported", "document-format"),
		iStr(tagURI, "printer-icons", "http://"+r.Host+"/icon.png"),
		iText("printer-organization", ""),
		iText("printer-organizational-unit", ""),
		iTime("printer-state-change-date-time", s.started),
		iInt("printer-state-change-time", 1),
		ippAttr{"printer-supply", []ippValue{{tagOctetString, []byte("index=1;class=supplyThatIsConsumed;type=other;unit=other;maxcapacity=-2;level=-3;colorantname=unknown;")}}},
		iText("printer-supply-description", "Labels"),
		iStr(tagLanguage, "natural-language-configured", "de"),
		iEnum("operations-supported", ippOperations...),
		iEnum("orientation-requested-default", 3),
		iInt("pages-per-minute", 6),
		iEnum("orientation-requested-supported", 3, 4, 5, 6),
		iKey("output-bin-default", "face-up"),
		iKey("output-bin-supported", "face-up"),
		iKey("pdl-override-supported", "attempted"),
		iKey("print-color-mode-default", "monochrome"),
		iKey("print-color-mode-supported", "monochrome"),
		iEnum("print-quality-default", 4),
		iEnum("print-quality-supported", 4),
		iKey("print-scaling-default", "auto"),
		iKey("print-scaling-supported", "auto", "fit", "fill", "none"),
		iText("printer-device-id", "MFG:JADENS;MDL:4x6 Labeldrucker;CMD:PDF,URF,PWGRaster;"),
		iText("printer-info", s.name),
		iBool("printer-is-accepting-jobs", true),
		iKey("printer-kind", "labels"),
		iText("printer-location", "Home Assistant"),
		iText("printer-make-and-model", "JADENS 4x6 Labeldrucker"),
		iStr(tagURI, "printer-more-info", more),
		iStr(tagName, "printer-name", s.name),
		iRes("printer-resolution-default", 203),
		iRes("printer-resolution-supported", 203),
		iEnum("printer-state", state),
		iText("printer-state-message", msg),
		iKey("printer-state-reasons", reasons...),
		iStr(tagURI, "printer-supply-info-uri", more),
		iInt("printer-up-time", int(time.Since(s.started).Seconds())+1),
		iTime("printer-current-time", time.Now()),
		iStr(tagURI, "printer-uri-supported", s.printerURI(r)),
		iStr(tagURI, "printer-uuid", "urn:uuid:"+s.uuid),
		iRes("pwg-raster-document-resolution-supported", 203, 300),
		iKey("pwg-raster-document-sheet-back", "normal"),
		iKey("pwg-raster-document-type-supported", "black_1", "sgray_8", "srgb_8"),
		iInt("queued-job-count", queued),
		iKey("sides-default", "one-sided"),
		iKey("sides-supported", "one-sided"),
		iKey("uri-authentication-supported", "none"),
		iKey("uri-security-supported", "none"),
		iKey("urf-supported", "V1.4", "CP1", "W8", "RS300", "IS1", "MT1"),
		iKey("which-jobs-supported", "completed", "not-completed", "all"),
	}
}

// filterAttrs gibt nur die angefragten Attribute zurück (Gruppen „all“ usw. liefern alles).
func filterAttrs(all []ippAttr, requested []string) []ippAttr {
	if len(requested) == 0 {
		return all
	}
	want := map[string]bool{}
	for _, r := range requested {
		switch r {
		case "all", "printer-description", "job-template", "media-col-database", "printer-defaults":
			if r != "media-col-database" {
				return all
			}
		}
		want[r] = true
	}
	var out []ippAttr
	for _, a := range all {
		if want[a.Name] {
			out = append(out, a)
		}
	}
	return out
}

// ---------------------------------------------------------------- Aufträge

func (s *ippServer) newJob(m *ippMsg) *ippJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	j := &ippJob{id: s.nextID, name: m.str("job-name"), user: m.str("requesting-user-name"), created: time.Now(), copies: 1}
	if n, ok := m.num("copies"); ok && n > 0 && n <= 100 {
		j.copies = n
	}
	if j.name == "" {
		j.name = "Print job"
	}
	for _, g := range []byte{tagOperation, tagJob} {
		if a, ok := m.attr(g, "page-ranges"); ok {
			for _, v := range a.Values {
				if r, ok := v.V.(ippRange); ok {
					j.ranges = append(j.ranges, r)
				}
			}
		}
	}
	s.jobs[j.id] = j
	s.jobOrder = append(s.jobOrder, j.id)
	if len(s.jobOrder) > 50 { // alte Aufträge vergessen
		delete(s.jobs, s.jobOrder[0])
		s.jobOrder = s.jobOrder[1:]
	}
	return j
}

func (s *ippServer) job(id int) *ippJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs[id]
}

// jobState: 3 wartend, 5 in Arbeit, 7 abgebrochen, 8 Fehler, 9 fertig.
func (s *ippServer) jobState(j *ippJob) (int, string) {
	if j.canceled {
		return 7, "job-canceled-by-user"
	}
	if j.failed != "" {
		return 8, "aborted-by-system"
	}
	if j.qjob == nil {
		return 3, "job-incoming"
	}
	s.q.mu.Lock()
	st := j.qjob.State
	s.q.mu.Unlock()
	switch st {
	case jsWaiting:
		return 3, "none"
	case jsPrinting:
		return 5, "job-printing"
	case jsFailed:
		return 8, "aborted-by-system"
	case jsCanceled:
		return 7, "job-canceled-by-user"
	}
	return 9, "job-completed-successfully"
}

func (s *ippServer) jobAttrs(r *http.Request, j *ippJob) []ippAttr {
	state, reason := s.jobState(j)
	uri := s.printerURI(r)
	var started, ended time.Time
	if j.qjob != nil {
		s.q.mu.Lock()
		started, ended = j.qjob.Started, j.qjob.Ended
		s.q.mu.Unlock()
	}
	return []ippAttr{
		iInt("job-id", j.id),
		iStr(tagURI, "job-uri", fmt.Sprintf("%s/%d", uri, j.id)),
		iStr(tagURI, "job-printer-uri", uri),
		iStr(tagName, "job-name", j.name),
		iStr(tagName, "job-originating-user-name", nonEmpty(j.user, "anonym")),
		iEnum("job-state", state),
		iKey("job-state-reasons", reason),
		iInt("copies", j.copies),
		iInt("time-at-creation", s.upTime(j.created)),
		s.timeAttr("time-at-processing", started),
		s.timeAttr("time-at-completed", ended),
		iInt("job-printer-up-time", s.upTime(time.Now())),
	}
}

// submit rastert das Dokument und reiht es ein.
func (s *ippServer) submit(j *ippJob, format string, data []byte) (uint16, string) {
	if len(bytes.TrimSpace(data)) == 0 {
		return stBadRequest, "empty document"
	}
	pages, err := RenderDocument(data, profDialog, s.layout())
	if err != nil {
		j.failed = err.Error()
		log.Printf("IPP: job %d (%s): %v", j.id, format, err)
		if strings.Contains(err.Error(), "unknown format") {
			return stFormatUnsupported, err.Error()
		}
		return stInternalError, err.Error()
	}
	qj := &Job{Name: j.name, Source: "Print dialog " + nonEmpty(j.user, ""), Copies: j.copies}
	pages = selectPages(pages, j.ranges)
	if len(pages) == 0 {
		j.failed = "no page in the selected range"
		return stBadRequest, j.failed
	}
	for _, p := range pages {
		qj.pages = append(qj.pages, p.Mono)
		qj.Notes = append(qj.Notes, p.Notes...)
	}
	s.mu.Lock()
	j.qjob = qj
	s.mu.Unlock()
	s.q.Submit(qj)
	log.Printf("IPP: job %d \"%s\" from %s (%s, %d page(s)): %s", j.id, j.name, nonEmpty(j.user, "?"), format, len(pages), strings.Join(qj.Notes, ", "))
	return stOK, ""
}

// ---------------------------------------------------------------- HTTP

var ippOpNames = map[uint16]string{opPrintJob: "Print-Job", opValidateJob: "Validate-Job", opCreateJob: "Create-Job",
	opSendDocument: "Send-Document", opCancelJob: "Cancel-Job", opCancelMyJobs: "Cancel-My-Jobs",
	opGetJobAttributes: "Get-Job-Attributes", opGetJobs: "Get-Jobs", opGetPrinterAttribs: "Get-Printer-Attributes",
	opCloseJob: "Close-Job", opIdentifyPrinter: "Identify-Printer"}

func ippOpName(c uint16) string {
	if n, ok := ippOpNames[c]; ok {
		return n
	}
	return fmt.Sprintf("0x%04X", c)
}

// logRequest schreibt eine IPP-Anfrage ins Log: Fehler immer, Erfolge je Gerät und
// Vorgang höchstens alle 10 Minuten (Geräte fragen den Status sekündlich ab), mit
// debug jede.
func (s *ippServer) logRequest(r *http.Request, what string, ok bool, detail string) {
	client := r.RemoteAddr
	if h, _, err := net.SplitHostPort(client); err == nil {
		client = h
	}
	key := client + " " + what
	s.mu.Lock()
	if s.seen == nil {
		s.seen = map[string]time.Time{}
	}
	last, had := s.seen[key]
	quiet := ok && had && time.Since(last) < 10*time.Minute && !s.debug
	if !quiet {
		s.seen[key] = time.Now()
	}
	s.mu.Unlock()
	if quiet {
		return
	}
	res := "ok"
	if !ok {
		res = "ERROR"
	}
	log.Printf("IPP: %s %s – %s %s · %s", client, what, res, detail, nonEmpty(r.UserAgent(), "no User-Agent"))
}

func (s *ippServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t0 := time.Now()
	if r.Method == http.MethodGet && r.URL.Path == "/icon.png" {
		w.Header().Set("Content-Type", "image/png")
		w.Write(printerIcon())
		return
	}
	if r.Method == http.MethodGet {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		s.logRequest(r, "GET "+r.URL.Path, true, "→ web page")
		http.Redirect(w, r, "http://"+host+":"+s.webPort+"/", http.StatusFound)
		return
	}
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/ipp") {
		s.logRequest(r, r.Method+" "+r.URL.Path, false, "not IPP ("+r.Header.Get("Content-Type")+")")
		http.Error(w, "IPP expected", http.StatusBadRequest)
		return
	}
	body := io.LimitReader(r.Body, maxUpload*2)
	req, err := decodeIPP(body)
	if err != nil {
		s.logRequest(r, "POST "+r.URL.Path, false, "unlesbar: "+err.Error())
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp := s.handle(r, req, body)
	out := resp.encode()
	w.Header().Set("Content-Type", "application/ipp")
	_, werr := w.Write(out)
	detail := fmt.Sprintf("status 0x%04X, IPP %d.%d, %s, %d bytes, %d ms", resp.Code, req.Major, req.Minor, r.URL.Path, len(out), time.Since(t0).Milliseconds())
	if ra := req.strs("requested-attributes"); len(ra) > 0 {
		detail += fmt.Sprintf(", %d attributes requested", len(ra))
	}
	if msg := resp.str("status-message"); msg != "" {
		detail += ": " + msg
	}
	if werr != nil {
		detail += ", sending aborted: " + werr.Error()
	}
	s.logRequest(r, ippOpName(req.Code), resp.Code < 0x0400 && werr == nil, detail)
}

func (s *ippServer) handle(r *http.Request, req *ippMsg, body io.Reader) *ippMsg {
	resp := &ippMsg{Major: req.Major, Minor: req.Minor, ReqID: req.ReqID}
	op := []ippAttr{iStr(tagCharset, "attributes-charset", "utf-8"), iStr(tagLanguage, "attributes-natural-language", "de")}
	status := func(code uint16, msg string) *ippMsg {
		resp.Code = code
		if msg != "" {
			op = append(op, iText("status-message", msg))
		}
		resp.Groups = append([]ippGroup{{tagOperation, op}}, resp.Groups...)
		return resp
	}
	if req.Major < 1 || req.Major > 2 {
		resp.Major, resp.Minor = 2, 0
		return status(stVersionNotSupp, "IPP version not supported")
	}
	if req.ReqID == 0 {
		return status(stBadRequest, "request-id 0 is invalid")
	}
	if msg := validateOperation(req); msg != "" {
		return status(stBadRequest, msg)
	}
	readDoc := func() ([]byte, error) { return io.ReadAll(io.LimitReader(body, maxUpload)) }
	format := req.str("document-format")

	switch req.Code {
	case opGetPrinterAttribs:
		resp.Groups = append(resp.Groups, ippGroup{tagPrinter, filterAttrs(s.printerAttributes(r), req.strs("requested-attributes"))})
		return status(stOK, "")

	case opValidateJob:
		if format != "" && !formatOK(format) {
			return status(stFormatUnsupported, "Format "+format+" not supported")
		}
		return status(stOK, "")

	case opPrintJob:
		if format != "" && !formatOK(format) {
			return status(stFormatUnsupported, "Format "+format+" not supported")
		}
		data, err := readDoc()
		if err != nil {
			return status(stBadRequest, err.Error())
		}
		j := s.newJob(req)
		if code, msg := s.submit(j, format, data); code != stOK {
			return status(code, msg)
		}
		resp.Groups = append(resp.Groups, ippGroup{tagJob, s.jobAttrs(r, j)})
		return status(stOK, "")

	case opCreateJob:
		j := s.newJob(req)
		resp.Groups = append(resp.Groups, ippGroup{tagJob, s.jobAttrs(r, j)})
		return status(stOK, "")

	case opSendDocument:
		id := jobIDOf(req)
		j := s.job(id)
		if j == nil {
			return status(stNotFound, "unknown job")
		}
		if _, ok := req.attr(tagOperation, "last-document"); !ok {
			return status(stBadRequest, "last-document missing")
		}
		if j.qjob != nil || j.canceled {
			return status(stNotPossible, "job already has a document")
		}
		if format != "" && !formatOK(format) {
			return status(stFormatUnsupported, "Format "+format+" not supported")
		}
		data, err := readDoc()
		if err != nil {
			return status(stBadRequest, err.Error())
		}
		if len(data) == 0 { // last-document ohne Daten
			resp.Groups = append(resp.Groups, ippGroup{tagJob, s.jobAttrs(r, j)})
			return status(stOK, "")
		}
		if code, msg := s.submit(j, format, data); code != stOK {
			return status(code, msg)
		}
		resp.Groups = append(resp.Groups, ippGroup{tagJob, s.jobAttrs(r, j)})
		return status(stOK, "")

	case opCancelJob:
		id := jobIDOf(req)
		j := s.job(id)
		if j == nil {
			return status(stNotFound, "unknown job")
		}
		if st, _ := s.jobState(j); st >= 7 {
			return status(stNotPossible, "job is already finished")
		}
		if j.qjob != nil && !s.q.Cancel(j.qjob) {
			return status(stNotPossible, "job is already printing")
		}
		j.canceled = true
		return status(stOK, "")

	case opGetJobAttributes:
		id := jobIDOf(req)
		j := s.job(id)
		if j == nil {
			return status(stNotFound, "unknown job")
		}
		resp.Groups = append(resp.Groups, ippGroup{tagJob, s.jobAttrs(r, j)})
		return status(stOK, "")

	case opGetJobs:
		which := req.str("which-jobs")
		user := req.str("requesting-user-name")
		myJobs := false
		if a, ok := req.attr(tagOperation, "my-jobs"); ok && len(a.Values) > 0 {
			myJobs, _ = a.Values[0].V.(bool)
		}
		s.mu.Lock()
		ids := append([]int(nil), s.jobOrder...)
		s.mu.Unlock()
		for i := len(ids) - 1; i >= 0; i-- {
			j := s.job(ids[i])
			if j == nil {
				continue
			}
			st, _ := s.jobState(j)
			done := st >= 7
			if (which == "" || which == "not-completed") && done || which == "completed" && !done {
				continue
			}
			if myJobs && j.user != user {
				continue
			}
			req := req.strs("requested-attributes")
			if len(req) == 0 {
				req = []string{"job-id", "job-uri"} // RFC 8011 4.2.6: Standard
			}
			resp.Groups = append(resp.Groups, ippGroup{tagJob, filterJobAttrs(s.jobAttrs(r, j), req)})
		}
		return status(stOK, "")

	case opCancelMyJobs:
		user := req.str("requesting-user-name")
		s.mu.Lock()
		ids := append([]int(nil), s.jobOrder...)
		s.mu.Unlock()
		for _, id := range ids {
			j := s.job(id)
			if j == nil || j.user != user {
				continue
			}
			if st, _ := s.jobState(j); st >= 5 {
				continue // läuft schon oder ist fertig
			}
			if j.qjob == nil || s.q.Cancel(j.qjob) {
				j.canceled = true
			}
		}
		return status(stOK, "")

	case opCloseJob, opIdentifyPrinter:
		return status(stOK, "")
	}
	return status(stOpNotSupported, fmt.Sprintf("operation 0x%04x not supported", req.Code))
}

// selectPages behält nur Seiten in den Bereichen (1-basiert); ohne Bereiche alle.
func selectPages(pages []*Page, ranges []ippRange) []*Page {
	if len(ranges) == 0 {
		return pages
	}
	var out []*Page
	for i, p := range pages {
		for _, r := range ranges {
			if int32(i+1) >= r.Lo && int32(i+1) <= r.Hi {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// upTime: Sekunden seit Start des Servers (IPP-Zeitangaben sind relativ dazu).
func (s *ippServer) upTime(t time.Time) int { return int(t.Sub(s.started).Seconds()) + 1 }

func (s *ippServer) timeAttr(name string, t time.Time) ippAttr {
	if t.IsZero() {
		return ippAttr{name, []ippValue{{tagNoValue, nil}}}
	}
	return iInt(name, s.upTime(t))
}

// filterJobAttrs liefert die angefragten Auftragsattribute („all“ = alle).
func filterJobAttrs(all []ippAttr, requested []string) []ippAttr {
	want := map[string]bool{}
	for _, r := range requested {
		if r == "all" || r == "job-description" || r == "job-template" {
			return all
		}
		want[r] = true
	}
	var out []ippAttr
	for _, a := range all {
		if want[a.Name] {
			out = append(out, a)
		}
	}
	return out
}

// validateOperation prüft die Pflichtform nach RFC 8011 4.1.4/4.2: zuerst
// attributes-charset, dann attributes-natural-language, dazu printer-uri bzw. job-uri.
func validateOperation(m *ippMsg) string {
	if len(m.Groups) == 0 || m.Groups[0].Tag != tagOperation || len(m.Groups[0].Attrs) < 2 {
		return "operation attributes missing"
	}
	a := m.Groups[0].Attrs
	if a[0].Name != "attributes-charset" || a[1].Name != "attributes-natural-language" {
		return "attributes-charset and attributes-natural-language must come first"
	}
	if _, ok := m.attr(tagOperation, "printer-uri"); !ok {
		if _, ok := m.attr(tagOperation, "job-uri"); !ok {
			return "printer-uri missing"
		}
	}
	return ""
}

// jobIDOf liest job-id oder die Nummer am Ende von job-uri.
func jobIDOf(m *ippMsg) int {
	if id, ok := m.num("job-id"); ok {
		return id
	}
	u := m.str("job-uri")
	if i := strings.LastIndex(u, "/"); i >= 0 {
		id, _ := strconv.Atoi(u[i+1:])
		return id
	}
	return 0
}

func formatOK(f string) bool {
	for _, x := range ippFormats {
		if strings.EqualFold(f, x) {
			return true
		}
	}
	return false
}

var (
	iconOnce sync.Once
	iconPNG  []byte
)

// printerIcon zeichnet ein einfaches Symbol (Etikett mit Barcode) für Druckdialoge.
func printerIcon() []byte {
	iconOnce.Do(func() {
		const n = 128
		img := image.NewNRGBA(image.Rect(0, 0, n, n))
		fill := func(x0, y0, x1, y1 int, c color.NRGBA) {
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					img.SetNRGBA(x, y, c)
				}
			}
		}
		dark := color.NRGBA{0x26, 0x32, 0x38, 0xff}
		fill(24, 8, 104, 120, dark)                                 // Rand
		fill(28, 12, 100, 116, color.NRGBA{0xff, 0xff, 0xff, 0xff}) // Etikett
		fill(36, 22, 92, 30, dark)                                  // Textzeilen
		fill(36, 36, 76, 42, dark)
		for i, w := range []int{3, 1, 2, 1, 3, 2, 1, 1, 3, 1, 2, 3, 1, 2} { // Barcode
			x := 36 + i*4
			fill(x, 60, x+w, 100, dark)
		}
		fill(0, 0, 1, 1, color.NRGBA{}) // transparente Ecke (Hintergrund)
		var b bytes.Buffer
		png.Encode(&b, img)
		iconPNG = b.Bytes()
	})
	return iconPNG
}
