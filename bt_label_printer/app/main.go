package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"image/png"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Options aus /data/options.json (Add-on-Konfiguration).
type Options struct {
	MAC            string  `json:"mac"`
	Channel        int     `json:"channel"`
	Density        int     `json:"density"`
	Speed          int     `json:"speed"`
	OffsetXmm      float64 `json:"offset_x_mm"`
	OffsetYmm      float64 `json:"offset_y_mm"`
	LabelSize      string  `json:"label_size"`
	WidthMM        float64 `json:"label_width_mm"`
	HeightMM       float64 `json:"label_height_mm"`
	GapMM          float64 `json:"gap_mm"`
	MarginMM       float64 `json:"margin_mm"`
	Profile        string  `json:"profile"`
	Compression    string  `json:"compression"`
	Raster         string  `json:"raster"`
	RedrawCodes    *bool   `json:"redraw_codes"`
	Raw9100        *bool   `json:"raw9100"`
	StatusInterval *int    `json:"status_interval"`
	KeepConnected  *bool   `json:"keep_connected"`
	IPP            *bool   `json:"ipp"`
	IPPPort        int     `json:"ipp_port"`
	MDNS           *bool   `json:"mdns"`
	PrinterName    string  `json:"printer_name"`
	MQTTHost       string  `json:"mqtt_host"`
	MQTTPort       int     `json:"mqtt_port"`
	MQTTUser       string  `json:"mqtt_user"`
	MQTTPassword   string  `json:"mqtt_password"`
	Debug          bool    `json:"debug"`
	KeptSecret     string  `json:"kept_secret"`
}

func boolPtr(b bool) *bool { return &b }
func intPtr(i int) *int    { return &i }

// defaultOptions: Dichte 6 am JD-668BT ermittelt. Kanal 0 = per SDP suchen.
// Den Versatz muss jeder Drucker selbst bekommen (Testetikett), deshalb 0/0.
func defaultOptions() Options {
	return Options{Channel: 0, Density: 6, Speed: 2, OffsetXmm: 0, OffsetYmm: 0,
		LabelSize: "2x2", WidthMM: 50.8, HeightMM: 50.8, GapMM: 2, MarginMM: 3, Profile: profAuto, Compression: "none", Raster: rasterAuto,
		RedrawCodes: boolPtr(true), Raw9100: boolPtr(false), StatusInterval: intPtr(60), MQTTPort: 1883,
		KeepConnected: boolPtr(true), IPP: boolPtr(true), IPPPort: 631, MDNS: boolPtr(true), PrinterName: "Label Printer"}
}

func loadOptions(path string) Options {
	o := defaultOptions()
	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("No settings at %s (%v), using defaults", path, err)
		return o
	}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &o); err != nil {
			log.Fatalf("Invalid settings: %v", err)
		}
	}
	d := defaultOptions()
	if o.Compression != "zlib" {
		o.Compression = "none"
	}
	if !validSize(o.LabelSize) {
		o.LabelSize = d.LabelSize
	}
	if o.WidthMM <= 0 || o.HeightMM <= 0 {
		o.WidthMM, o.HeightMM = d.WidthMM, d.HeightMM
	}
	if o.Speed == 0 {
		o.Speed = d.Speed
	}
	if !validProfile(o.Profile) {
		o.Profile = d.Profile
	}
	if !validRaster(o.Raster) {
		o.Raster = d.Raster
	}
	if o.MQTTPort == 0 {
		o.MQTTPort = 1883
	}
	if o.IPPPort == 0 {
		o.IPPPort = d.IPPPort
	}
	if strings.TrimSpace(o.PrinterName) == "" {
		o.PrinterName = d.PrinterName
	}
	return o
}

func dots(mmv float64) int { return int(math.Round(mmv * dotsPerMM)) }

func main() {
	optsPath := flag.String("options", "/data/options.json", "path to the settings file")
	statePath := flag.String("state", "/data/state.json", "file for counter and settings")
	mac := flag.String("mac", "", "printer MAC address (overrides the setting)")
	listen := flag.String("listen", ":8099", "address for web page and REST API")
	rawAddr := flag.String("raw", ":9100", "address for raw printing (port 9100)")
	debug := flag.Bool("debug", false, "verbose log")
	simulate := flag.String("simulate", "", "development: do not print, write PNGs to this folder")
	preview := flag.String("preview", "", "render a file to PNG next to it and exit")
	printFile := flag.String("print", "", "print a file and exit (test without Home Assistant)")
	profile := flag.String("profile", "", "profile for -preview/-print (auto, fit, actual, crop)")
	noHA := flag.Bool("no-ha", false, "run without Home Assistant (local test)")
	ippAddr := flag.String("ipp", "", "address for the IPP print server (overrides ipp_port), e.g. :8631")
	noMDNS := flag.Bool("no-mdns", false, "do not announce the printer via mDNS")
	mdnsHost := flag.String("mdns-host", "label-printer", "host name for mDNS (<name>.local)")
	flag.Parse()
	log.SetFlags(log.LstdFlags)

	o := loadOptions(*optsPath)
	if *mac != "" {
		o.MAC = strings.ToUpper(*mac)
	}
	o.Debug = o.Debug || *debug
	sdpSummary = func(s string) { log.Printf("Bluetooth: printer services reported by SDP: %s", s) }
	if *profile != "" {
		o.Profile = *profile
	}

	st := openStore(*statePath, Settings{Density: o.Density, Speed: o.Speed, Profile: o.Profile, Raster: o.Raster, Size: o.LabelSize})
	labelCfg := func() LabelConfig {
		s := st.settings()
		lw, lh := sizeMM(s.Size, o.WidthMM, o.HeightMM)
		return LabelConfig{WidthMM: lw, HeightMM: lh, GapMM: o.GapMM, Density: s.Density, Speed: s.Speed,
			NoCompression: o.Compression == "none"}
	}
	layout := func() Layout {
		cfg := labelCfg()
		w, h := cfg.Dots()
		return Layout{W: w, H: h, Margin: dots(marginMM(o.MarginMM, cfg.HeightMM)), OffX: dots(o.OffsetXmm), OffY: dots(o.OffsetYmm),
			Codes: *o.RedrawCodes, Debug: o.Debug, Raster: st.settings().Raster}
	}

	if *preview != "" {
		os.Exit(runPreview(*preview, st.settings().Profile, layout()))
	}

	// Verbindung zum Drucker
	var tr Transport
	dev := Device{ID: "printer", Name: "Label Printer", MAC: o.MAC}
	switch {
	case *simulate != "":
		tr = newSimPrinter(*simulate)
	case o.MAC != "":
		tr = newRFCOMM(o.MAC, o.Channel, o.Debug, *o.KeepConnected)
	default:
		tr = &autoTransport{channel: o.Channel, debug: o.Debug, keep: *o.KeepConnected}
	}
	log.Printf("Printer: %s · label %s×%s mm, gap %s mm · density %d, speed %d · offset %+.1f/%+.1f mm · compression %s",
		tr.Name(), mm(labelCfg().WidthMM), mm(labelCfg().HeightMM), mm(o.GapMM), st.settings().Density, st.settings().Speed, o.OffsetXmm, o.OffsetYmm, o.Compression)

	q := newQueue(tr, st, labelCfg)

	if *printFile != "" {
		os.Exit(runPrint(*printFile, q, st.settings().Profile, layout()))
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		s := <-sigs
		log.Printf("received %v, shutting down", s)
		tr.Close()
		os.Exit(0)
	}()

	// Zustand an Home Assistant: bei jeder Änderung (gebündelt) und jede Minute
	events := make(chan struct{}, 1)
	q.onEvent = func() {
		select {
		case events <- struct{}{}:
		default:
		}
	}

	testLabel := func() error {
		p, err := TestLabel(layout(), labelCfg(), o.OffsetXmm, o.OffsetYmm)
		if err != nil {
			return err
		}
		q.Submit(&Job{Name: "Test label", Source: "Button", pages: []*Mono{p.Mono}})
		return nil
	}
	pressButton := func(key string) error {
		switch key {
		case "test_label":
			return testLabel()
		case "feed":
			go q.Command("Feed", cmdFeed)
		case "calibrate":
			go q.Command("Calibrate label gap", cmdCalibrate)
		default:
			return fmt.Errorf("unknown button %q", key)
		}
		return nil
	}
	cmds := Commands{
		Button: func(key string) {
			if err := pressButton(key); err != nil {
				log.Printf("Button %s: %v", key, err)
			}
		},
		Set: func(key, value string) {
			st.update(func(p *persisted) {
				switch key {
				case "density", "speed":
					var v float64
					if _, err := fmt.Sscan(value, &v); err != nil {
						return
					}
					if key == "density" {
						p.Settings.Density = min(max(int(v), 0), 15)
					} else {
						p.Settings.Speed = min(max(int(v), 1), 6)
					}
				case "profile":
					for id, name := range profileNames {
						if value == name || value == id {
							p.Settings.Profile = id
						}
					}
				case "size":
					if validSize(value) {
						p.Settings.Size = value
					}
				case "raster":
					for id, name := range rasterNames {
						if value == name || value == id {
							p.Settings.Raster = id
						}
					}
				}
			})
			log.Printf("Setting %s = %s", key, value)
			q.onEvent()
		},
		Notify: func(msg string) {
			p, err := RenderText(msg, layout())
			if err != nil {
				log.Printf("notify: %v", err)
				return
			}
			q.Submit(&Job{Name: firstLine(msg), Source: "notify", pages: []*Mono{p.Mono}, Notes: p.Notes})
		},
	}

	if (!*noHA && *simulate == "") || os.Getenv("SUPERVISOR_TOKEN") != "" {
		go func() {
			var pub Publisher
			for {
				var err error
				if pub, err = newPublisher(o, dev, cmds); err == nil {
					break
				}
				log.Printf("Cannot reach Home Assistant: %v, retrying in 30s", err)
				time.Sleep(30 * time.Second)
			}
			log.Printf("Publishing via %s", pub.Name())
			tick := time.NewTicker(time.Minute)
			for {
				if err := pub.Publish(dev, HAState{Queue: q.State(), Settings: st.settings()}); err != nil {
					log.Printf("Publishing failed: %v", err)
				}
				select {
				case <-events:
					time.Sleep(300 * time.Millisecond) // mehrere Änderungen bündeln
				case <-tick.C:
				}
			}
		}()
	}

	if *o.Raw9100 {
		go serveRaw9100(*rawAddr, q, layout, func() string { return st.settings().Profile })
	}

	srv := &Server{q: q, layout: layout, settings: st.settings, buttons: pressButton, set: cmds.Set,
		kept: &keptReceiver{secret: strings.TrimSpace(o.KeptSecret)}, logo: openLogo(filepath.Join(filepath.Dir(*statePath), "logo.png")),
		info: func() map[string]any {
			port := (*listen)[strings.LastIndex(*listen, ":")+1:]
			return map[string]any{"port": port, "raw9100": *o.Raw9100,
				"label": fmt.Sprintf("%s×%s mm", mm(labelCfg().WidthMM), mm(labelCfg().HeightMM)), "printer": tr.Name()}
		}}
	go func() {
		log.Printf("Web page and REST API on %s", *listen)
		if err := http.ListenAndServe(*listen, srv.routes()); err != nil {
			log.Fatalf("HTTP: %v", err)
		}
	}()

	if *o.IPP {
		addr := fmt.Sprintf(":%d", o.IPPPort)
		if *ippAddr != "" {
			addr = *ippAddr
		}
		webPort := (*listen)[strings.LastIndex(*listen, ":")+1:]
		seed := o.MAC
		if seed == "" {
			seed = o.PrinterName
		}
		ipps := newIPPServer(q, layout, labelCfg, o.PrinterName, seed, webPort)
		ipps.debug = o.Debug
		go func() {
			log.Printf("Print dialog (IPP) on %s, address ipp://<Home-Assistant>:%s/ipp/print", addr, addr[strings.LastIndex(addr, ":")+1:])
			if err := http.ListenAndServe(addr, ipps); err != nil {
				log.Printf("IPP not available: %v", err)
			}
		}()
		if *o.MDNS && !*noMDNS {
			port := o.IPPPort
			if *ippAddr != "" {
				port, _ = strconv.Atoi((*ippAddr)[strings.LastIndex(*ippAddr, ":")+1:])
			}
			go func() {
				time.Sleep(time.Second)
				if _, err := announceIPP(o.PrinterName, *mdnsHost, port, ipps.uuid, "http://"+*mdnsHost+".local:"+webPort+"/"); err != nil {
					log.Printf("mDNS: %v, add the printer by hand with its IPP address", err)
				}
			}()
		}
	}

	interval := time.Duration(*o.StatusInterval) * time.Second
	if !*o.KeepConnected && interval > 0 && interval < 30*time.Minute {
		// Ohne gehaltene Verbindung kostet jede Abfrage einen Verbindungsaufbau – das
		// Bluetooth-Modul verträgt nur einige hundert davon
		log.Printf("Status check without a kept connection: every 30 min instead of every %v", interval)
		interval = 30 * time.Minute
	}
	log.Printf("Bluetooth connection %s, status check every %v", map[bool]string{true: "kept open", false: "only when needed"}[*o.KeepConnected], interval)
	q.Run(interval)
}

// runPreview rastert eine Datei und schreibt die Seiten als PNG (Test, Kalibrierung).
func runPreview(path, profile string, lay Layout) int {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Print(err)
		return 1
	}
	pages, err := RenderDocument(data, profile, lay)
	if err != nil {
		log.Print(err)
		return 1
	}
	for i, p := range pages {
		out := strings.TrimSuffix(path, filepath.Ext(path)) + fmt.Sprintf("-etikett-%d.png", i+1)
		f, err := os.Create(out)
		if err != nil {
			log.Print(err)
			return 1
		}
		png.Encode(f, p.Mono.Image())
		f.Close()
		log.Printf("Page %d → %s (%s)", i+1, out, strings.Join(p.Notes, ", "))
	}
	return 0
}

// runPrint druckt eine Datei direkt (ohne Warteschlange) und meldet die Dauer.
func runPrint(path string, q *Queue, profile string, lay Layout) int {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Print(err)
		return 1
	}
	var pages []*Page
	if strings.HasSuffix(strings.ToLower(path), ".txt") {
		var p *Page
		p, err = RenderText(string(data), lay)
		pages = []*Page{p}
	} else {
		pages, err = RenderDocument(data, profile, lay)
	}
	if err != nil {
		log.Print(err)
		return 1
	}
	j := &Job{Name: filepath.Base(path), Source: "Command line"}
	for _, p := range pages {
		j.pages = append(j.pages, p.Mono)
		log.Printf("Page: %s", strings.Join(p.Notes, ", "))
	}
	q.Submit(j)
	q.mu.Lock()
	q.pending = q.pending[1:]
	q.mu.Unlock()
	q.process(j)
	if j.State != jsDone {
		log.Printf("Error: %s", j.Error)
		return 1
	}
	return 0
}
