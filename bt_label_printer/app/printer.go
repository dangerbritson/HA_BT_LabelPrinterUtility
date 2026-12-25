package main

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Transport ist die Verbindung zum Drucker (Bluetooth oder Simulator).
type Transport interface {
	// Print sendet einen Auftrag und wartet, bis der Drucker ihn bestätigt hat.
	Print(job []byte) error
	// Send sendet Befehle ohne auf eine Bestätigung zu warten (Vorschub usw.).
	Send(cmd []byte) error
	// Status fragt das Statusbyte ab.
	Status() (byte, error)
	Close()
	Name() string
}

// connCounter: Transporte, die ihre Verbindungsaufbauten zählen (Diagnose-Sensor).
type connCounter interface{ Connections() int }

var errNoAck = errors.New("printer did not confirm the job")

// errNoStatus: the command was sent, but this printer does not answer status queries.
var errNoStatus = errors.New("printer does not report its status")

// errPrinterOff: keine Bluetooth-Antwort. Beim JD-668BT heißt das fast immer: ausgeschaltet
// (der Knopf leuchtet nicht). Er schaltet sich nach dem Einstecken nicht selbst ein, und
// ein kurzer Druck auf den Knopf lässt ihn nur kurz anlaufen – zum Einschalten 2 s halten.
var errPrinterOff = errors.New("printer is not responding. Is it switched off? Hold its button for 2 seconds to turn it on")

// connectTimeout baut eine Verbindung nicht blockierend mit Zeitlimit auf und lässt den
// Socket danach blockierend zurück. Unterbrechungen (EINTR) durch Signale der
// Go-Laufzeit werden abgewartet statt als Fehler gewertet – sonst meldete die
// Kanalsuche gelegentlich „interrupted system call“ und riet Kanal 2.
func connectTimeout(fd int, sa unix.Sockaddr, timeout time.Duration) error {
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return err
	}
	unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags|unix.O_NONBLOCK)
	defer unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags&^unix.O_NONBLOCK)
	err = unix.Connect(fd, sa)
	for err == unix.EINTR {
		err = unix.Connect(fd, sa) // erneut: liefert EALREADY/EINPROGRESS oder das Ergebnis
	}
	switch err {
	case nil, unix.EISCONN:
		return nil
	case unix.EINPROGRESS, unix.EALREADY:
	default:
		if e, ok := err.(unix.Errno); ok && offErrno(e) {
			return errPrinterOff
		}
		if err == unix.ETIMEDOUT {
			return errNoConnect
		}
		return err
	}
	deadline := time.Now().Add(timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return errNoConnect
		}
		pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		n, err := unix.Poll(pfd, int(left.Milliseconds())+1)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			continue // Zeit abgelaufen – oben erkannt
		}
		break
	}
	soErr, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
	if err != nil {
		return err
	}
	if soErr != 0 {
		if offErrno(unix.Errno(soErr)) {
			return errPrinterOff
		}
		if unix.Errno(soErr) == unix.ETIMEDOUT {
			return errNoConnect
		}
		return unix.Errno(soErr)
	}
	return nil
}

// writeRetry schreibt und wiederholt bei Unterbrechung durch ein Signal.
func writeRetry(fd int, b []byte) (int, error) {
	for {
		n, err := unix.Write(fd, b)
		if err != unix.EINTR {
			return n, err
		}
	}
}

// readRetry liest und wiederholt bei Unterbrechung durch ein Signal.
func readRetry(fd int, b []byte) (int, error) {
	for {
		n, err := unix.Read(fd, b)
		if err != unix.EINTR {
			return n, err
		}
	}
}

// errNoConnect: Der Drucker meldet sich per Funk, die Verbindung kommt aber nicht zustande
// (am 22.12. morgens so gesehen: „connection timed out“ statt „host is down“). Das ist
// kein ausgeschalteter Drucker und wird deshalb getrennt gemeldet.
var errNoConnect = errors.New("printer is visible but the connection timed out")

// offErrno: Das Gerät meldet sich per Funk gar nicht – ausgeschaltet oder außer Reichweite.
func offErrno(e unix.Errno) bool {
	return e == unix.EHOSTDOWN || e == unix.EHOSTUNREACH
}

// unreachable: aus oder keine Verbindung – in beiden Fällen später erneut versuchen.
func unreachable(err error) bool {
	return errors.Is(err, errPrinterOff) || errors.Is(err, errNoConnect)
}

// ------------------------------------------------------------ Bluetooth RFCOMM

// rfcommPrinter spricht den Drucker über klassisches Bluetooth (SPP, RFCOMM) an.
// Koppeln ist nicht nötig. Die Verbindung wird bei Bedarf aufgebaut und nach
// kurzer Leerlaufzeit wieder getrennt, damit Handy-Apps den Drucker auch nutzen können.
type rfcommPrinter struct {
	mac     string
	channel int
	debug   bool
	idle    time.Duration
	keep    bool // Verbindung offen halten statt nach Leerlauf zu trennen

	mu         sync.Mutex
	fd         int
	lastUse    time.Time
	needFlush  int  // so viele Bytes erwartet der Drucker noch von einem abgebrochenen BITMAP
	fallback   bool // Kanal 2 ist nur geraten (SDP fehlgeschlagen) – beim nächsten Fehler neu suchen
	auto       bool // Kanal kommt per SDP (nicht vom Nutzer) – nach Verbindungsfehlern neu erfragen
	lastSDPErr error
	lastHeal   time.Time // letzter Versuch, einen hängenden Verbindungsrest zu lösen
	conns      int       // erfolgreiche Verbindungsaufbauten seit dem Start
	replies    bool      // the printer has answered at least once (some, like the KNAON Y41BT, never do)
	timer      *time.Timer
}

// newRFCOMM: keep = Verbindung dauerhaft halten. Hintergrund: Das Bluetooth-Modul des
// JD-668BT stürzte zweimal nach rund 500 Verbindungsaufbauten ab (488 bzw. 507), als das
// Add-on noch jede Minute neu verbunden und nach 15 s Leerlauf getrennt hat. Der Drucker
// lief weiter, nur Aus- und Einschalten brachte das Bluetooth zurück.
func newRFCOMM(mac string, channel int, debug, keep bool) *rfcommPrinter {
	return &rfcommPrinter{mac: strings.ToUpper(mac), channel: channel, auto: channel == 0, debug: debug, keep: keep, fd: -1, idle: 15 * time.Second}
}

// Connections liefert die Zahl der Verbindungsaufbauten seit dem Start.
func (p *rfcommPrinter) Connections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns
}

func (p *rfcommPrinter) Name() string {
	if p.channel == 0 {
		return fmt.Sprintf("Bluetooth %s (channel automatic)", p.mac)
	}
	return fmt.Sprintf("Bluetooth %s channel %d", p.mac, p.channel)
}

// resolveChannel ermittelt den RFCOMM-Kanal per SDP, falls keiner eingestellt ist.
// Klappt das nicht, wird Kanal 2 versucht (JD-668BT/268BT).
func (p *rfcommPrinter) resolveChannel() {
	if p.channel != 0 {
		return
	}
	ch, err := lookupSerialChannel(p.mac)
	if unreachable(err) {
		// aus oder keine Verbindung: nicht raten, später erneut fragen
		p.lastSDPErr = err
		return
	}
	if err != nil {
		log.Printf("Bluetooth: channel search via SDP failed (%v), trying channel 2", err)
		p.fallback = true
		ch = 2
	} else {
		log.Printf("Bluetooth: serial port on RFCOMM channel %d (via SDP)", ch)
	}
	p.channel = ch
}

func parseMAC(s string) ([6]byte, error) {
	var a [6]byte
	parts := strings.Split(s, ":")
	if len(parts) != 6 {
		return a, fmt.Errorf("invalid MAC address %q", s)
	}
	for i, h := range parts {
		v, err := strconv.ParseUint(h, 16, 8)
		if err != nil {
			return a, fmt.Errorf("invalid MAC address %q", s)
		}
		a[5-i] = byte(v) // BlueZ erwartet die Adresse in umgekehrter Reihenfolge
	}
	return a, nil
}

// connect baut die RFCOMM-Verbindung mit Zeitlimit auf. Aufruf nur mit p.mu.
func (p *rfcommPrinter) connect() error {
	if p.fd >= 0 {
		return nil
	}
	addr, err := parseMAC(p.mac)
	if err != nil {
		return err
	}
	p.resolveChannel()
	if p.channel == 0 {
		p.heal(p.lastSDPErr)
		return p.lastSDPErr // Drucker antwortet nicht einmal auf SDP
	}
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, unix.BTPROTO_RFCOMM)
	if err != nil {
		return fmt.Errorf("Bluetooth socket: %w (is the app running with host_network?)", err)
	}
	if err := connectTimeout(fd, &unix.SockaddrRFCOMM{Addr: addr, Channel: uint8(p.channel)}, 10*time.Second); err != nil {
		unix.Close(fd)
		ch := p.channel
		p.retryChannel() // Kanal kann sich nach dem Einschalten geändert haben
		if unreachable(err) {
			p.heal(err)
			return err
		}
		return fmt.Errorf("connecting to %s channel %d: %w", p.mac, ch, err)
	}
	// ab hier blockierend mit Zeitlimits
	tv := unix.Timeval{Sec: 30}
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv)
	p.fd = fd
	p.conns++
	if p.debug || p.keep {
		log.Printf("Bluetooth: connected to %s (connection no. %d since start)", p.mac, p.conns)
	}
	if p.needFlush > 0 {
		p.flush()
	}
	return nil
}

// flush: Ein abgebrochenes BITMAP lässt den Drucker auf die restlichen Bytes warten,
// er reagiert dann auf nichts mehr. Füllbytes plus CLS beenden das, ohne zu drucken.
func (p *rfcommPrinter) flush() {
	log.Printf("Bluetooth: flushing %d bytes of an aborted job", p.needFlush)
	fill := make([]byte, p.needFlush)
	for i := range fill {
		fill[i] = 0xff
	}
	if err := p.writeAll(append(fill, cmdClear...)); err != nil {
		log.Printf("Bluetooth: flush failed: %v", err)
		return
	}
	p.needFlush = 0
	p.drain()
}

// heal: Kommt keine Verbindung zustande, obwohl der Drucker per Funk da ist, kann auf dem
// HA-Rechner ein halb offener Verbindungsrest hängen (BlueZ meldet „verbunden“, aber nichts
// geht durch). Dann wird er getrennt – höchstens alle 5 Minuten.
func (p *rfcommPrinter) heal(cause error) {
	if !errors.Is(cause, errNoConnect) || time.Since(p.lastHeal) < 5*time.Minute {
		return
	}
	p.lastHeal = time.Now()
	st, err := bluezDevice(p.mac)
	if err != nil {
		log.Printf("Bluetooth: cannot query BlueZ: %v", err)
		return
	}
	log.Printf("Bluetooth: BlueZ knows the printer: %v, connected: %v, paired: %v", st.Known, st.Connected, st.Paired)
	if st.Connected {
		if err := bluezDisconnect(st.Path); err != nil {
			log.Printf("Bluetooth: disconnect failed: %v", err)
			return
		}
		log.Printf("Bluetooth: dropped a stuck connection, will reconnect next time")
	}
}

// retryChannel: Beim nächsten Versuch den Kanal wieder per SDP erfragen. Der JD-668BT
// vergibt seinen seriellen Kanal wechselnd (gesehen: mal 1, mal 2) – nach Aus- und
// Einschalten stimmt ein gemerkter Kanal womöglich nicht mehr.
func (p *rfcommPrinter) retryChannel() {
	if p.fallback || p.auto {
		p.channel, p.fallback = 0, false
	}
}

func (p *rfcommPrinter) disconnect() {
	if p.fd >= 0 {
		unix.Close(p.fd)
		p.fd = -1
		if p.debug {
			log.Printf("Bluetooth: disconnected")
		}
	}
}

// writeAll schreibt alles in Blöcken.
func (p *rfcommPrinter) writeAll(b []byte) error {
	_, err := p.writeCount(b)
	return err
}

func (p *rfcommPrinter) writeCount(b []byte) (int, error) {
	done := 0
	for done < len(b) {
		end := min(done+1024, len(b))
		n, err := unix.Write(p.fd, b[done:end])
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return done, err
		}
		done += n
	}
	return done, nil
}

// readUntil liest, bis want vorkommt (oder bei want == nil mindestens ein Byte da ist).
func (p *rfcommPrinter) readUntil(want []byte, timeout time.Duration) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	var got []byte
	buf := make([]byte, 256)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return got, errNoAck
		}
		pfd := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}}
		n, err := unix.Poll(pfd, int(left.Milliseconds())+1)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return got, err
		}
		if n == 0 {
			continue
		}
		r, err := readRetry(p.fd, buf)
		if err != nil || r == 0 {
			if err == nil {
				err = io.EOF
			}
			return got, err
		}
		got = append(got, buf[:r]...)
		if want == nil || bytes.Contains(got, want) {
			return got, nil
		}
	}
}

// drain verwirft noch anstehende Antworten (z. B. Status nach ENDRECEIVE).
func (p *rfcommPrinter) drain() {
	p.readUntil([]byte{0xff, 0xfe, 0xfd}, 150*time.Millisecond)
}

// use markiert die Verbindung als benutzt und plant das automatische Trennen.
func (p *rfcommPrinter) use() {
	p.lastUse = time.Now()
	if p.keep {
		return // Verbindung bleibt offen
	}
	if p.timer == nil {
		p.timer = time.AfterFunc(p.idle, p.idleCheck)
	} else {
		p.timer.Reset(p.idle)
	}
}

func (p *rfcommPrinter) idleCheck() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.lastUse) >= p.idle {
		p.disconnect()
	}
}

// withConn führt f mit bestehender Verbindung aus; bei Fehlern wird getrennt,
// damit der nächste Versuch frisch verbindet.
func (p *rfcommPrinter) withConn(f func() error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.connect(); err != nil {
		return err
	}
	defer p.use()
	if err := f(); err != nil {
		p.disconnect()
		return err
	}
	return nil
}

func (p *rfcommPrinter) Print(job []byte) error {
	return p.withConn(func() error {
		p.drain()
		start := time.Now()
		n, err := p.writeCount(job)
		if err != nil {
			if end := bitmapPayloadEnd(job); n < end {
				p.needFlush = end - n
			}
			return fmt.Errorf("sending stopped after %d of %d bytes: %w", n, len(job), err)
		}
		wait := 60 * time.Second
		if !p.replies {
			wait = 5 * time.Second
		}
		resp, err := p.readUntil(endReceive, wait)
		if p.debug {
			log.Printf("Bluetooth: sent %d bytes in %.1fs, reply %q", len(job), time.Since(start).Seconds(), resp)
		}
		if errors.Is(err, errNoAck) && !p.replies && len(resp) == 0 {
			// sent completely; resending would print the label twice
			log.Printf("Bluetooth: job sent (this printer does not confirm jobs)")
			return nil
		}
		if err != nil {
			return err
		}
		p.replies = true
		p.drain()
		return nil
	})
}

func (p *rfcommPrinter) Send(cmd []byte) error {
	return p.withConn(func() error {
		p.drain()
		return p.writeAll(cmd)
	})
}

func (p *rfcommPrinter) Status() (byte, error) {
	var st byte
	silent := false
	err := p.withConn(func() error {
		p.drain()
		if err := p.writeAll(cmdStatus); err != nil {
			return err
		}
		resp, err := p.readUntil(nil, 3*time.Second)
		if errors.Is(err, errNoAck) && !p.replies && len(resp) == 0 {
			silent = true // keep the connection open
			return nil
		}
		if err != nil {
			return fmt.Errorf("no status reply: %w", err)
		}
		p.replies = true
		st = resp[len(resp)-1]
		if p.debug {
			log.Printf("Bluetooth: Status %q", resp)
		}
		return nil
	})
	if err == nil && silent {
		err = errNoStatus
	}
	return st, err
}

func (p *rfcommPrinter) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.disconnect()
}

// ------------------------------------------------------------ Simulator

// simPrinter druckt nicht, sondern legt jedes Etikett als PNG ab (Option -simulate).
type simPrinter struct {
	dir string
	mu  sync.Mutex
	n   int
}

func newSimPrinter(dir string) *simPrinter {
	os.MkdirAll(dir, 0o755)
	return &simPrinter{dir: dir}
}

func (s *simPrinter) Name() string          { return "Simulator (" + s.dir + ")" }
func (s *simPrinter) Close()                {}
func (s *simPrinter) Status() (byte, error) { return 0, nil }
func (s *simPrinter) Send(cmd []byte) error {
	log.Printf("Simulator: command %q", bytes.TrimSpace(cmd))
	return nil
}

var (
	reBitmap  = regexp.MustCompile(`BITMAP (\d+),(\d+),(\d+),(\d+),3,(\d+),`)
	reBitmap0 = regexp.MustCompile(`BITMAP (\d+),(\d+),(\d+),(\d+),0,`)
)

func (s *simPrinter) Print(job []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	time.Sleep(300 * time.Millisecond)
	m, err := decodeJobBitmap(job)
	if err != nil {
		// kein Bitmap (rohes TSPL): Auftrag als Text ablegen
		path := filepath.Join(s.dir, fmt.Sprintf("etikett-%03d.tspl", s.n))
		log.Printf("Simulator: %d Bytes TSPL → %s", len(job), path)
		return os.WriteFile(path, job, 0o644)
	}
	path := filepath.Join(s.dir, fmt.Sprintf("etikett-%03d.png", s.n))
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	log.Printf("Simulator: label %d×%d (%d bytes) → %s", m.W, m.H, len(job), path)
	return png.Encode(f, m.Image())
}

// decodeJobBitmap entpackt das erste BITMAP (Modus 3) eines Auftrags – für Simulator und Tests.
func decodeJobBitmap(job []byte) (*Mono, error) {
	loc := reBitmap.FindSubmatchIndex(job)
	if loc == nil {
		// unkomprimiert (Modus 0): Bit 1 = weiß
		if l0 := reBitmap0.FindSubmatchIndex(job); l0 != nil {
			n := func(i int) int { v, _ := strconv.Atoi(string(job[l0[2*i]:l0[2*i+1]])); return v }
			wb, h := n(3), n(4)
			if l0[1]+wb*h > len(job) {
				return nil, errors.New("BITMAP incomplete")
			}
			m := &Mono{W: wb * 8, H: h, Stride: wb, Bits: make([]byte, wb*h)}
			for i, b := range job[l0[1] : l0[1]+wb*h] {
				m.Bits[i] = ^b
			}
			return m, nil
		}
		return nil, errors.New("no BITMAP in the job")
	}
	num := func(i int) int { n, _ := strconv.Atoi(string(job[loc[2*i]:loc[2*i+1]])); return n }
	wb, h, l := num(3), num(4), num(5)
	if loc[1]+l > len(job) {
		return nil, errors.New("BITMAP incomplete")
	}
	zr, err := zlib.NewReader(bytes.NewReader(job[loc[1] : loc[1]+l]))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	if len(raw) != wb*h {
		return nil, fmt.Errorf("BITMAP: %d statt %d Bytes", len(raw), wb*h)
	}
	return &Mono{W: wb * 8, H: h, Stride: wb, Bits: raw}, nil
}
