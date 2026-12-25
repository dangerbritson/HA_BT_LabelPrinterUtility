package main

// Kept label webhook: verifies Kept's signature and draws the label.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxSignatureAge = 5 * time.Minute

type keptLabel struct {
	Event     string `json:"event"`
	Name      string `json:"name"`
	ShortCode string `json:"short_code"`
	LabelURL  string `json:"label_url"`
	Copies    int    `json:"copies"`
	Test      bool   `json:"test"`
}

// verifyKept checks a "t=<unix>,v1=<hex HMAC-SHA256 of t.body>" header and returns the signature.
func verifyKept(secret, header string, body []byte, now time.Time) (string, error) {
	var t, sig string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			t = v
		case "v1":
			sig = v
		}
	}
	ts, err := strconv.ParseInt(t, 10, 64)
	if err != nil || sig == "" {
		return "", errors.New("missing or malformed Kept-Signature")
	}
	got, err := hex.DecodeString(sig)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(t + "."))
	mac.Write(body)
	if err != nil || !hmac.Equal(got, mac.Sum(nil)) {
		return "", errors.New("wrong signature: check that the secret matches in Kept and in this app")
	}
	if d := now.Sub(time.Unix(ts, 0)); d > maxSignatureAge || d < -maxSignatureAge {
		return "", errors.New("signature is too old: check the clocks")
	}
	return strings.ToLower(sig), nil
}

type keptReceiver struct {
	secret string
	mu     sync.Mutex
	seen   map[string]time.Time
}

// first reports whether this signature has not been used before.
func (k *keptReceiver) first(sig string, now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.seen == nil {
		k.seen = map[string]time.Time{}
	}
	for s, at := range k.seen {
		if now.Sub(at) > 2*maxSignatureAge {
			delete(k.seen, s)
		}
	}
	if _, ok := k.seen[sig]; ok {
		return false
	}
	k.seen[sig] = now
	return true
}

func (s *Server) handleKept(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, err error) {
		log.Printf("Kept label refused: %v", err)
		httpError(w, code, err)
	}
	if s.kept == nil || s.kept.secret == "" {
		fail(http.StatusForbidden, errors.New("set kept_secret in the app configuration first"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		fail(http.StatusBadRequest, err)
		return
	}
	now := time.Now()
	sig, err := verifyKept(s.kept.secret, r.Header.Get("Kept-Signature"), body, now)
	if err != nil {
		fail(http.StatusUnauthorized, err)
		return
	}
	var l keptLabel
	if err := json.Unmarshal(body, &l); err != nil || l.Event != "label.print" || l.Name == "" {
		fail(http.StatusBadRequest, errors.New("not a Kept label.print request"))
		return
	}
	if !s.kept.first(sig, now) {
		writeJSON(w, map[string]any{"ok": true, "repeat": true})
		return
	}
	page, err := RenderBinLabel(l.Name, l.ShortCode, l.LabelURL, s.logo.get(), s.layout())
	if err != nil {
		fail(http.StatusUnprocessableEntity, err)
		return
	}
	j := s.q.Submit(&Job{Name: l.Name, Source: "Kept", Copies: min(max(l.Copies, 1), 99), pages: []*Mono{page.Mono}})
	writeJSON(w, map[string]any{"ok": true, "job": j.ID, "message": fmt.Sprintf("queued %q", l.Name)})
}
