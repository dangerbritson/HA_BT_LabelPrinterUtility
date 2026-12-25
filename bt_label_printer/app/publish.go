package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Device ist der Drucker als Gerät in Home Assistant.
type Device struct {
	ID   string // MAC ohne Doppelpunkte, klein
	MAC  string
	Name string
}

const entityPrefix = "bt_label_printer" // sensor.bt_label_printer_status etc.

type sensorDef struct {
	Key, Name, Unit, DeviceClass, StateClass, Icon, Category string
	Options                                                  []string
}

// Schlüssel bleiben fest (Entitäts-IDs), nur die Anzeigenamen dürfen sich ändern.
var sensors = []sensorDef{
	{Key: "status", Name: "Status", DeviceClass: "enum", Icon: "mdi:printer-pos", Options: statusOptions},
	{Key: "queue", Name: "Queue", Unit: "jobs", StateClass: "measurement", Icon: "mdi:tray-full"},
	{Key: "labels_printed", Name: "Printed labels", Unit: "Labels", StateClass: "total_increasing", Icon: "mdi:counter"},
	{Key: "last_job", Name: "Last job", Icon: "mdi:file-document-outline", Category: "diagnostic"},
	{Key: "connections", Name: "Bluetooth connections", Unit: "connections", StateClass: "total_increasing", Icon: "mdi:bluetooth-connect", Category: "diagnostic"},
}

type buttonDef struct{ Key, Name, Icon string }

var buttons = []buttonDef{
	{"test_label", "Print test label", "mdi:label-outline"},
	{"feed", "Feed", "mdi:arrow-down-bold-box-outline"},
	{"calibrate", "Calibrate label gap", "mdi:ruler"},
}

type numberDef struct {
	Key, Name, Icon string
	Min, Max        int
}

var numbers = []numberDef{
	{"density", "Print density", "mdi:contrast-box", 0, 15},
	{"speed", "Print speed", "mdi:speedometer", 1, 6},
}

// Commands verbindet Home Assistant mit dem Add-on.
type Commands struct {
	Button func(key string)
	Set    func(key, value string)
	Notify func(msg string)
}

// HAState ist der Zustand, der an Home Assistant geht.
type HAState struct {
	Queue    QueueState
	Settings Settings
}

func flatState(s HAState) map[string]any {
	return map[string]any{
		"status":         s.Queue.Status,
		"connected":      onOff(s.Queue.Connected),
		"queue":          s.Queue.Waiting,
		"labels_printed": s.Queue.Labels,
		"last_job":       s.Queue.LastJob,
		"connections":    s.Queue.Conns,
		"density":        s.Settings.Density,
		"speed":          s.Settings.Speed,
		"profile":        profileNames[s.Settings.Profile],
		"raster":         rasterNames[s.Settings.Raster],
	}
}

func onOff(b bool) string {
	if b {
		return "an"
	}
	return "off"
}

// Publisher stellt den Zustand in Home Assistant bereit.
type Publisher interface {
	Publish(d Device, s HAState) error
	Name() string
}

const (
	baseTopic     = entityPrefix
	statusTopic   = baseTopic + "/status" // Add-on online/offline (Last Will)
	haStatusTopic = "homeassistant/status"
)

func stateTopic(d Device) string { return baseTopic + "/" + d.ID + "/state" }
func cmdTopic(d Device, what string) string {
	return baseTopic + "/" + d.ID + "/" + what
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

var supervisorURL = func() string {
	if u := os.Getenv("BT_LABEL_SUPERVISOR_URL"); u != "" {
		return u
	}
	return "http://supervisor"
}()

func supervisorGet(path string, out any) error {
	token := os.Getenv("SUPERVISOR_TOKEN")
	if token == "" {
		return errors.New("SUPERVISOR_TOKEN not set")
	}
	req, _ := http.NewRequest("GET", supervisorURL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("supervisor %s: HTTP %d %s", path, resp.StatusCode, bytes.TrimSpace(body))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---------------------------------------------------------------- MQTT

type mqttCfg struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	SSL      bool   `json:"ssl"`
}

func mqttConfig(o Options) (mqttCfg, error) {
	if o.MQTTHost != "" {
		return mqttCfg{Host: o.MQTTHost, Port: o.MQTTPort, Username: o.MQTTUser, Password: o.MQTTPassword}, nil
	}
	var resp struct {
		Data mqttCfg `json:"data"`
	}
	if err := supervisorGet("/services/mqtt", &resp); err != nil {
		return mqttCfg{}, err
	}
	if resp.Data.Host == "" {
		return mqttCfg{}, errors.New("MQTT service returned no host")
	}
	return resp.Data, nil
}

type mqttPublisher struct {
	client mqtt.Client
	broker string
	dev    Device

	mu        sync.Mutex
	announced bool
}

func newMQTTPublisher(cfg mqttCfg, dev Device, cmds Commands) (*mqttPublisher, error) {
	scheme := "tcp"
	if cfg.SSL {
		scheme = "ssl"
	}
	broker := fmt.Sprintf("%s://%s:%d", scheme, cfg.Host, cfg.Port)
	p := &mqttPublisher{broker: broker, dev: dev}

	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID("bt-label-printer-addon-"+dev.ID).
		SetUsername(cfg.Username).
		SetPassword(cfg.Password).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(10*time.Second).
		SetWill(statusTopic, "offline", 1, true)
	opts.OnConnect = func(c mqtt.Client) {
		log.Printf("MQTT connected (%s)", broker)
		c.Publish(statusTopic, 1, true, "online")
		p.announce()
		c.Subscribe(haStatusTopic, 1, func(_ mqtt.Client, m mqtt.Message) {
			if string(m.Payload()) == "online" {
				p.announce()
			}
		})
		// Befehle aus HA – „retained“ ignorieren, sonst würden alte Befehle wiederholt
		handle := func(f func(payload string)) mqtt.MessageHandler {
			return func(_ mqtt.Client, m mqtt.Message) {
				if !m.Retained() {
					f(string(m.Payload()))
				}
			}
		}
		c.Subscribe(cmdTopic(dev, "button"), 1, handle(func(v string) {
			if cmds.Button != nil {
				cmds.Button(strings.TrimSpace(v))
			}
		}))
		for _, key := range []string{"density", "speed", "profile", "raster"} {
			k := key
			c.Subscribe(cmdTopic(dev, "set/"+k), 1, handle(func(v string) {
				if cmds.Set != nil {
					cmds.Set(k, strings.TrimSpace(v))
				}
			}))
		}
		c.Subscribe(cmdTopic(dev, "notify"), 1, handle(func(v string) {
			if cmds.Notify != nil {
				cmds.Notify(v)
			}
		}))
	}
	opts.OnConnectionLost = func(_ mqtt.Client, err error) {
		log.Printf("MQTT connection lost: %v", err)
	}
	p.client = mqtt.NewClient(opts)
	t := p.client.Connect()
	if !t.WaitTimeout(15 * time.Second) {
		log.Printf("MQTT not connected yet, retrying in the background")
	} else if t.Error() != nil {
		return nil, t.Error()
	}
	return p, nil
}

func (p *mqttPublisher) Name() string { return "MQTT " + p.broker }

// discoveryConfigs liefert Topic → Discovery-Konfiguration für alle Entitäten.
func discoveryConfigs(d Device) map[string]map[string]any {
	device := map[string]any{
		"identifiers":  []string{entityPrefix + "_" + d.ID},
		"name":         d.Name,
		"manufacturer": "JADENS",
		"model":        "4×6-Thermodrucker (TSPL, Bluetooth)",
	}
	if d.MAC != "" {
		device["connections"] = [][]string{{"bluetooth", strings.ToLower(d.MAC)}}
	}
	availability := []map[string]string{{"topic": statusTopic}}
	base := func(key, name, entity string) map[string]any {
		return map[string]any{
			"name":              name,
			"unique_id":         entityPrefix + "_" + d.ID + "_" + key,
			"default_entity_id": entity,
			"availability":      availability,
			"device":            device,
		}
	}
	id := func(domain, key string) string { return domain + "." + entityPrefix + "_" + key }
	topic := func(domain, key string) string {
		return fmt.Sprintf("homeassistant/%s/%s_%s/%s/config", domain, entityPrefix, d.ID, key)
	}
	out := map[string]map[string]any{}
	for _, s := range sensors {
		cfg := base(s.Key, s.Name, id("sensor", s.Key))
		cfg["state_topic"] = stateTopic(d)
		cfg["value_template"] = "{{ value_json." + s.Key + " }}"
		if s.Unit != "" {
			cfg["unit_of_measurement"] = s.Unit
		}
		if len(s.Options) > 0 {
			cfg["options"] = s.Options
		}
		for k, val := range map[string]string{"device_class": s.DeviceClass, "state_class": s.StateClass, "icon": s.Icon, "entity_category": s.Category} {
			if val != "" {
				cfg[k] = val
			}
		}
		out[topic("sensor", s.Key)] = cfg
	}
	conn := base("connected", "Bluetooth connection", id("binary_sensor", "connected"))
	conn["state_topic"] = stateTopic(d)
	conn["value_template"] = "{{ value_json.connected }}"
	conn["payload_on"], conn["payload_off"] = "an", "off"
	conn["device_class"] = "connectivity"
	conn["entity_category"] = "diagnostic"
	out[topic("binary_sensor", "connected")] = conn
	for _, b := range buttons {
		cfg := base(b.Key, b.Name, id("button", b.Key))
		cfg["command_topic"] = cmdTopic(d, "button")
		cfg["payload_press"] = b.Key
		cfg["icon"] = b.Icon
		out[topic("button", b.Key)] = cfg
	}
	for _, n := range numbers {
		cfg := base(n.Key, n.Name, id("number", n.Key))
		cfg["state_topic"] = stateTopic(d)
		cfg["value_template"] = "{{ value_json." + n.Key + " }}"
		cfg["command_topic"] = cmdTopic(d, "set/"+n.Key)
		cfg["min"], cfg["max"], cfg["step"], cfg["mode"] = n.Min, n.Max, 1, "box"
		cfg["icon"] = n.Icon
		cfg["entity_category"] = "config"
		out[topic("number", n.Key)] = cfg
	}
	sel := base("profile", "Default profile", id("select", "profile"))
	sel["state_topic"] = stateTopic(d)
	sel["value_template"] = "{{ value_json.profile }}"
	sel["command_topic"] = cmdTopic(d, "set/profile")
	var opts []string
	for _, p := range profiles {
		opts = append(opts, profileNames[p])
	}
	sel["options"] = opts
	sel["icon"] = "mdi:crop"
	sel["entity_category"] = "config"
	out[topic("select", "profile")] = sel
	rs := base("raster", "Raster mode", id("select", "raster"))
	rs["state_topic"] = stateTopic(d)
	rs["value_template"] = "{{ value_json.raster }}"
	rs["command_topic"] = cmdTopic(d, "set/raster")
	var ropts []string
	for _, m := range rasterModes {
		ropts = append(ropts, rasterNames[m])
	}
	rs["options"] = ropts
	rs["icon"] = "mdi:checkerboard"
	rs["entity_category"] = "config"
	out[topic("select", "raster")] = rs
	nt := base("print", "Print label", id("notify", "print"))
	nt["command_topic"] = cmdTopic(d, "notify")
	nt["icon"] = "mdi:label-variant-outline"
	out[topic("notify", "print")] = nt
	return out
}

func (p *mqttPublisher) announce() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for topic, cfg := range discoveryConfigs(p.dev) {
		b, _ := json.Marshal(cfg)
		p.client.Publish(topic, 1, true, b)
	}
	p.announced = true
}

func (p *mqttPublisher) Publish(d Device, s HAState) error {
	b, _ := json.Marshal(flatState(s))
	t := p.client.Publish(stateTopic(d), 1, true, b)
	if !t.WaitTimeout(10 * time.Second) {
		return errors.New("MQTT Publish Timeout")
	}
	return t.Error()
}

// ---------------------------------------------------------------- REST

// restPublisher legt nur Sensoren an; Tasten, Einstellungen und notify gibt es ohne MQTT nicht.
type restPublisher struct{ token string }

func newRESTPublisher() (*restPublisher, error) {
	token := os.Getenv("SUPERVISOR_TOKEN")
	if token == "" {
		return nil, errors.New("SUPERVISOR_TOKEN not set")
	}
	return &restPublisher{token: token}, nil
}

func (p *restPublisher) Name() string { return "Home Assistant REST API (sensors only)" }

func (p *restPublisher) post(entity string, body any) error {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", supervisorURL+"/core/api/states/"+entity, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return fmt.Errorf("%s: HTTP %d", entity, resp.StatusCode)
	}
	return nil
}

func (p *restPublisher) Publish(d Device, s HAState) error {
	vals := flatState(s)
	for _, sd := range sensors {
		attrs := map[string]any{"friendly_name": d.Name + " " + sd.Name}
		for k, val := range map[string]string{"unit_of_measurement": sd.Unit, "state_class": sd.StateClass, "icon": sd.Icon} {
			if val != "" {
				attrs[k] = val
			}
		}
		if err := p.post("sensor."+entityPrefix+"_"+sd.Key, map[string]any{"state": vals[sd.Key], "attributes": attrs}); err != nil {
			return err
		}
	}
	return p.post("binary_sensor."+entityPrefix+"_connected", map[string]any{
		"state":      map[bool]string{true: "on", false: "off"}[s.Queue.Connected],
		"attributes": map[string]any{"friendly_name": d.Name + " Bluetooth-Verbindung", "device_class": "connectivity"},
	})
}

func newPublisher(o Options, dev Device, cmds Commands) (Publisher, error) {
	cfg, err := mqttConfig(o)
	if err == nil {
		p, err := newMQTTPublisher(cfg, dev, cmds)
		if err == nil {
			return p, nil
		}
		log.Printf("MQTT not usable: %v, using REST API", err)
	} else {
		log.Printf("No MQTT (%v), using REST API", err)
	}
	return newRESTPublisher()
}
