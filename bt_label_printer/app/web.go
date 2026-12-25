package main

import (
	"bytes"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

const maxUpload = 30 << 20

// Server ist Oberfläche (über Ingress) und REST-API zugleich.
type Server struct {
	q        *Queue
	layout   func() Layout
	settings func() Settings
	buttons  func(key string) error
	info     func() map[string]any
	set      func(key, value string)
	kept     *keptReceiver
	logo     *logoStore
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := webFS.ReadFile("web/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	})
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("POST /api/preview", func(w http.ResponseWriter, r *http.Request) { s.handleRender(w, r, false) })
	mux.HandleFunc("POST /api/print", func(w http.ResponseWriter, r *http.Request) { s.handleRender(w, r, true) })
	mux.HandleFunc("POST /api/button/{key}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.buttons(r.PathValue("key")); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/size/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !validSize(id) || s.set == nil {
			httpError(w, http.StatusBadRequest, fmt.Errorf("unknown label size %q", id))
			return
		}
		s.set("size", id)
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/kept", s.handleKept)
	mux.HandleFunc("POST /api/logo", s.handleLogo)
	mux.HandleFunc("DELETE /api/logo", s.handleLogo)
	return logRequests(mux)
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			log.Printf("HTTP %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
		}
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st := s.settings()
	var profs []map[string]string
	for _, p := range profiles {
		profs = append(profs, map[string]string{"id": p, "name": profileNames[p]})
	}
	var rasters []map[string]string
	for _, m := range rasterModes {
		rasters = append(rasters, map[string]string{"id": m, "name": rasterNames[m]})
	}
	writeJSON(w, map[string]any{
		"printer":  s.q.State(),
		"settings": st,
		"profiles": profs,
		"rasters":  rasters,
		"sizes":    labelSizes,
		"logo":     s.logo.get() != nil,
		"info":     s.info(),
	})
}

// renderRequest: Was soll gedruckt werden? Datei (multipart oder roher Body), URL oder Text.
type renderRequest struct {
	name    string
	data    []byte
	text    string
	profile string
	raster  string // leer = Standard aus den Einstellungen
	copies  int
}

func parseRequest(r *http.Request, defProfile string) (*renderRequest, error) {
	rr := &renderRequest{profile: defProfile, copies: 1}
	q := r.URL.Query()
	get := func(k string) string {
		if v := r.FormValue(k); v != "" {
			return v
		}
		return q.Get(k)
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "multipart/form-data":
		if err := r.ParseMultipartForm(maxUpload); err != nil {
			return nil, fmt.Errorf("Upload: %w", err)
		}
		if f, h, err := r.FormFile("file"); err == nil {
			defer f.Close()
			rr.name = h.Filename
			if rr.data, err = io.ReadAll(io.LimitReader(f, maxUpload)); err != nil {
				return nil, err
			}
		}
	case "application/x-www-form-urlencoded", "":
		r.ParseForm()
	case "application/json":
		var body struct {
			URL, Text, Profile, Name, Raster string
			Copies                           int
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			return nil, fmt.Errorf("JSON: %w", err)
		}
		rr.text, rr.name = body.Text, body.Name
		if body.Profile != "" {
			rr.profile = body.Profile
		}
		rr.raster = body.Raster
		if body.Copies > 0 {
			rr.copies = body.Copies
		}
		if body.URL != "" {
			return rr, rr.fetch(body.URL)
		}
		return rr, nil
	default: // roher Body, z. B. curl --data-binary @label.pdf -H 'Content-Type: application/pdf'
		var err error
		if rr.data, err = io.ReadAll(io.LimitReader(r.Body, maxUpload)); err != nil {
			return nil, err
		}
		rr.name = "Upload"
	}
	if v := get("profile"); v != "" {
		rr.profile = v
	}
	if v := get("raster"); v != "" {
		rr.raster = v
	}
	if v := get("copies"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 100 {
			rr.copies = n
		}
	}
	if v := get("name"); v != "" {
		rr.name = v
	}
	if rr.data == nil {
		if t := get("text"); t != "" {
			rr.text = t
		} else if u := get("url"); u != "" {
			if err := rr.fetch(u); err != nil {
				return nil, err
			}
		}
	}
	return rr, nil
}

// fetch lädt eine Datei per URL (z. B. ein PDF-Label aus einer Automation).
func (rr *renderRequest) fetch(u string) error {
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return errors.New("URL must start with http:// or https://")
	}
	c := &http.Client{Timeout: 30 * time.Second}
	resp, err := c.Get(u)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	if rr.data, err = io.ReadAll(io.LimitReader(resp.Body, maxUpload)); err != nil {
		return err
	}
	if rr.name == "" {
		rr.name = path.Base(resp.Request.URL.Path)
	}
	return nil
}

func validProfile(p string) bool {
	for _, x := range profiles {
		if x == p {
			return true
		}
	}
	return false
}

func (s *Server) handleRender(w http.ResponseWriter, r *http.Request, doPrint bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+1<<20)
	rr, err := parseRequest(r, s.settings().Profile)
	if err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	if !validProfile(rr.profile) {
		httpError(w, http.StatusBadRequest, fmt.Errorf("unknown profile %q (%s)", rr.profile, strings.Join(profiles, ", ")))
		return
	}
	lay := s.layout()
	if rr.raster != "" {
		if !validRaster(rr.raster) {
			httpError(w, http.StatusBadRequest, fmt.Errorf("unknown raster mode %q (%s)", rr.raster, strings.Join(rasterModes, ", ")))
			return
		}
		lay.Raster = rr.raster
	}
	var pages []*Page
	switch {
	case rr.data != nil:
		pages, err = RenderDocument(rr.data, rr.profile, lay)
	case rr.text != "":
		var p *Page
		if p, err = RenderText(rr.text, lay); err == nil {
			pages = []*Page{p}
		}
		if rr.name == "" {
			rr.name = firstLine(rr.text)
		}
	default:
		err = errors.New("nothing to print: provide a file, URL or text")
	}
	if err != nil {
		httpError(w, http.StatusUnprocessableEntity, err)
		return
	}
	var notes []string
	for i, p := range pages {
		for _, n := range p.Notes {
			if len(pages) > 1 {
				n = fmt.Sprintf("Page %d: %s", i+1, n)
			}
			notes = append(notes, n)
		}
	}
	if !doPrint {
		var imgs []string
		for i, p := range pages {
			if i >= 10 {
				break
			}
			var b bytes.Buffer
			png.Encode(&b, p.Mono.Image())
			imgs = append(imgs, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(b.Bytes()))
		}
		writeJSON(w, map[string]any{"pages": len(pages), "images": imgs, "notes": notes})
		return
	}
	j := &Job{Name: nonEmpty(rr.name, "Label"), Source: sourceOf(r), Copies: rr.copies, Notes: notes}
	for _, p := range pages {
		j.pages = append(j.pages, p.Mono)
	}
	s.q.Submit(j)
	writeJSON(w, map[string]any{"job": j.ID, "pages": len(pages), "copies": j.Copies, "notes": notes})
}

func sourceOf(r *http.Request) string {
	if r.Header.Get("X-Ingress-Path") != "" {
		return "Web page"
	}
	return "REST " + strings.Split(r.RemoteAddr, ":")[0]
}

func firstLine(s string) string {
	s = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(s), "#"))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > 40 {
		s = string(r[:40]) + "…"
	}
	return nonEmpty(strings.TrimSpace(s), "Text")
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
