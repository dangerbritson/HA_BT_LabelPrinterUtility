package main

import (
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// Der Drucker meldet sich als „JD-668BT_XXXX“ (klassisch, mit seriellem Port) und
// zusätzlich als „JD-668BT_XXXX_BLE“. Gesucht wird nur der klassische Eintrag.
const sppUUID = "00001101-0000-1000-8000-00805f9b34fb"

type foundPrinter struct{ MAC, Name string }

// isJadensName: „JD-…“ oder „JADENS…“, aber nicht der BLE-Zwilling „…_BLE“.
func isJadensName(n string) bool {
	u := strings.ToUpper(strings.TrimSpace(n))
	if strings.HasSuffix(u, "_BLE") || strings.HasSuffix(u, "-BLE") {
		return false
	}
	return strings.HasPrefix(u, "JD-") || strings.HasPrefix(u, "JD_") || strings.Contains(u, "JADENS") ||
		strings.Contains(u, "KNAON") || strings.HasPrefix(u, "Y41")
}

// isPrinterClass: Bluetooth-Geräteklasse „Imaging / Printer“ (Hauptklasse 6, Bit 7).
func isPrinterClass(c uint32) bool { return (c>>8)&0x1f == 6 && c&0x80 != 0 }

// knownPrinters liest die BlueZ bereits bekannten Geräte.
func knownPrinters(conn *dbus.Conn) ([]foundPrinter, []dbus.ObjectPath, error) {
	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	err := conn.Object("org.bluez", "/").Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objs)
	if err != nil {
		return nil, nil, err
	}
	var out []foundPrinter
	var adapters []dbus.ObjectPath
	for path, ifs := range objs {
		if _, ok := ifs["org.bluez.Adapter1"]; ok {
			adapters = append(adapters, path)
		}
		dev, ok := ifs["org.bluez.Device1"]
		if !ok {
			continue
		}
		name, _ := dev["Name"].Value().(string)
		if name == "" {
			name, _ = dev["Alias"].Value().(string)
		}
		addr, _ := dev["Address"].Value().(string)
		uuids, _ := dev["UUIDs"].Value().([]string)
		hasSPP := false
		for _, u := range uuids {
			hasSPP = hasSPP || strings.EqualFold(u, sppUUID)
		}
		class, _ := dev["Class"].Value().(uint32)
		byName := isJadensName(name) && (hasSPP || len(uuids) == 0)
		byClass := hasSPP && isPrinterClass(class) && !strings.HasSuffix(strings.ToUpper(name), "_BLE")
		if byName {
			out = append([]foundPrinter{{MAC: addr, Name: name}}, out...) // JADENS-Namen zuerst
		} else if byClass {
			out = append(out, foundPrinter{MAC: addr, Name: name})
		}
	}
	return out, adapters, nil
}

// discoverPrinter sucht einen JADENS-Drucker: erst unter den bekannten Geräten,
// sonst 15 s lang klassische Bluetooth-Suche.
func discoverPrinter() (foundPrinter, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return foundPrinter{}, err
	}
	defer conn.Close()
	found, adapters, err := knownPrinters(conn)
	if err != nil {
		return foundPrinter{}, err
	}
	if len(found) > 0 {
		return found[0], nil
	}
	if len(adapters) == 0 {
		return foundPrinter{}, errors.New("no Bluetooth adapter found")
	}
	ad := conn.Object("org.bluez", adapters[0])
	ad.Call("org.bluez.Adapter1.SetDiscoveryFilter", 0, map[string]dbus.Variant{"Transport": dbus.MakeVariant("bredr")})
	if call := ad.Call("org.bluez.Adapter1.StartDiscovery", 0); call.Err != nil {
		log.Printf("Bluetooth search: %v", call.Err)
	}
	time.Sleep(15 * time.Second)
	ad.Call("org.bluez.Adapter1.StopDiscovery", 0)
	found, _, err = knownPrinters(conn)
	if err != nil {
		return foundPrinter{}, err
	}
	if len(found) == 0 {
		return foundPrinter{}, errors.New("no printer found (is it on and in range? otherwise enter its MAC address in the settings)")
	}
	return found[0], nil
}

// autoTransport sucht den Drucker beim ersten Gebrauch, wenn keine MAC eingetragen ist.
type autoTransport struct {
	channel int
	debug   bool
	keep    bool
	onFound func(foundPrinter)

	mu      sync.Mutex
	inner   *rfcommPrinter
	lastTry time.Time
	lastErr error
}

func (a *autoTransport) get() (*rfcommPrinter, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inner != nil {
		return a.inner, nil
	}
	if time.Since(a.lastTry) < time.Minute && a.lastErr != nil {
		return nil, a.lastErr
	}
	a.lastTry = time.Now()
	log.Printf("Searching for a printer over Bluetooth …")
	f, err := discoverPrinter()
	if err != nil {
		a.lastErr = err
		log.Printf("Printer search: %v", err)
		return nil, err
	}
	log.Printf("Found: %s (%s)", f.Name, f.MAC)
	a.inner = newRFCOMM(f.MAC, a.channel, a.debug, a.keep)
	if a.onFound != nil {
		go a.onFound(f)
	}
	return a.inner, nil
}

func (a *autoTransport) Name() string {
	if a.inner != nil {
		return a.inner.Name()
	}
	return "Bluetooth (automatic search)"
}

func (a *autoTransport) Print(job []byte) error {
	p, err := a.get()
	if err != nil {
		return err
	}
	return p.Print(job)
}

func (a *autoTransport) Send(cmd []byte) error {
	p, err := a.get()
	if err != nil {
		return err
	}
	return p.Send(cmd)
}

func (a *autoTransport) Status() (byte, error) {
	p, err := a.get()
	if err != nil {
		return 0, err
	}
	return p.Status()
}

func (a *autoTransport) Connections() int {
	a.mu.Lock()
	in := a.inner
	a.mu.Unlock()
	if in == nil {
		return 0
	}
	return in.Connections()
}

func (a *autoTransport) Close() {
	if a.inner != nil {
		a.inner.Close()
	}
}

// bluezDevice liest den Zustand des Druckers aus BlueZ (für Diagnose und um hängende
// Verbindungsreste zu lösen).
type bluezState struct {
	Known, Connected, Paired bool
	Path                     dbus.ObjectPath
}

func bluezDevice(mac string) (bluezState, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return bluezState{}, err
	}
	defer conn.Close()
	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object("org.bluez", "/").Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objs); err != nil {
		return bluezState{}, err
	}
	for path, ifs := range objs {
		dev, ok := ifs["org.bluez.Device1"]
		if !ok {
			continue
		}
		if addr, _ := dev["Address"].Value().(string); !strings.EqualFold(addr, mac) {
			continue
		}
		st := bluezState{Known: true, Path: path}
		st.Connected, _ = dev["Connected"].Value().(bool)
		st.Paired, _ = dev["Paired"].Value().(bool)
		return st, nil
	}
	return bluezState{}, nil
}

// bluezDisconnect trennt eine hängende Verbindung zum Gerät.
func bluezDisconnect(path dbus.ObjectPath) error {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Object("org.bluez", path).Call("org.bluez.Device1.Disconnect", 0).Err
}
