package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"
)

// ------------------------------------------------------------ Zustand unter /data

// Settings sind die in Home Assistant änderbaren Druckparameter.
type Settings struct {
	Density int    `json:"density"`
	Speed   int    `json:"speed"`
	Profile string `json:"profile"`
	Raster  string `json:"raster"`
	Size    string `json:"size"`
}

// persisted wird in /data/state.json gespeichert. Opt* merkt sich die Optionswerte,
// von denen die Einstellungen stammen: Ändert man die Option in der Konfiguration,
// gewinnt die Option wieder (sonst würde ein alter Wert aus HA sie überdecken).
type persisted struct {
	LabelsPrinted int      `json:"labels_printed"`
	Settings      Settings `json:"settings"`
	Opt           Settings `json:"options_at_save"`
}

type store struct {
	path string
	mu   sync.Mutex
	st   persisted
}

func openStore(path string, fromOptions Settings) *store {
	s := &store{path: path}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &s.st)
	}
	cur := s.st.Settings
	if s.st.Opt.Density != fromOptions.Density || cur.Density == 0 {
		cur.Density = fromOptions.Density
	}
	if s.st.Opt.Speed != fromOptions.Speed || cur.Speed == 0 {
		cur.Speed = fromOptions.Speed
	}
	if s.st.Opt.Profile != fromOptions.Profile || cur.Profile == "" {
		cur.Profile = fromOptions.Profile
	}
	if s.st.Opt.Raster != fromOptions.Raster || cur.Raster == "" {
		cur.Raster = fromOptions.Raster
	}
	if s.st.Opt.Size != fromOptions.Size || !validSize(cur.Size) {
		cur.Size = fromOptions.Size
	}
	s.st.Settings, s.st.Opt = cur, fromOptions
	s.save()
	return s
}

func (s *store) save() {
	b, _ := json.MarshalIndent(s.st, "", "  ")
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		os.Rename(tmp, s.path)
	}
}

func (s *store) settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Settings
}

func (s *store) update(f func(*persisted)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.st)
	s.save()
}

func (s *store) labels() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.LabelsPrinted
}

// ------------------------------------------------------------ Warteschlange

// Job ist ein Druckauftrag: fertig gerasterte Seiten oder rohes TSPL.
type Job struct {
	ID      int       `json:"id"`
	Name    string    `json:"name"`
	Source  string    `json:"source"` // Oberfläche, REST, notify, Port 9100, Taste …
	Pages   int       `json:"pages"`
	Copies  int       `json:"copies"`
	State   string    `json:"state"` // wartet, druckt, fertig, Fehler
	Error   string    `json:"error,omitempty"`
	Notes   []string  `json:"notes,omitempty"`
	Created time.Time `json:"created"`
	Seconds float64   `json:"seconds,omitempty"`
	Started time.Time `json:"-"`
	Ended   time.Time `json:"-"`

	pages []*Mono
	raw   []byte
}

const (
	jsWaiting  = "waiting"
	jsPrinting = "printing"
	jsDone     = "done"
	jsFailed   = "Error"
	jsCanceled = "canceled"
)

type Queue struct {
	tr      Transport
	store   *store
	label   func() LabelConfig
	onEvent func() // Zustand hat sich geändert (für MQTT)

	mu      sync.Mutex
	nextID  int
	pending []*Job
	recent  []*Job // letzte Aufträge, neueste zuerst
	wake    chan struct{}

	status    string // letzter bekannter Druckerstatus
	connected bool
	statusAt  time.Time
	lastOK    time.Time // letzte erfolgreiche Verbindung (Abfrage oder Druck)
	lastPrint time.Time // Ende des letzten Druckauftrags
	lastErr   string    // letzte Fehlermeldung der Statusabfrage (Wechsel werden protokolliert)
}

func newQueue(tr Transport, st *store, label func() LabelConfig) *Queue {
	return &Queue{tr: tr, store: st, label: label, wake: make(chan struct{}, 1), status: stUnknown, onEvent: func() {}}
}

// Submit reiht einen Auftrag ein und kehrt sofort zurück.
func (q *Queue) Submit(j *Job) *Job {
	q.mu.Lock()
	q.nextID++
	j.ID = q.nextID
	j.State = jsWaiting
	j.Created = time.Now()
	if j.Copies < 1 {
		j.Copies = 1
	}
	j.Pages = len(j.pages)
	q.pending = append(q.pending, j)
	q.remember(j)
	q.mu.Unlock()
	log.Printf("Job %d \"%s\" (%s): %d page(s) × %d queued", j.ID, j.Name, j.Source, max(j.Pages, 1), j.Copies)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	q.onEvent()
	return j
}

func (q *Queue) remember(j *Job) {
	q.recent = append([]*Job{j}, q.recent...)
	if len(q.recent) > 25 {
		q.recent = q.recent[:25]
	}
}

// Snapshot für Oberfläche und MQTT.
type QueueState struct {
	Status    string `json:"status"`
	Connected bool   `json:"connected"`
	Waiting   int    `json:"queue"`
	Labels    int    `json:"labels_printed"`
	LastJob   string `json:"last_job"`
	Conns     int    `json:"connections"`
	Jobs      []Job  `json:"jobs"`
}

func (q *Queue) State() QueueState {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := QueueState{Status: q.status, Connected: q.connected, Labels: q.store.labels()}
	if c, ok := q.tr.(connCounter); ok {
		s.Conns = c.Connections()
	}
	for _, j := range q.recent {
		s.Jobs = append(s.Jobs, *j)
		if j.State == jsWaiting || j.State == jsPrinting {
			s.Waiting++
		}
	}
	for _, j := range q.recent {
		if j.State == jsDone || j.State == jsFailed {
			s.LastJob = fmt.Sprintf("%s: %s", j.Name, j.State)
			if j.Error != "" {
				s.LastJob += " (" + j.Error + ")"
			}
			break
		}
	}
	if len(s.LastJob) > 250 {
		s.LastJob = s.LastJob[:250]
	}
	return s
}

func (q *Queue) setStatus(st string, connected bool) {
	q.mu.Lock()
	changed := q.status != st || q.connected != connected
	q.status, q.connected, q.statusAt = st, connected, time.Now()
	q.mu.Unlock()
	if changed {
		log.Printf("Printer: %s", st)
		q.onEvent()
	}
}

// Run arbeitet die Warteschlange ab und fragt in Ruhepausen den Status ab.
func (q *Queue) Run(statusEvery time.Duration) {
	var tick <-chan time.Time
	if statusEvery > 0 {
		t := time.NewTicker(statusEvery)
		defer t.Stop()
		tick = t.C
		go q.PollStatus()
	}
	for {
		select {
		case <-q.wake:
		case <-tick:
			q.mu.Lock()
			busy := len(q.pending) > 0
			q.mu.Unlock()
			if !busy {
				q.PollStatus()
			}
			continue
		}
		for {
			q.mu.Lock()
			if len(q.pending) == 0 {
				q.mu.Unlock()
				break
			}
			j := q.pending[0]
			q.pending = q.pending[1:]
			j.State = jsPrinting
			q.mu.Unlock()
			// Status sofort auf „druckt“: Abgefragt wird während eines Auftrags nicht,
			// sonst wäre „druckt“ in Home Assistant nie zu sehen
			q.setStatus(stPrinting, true)
			q.process(j)
			q.onEvent()
		}
	}
}

// PollStatus fragt den Drucker ab und aktualisiert Status/Verbindung.
func (q *Queue) PollStatus() {
	b, err := q.tr.Status()
	if errors.Is(err, errNoStatus) {
		q.mu.Lock()
		q.lastOK = time.Now()
		q.mu.Unlock()
		q.setStatus(stUnknown, true)
		return
	}
	if err != nil {
		q.mu.Lock()
		was, lastErr := q.status, q.lastErr
		q.lastErr = err.Error()
		q.mu.Unlock()
		if was != stUnreachable || lastErr != err.Error() {
			log.Printf("Printer: %v%s", err, q.sinceInfo())
		}
		q.setStatus(stUnreachable, false)
		return
	}
	q.mu.Lock()
	q.lastOK = time.Now()
	q.mu.Unlock()
	q.setStatus(decodeStatus(b), true)
}

// sinceInfo: Wie lange ist der letzte Druck bzw. die letzte Antwort her? Hilft zu
// erkennen, ob sich der Drucker nach fester Zeit selbst abschaltet.
func (q *Queue) sinceInfo() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := ""
	if !q.lastPrint.IsZero() {
		s += fmt.Sprintf(", last print %s ago", time.Since(q.lastPrint).Round(time.Second))
	}
	if !q.lastOK.IsZero() {
		s += fmt.Sprintf(", last reply %s ago", time.Since(q.lastOK).Round(time.Second))
	}
	return s
}

func (q *Queue) process(j *Job) {
	start := time.Now()
	q.mu.Lock()
	j.Started = start
	q.mu.Unlock()
	err := q.print(j)
	q.mu.Lock()
	j.Seconds = time.Since(start).Seconds()
	j.Ended = time.Now()
	if err != nil {
		j.State, j.Error = jsFailed, err.Error()
	} else {
		j.State = jsDone
	}
	j.pages, j.raw = nil, nil // Speicher freigeben
	q.mu.Unlock()
	if err != nil {
		log.Printf("Job %d \"%s\" failed: %v", j.ID, j.Name, err)
		q.PollStatus()
		return
	}
	q.mu.Lock()
	q.lastPrint, q.lastOK = time.Now(), time.Now()
	q.mu.Unlock()
	log.Printf("Job %d \"%s\" printed in %.1fs", j.ID, j.Name, j.Seconds)
	q.setStatus(stReady, true)
}

// print sendet alle Seiten; ein Fehlversuch wird einmal wiederholt (frische Verbindung).
func (q *Queue) print(j *Job) error {
	if j.raw != nil {
		return retry(func() error { return q.tr.Print(j.raw) })
	}
	cfg := q.label()
	for i, p := range j.pages {
		job := BuildJob(cfg, p, j.Copies)
		if err := retry(func() error { return q.tr.Print(job) }); err != nil {
			return fmt.Errorf("page %d: %w", i+1, err)
		}
		q.store.update(func(s *persisted) { s.LabelsPrinted += j.Copies })
		q.onEvent()
	}
	return nil
}

func retry(f func() error) error {
	err := f()
	if err == nil || unreachable(err) {
		return err // ausgeschalteter Drucker: nicht noch einmal warten
	}
	log.Printf("Retrying after error: %v", err)
	time.Sleep(2 * time.Second)
	return f()
}

// Cancel nimmt einen noch wartenden Auftrag aus der Warteschlange.
func (q *Queue) Cancel(j *Job) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, p := range q.pending {
		if p == j {
			q.pending = append(q.pending[:i], q.pending[i+1:]...)
			j.State, j.pages = jsCanceled, nil
			log.Printf("Job %d \"%s\" canceled", j.ID, j.Name)
			return true
		}
	}
	return j.State == jsCanceled
}

// Command sendet einen einfachen Befehl (Vorschub, Kalibrieren) über die Warteschlange hinweg.
func (q *Queue) Command(name string, cmd []byte) error {
	log.Printf("Command: %s", name)
	if err := q.tr.Send(cmd); err != nil {
		q.setStatus(stUnreachable, false)
		return err
	}
	return nil
}
