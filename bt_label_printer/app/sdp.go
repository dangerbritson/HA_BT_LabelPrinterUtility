package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// SDP (Service Discovery Protocol): fragt beim Drucker nach, auf welchem RFCOMM-Kanal
// die serielle Schnittstelle liegt. Der JD-668BT meldet mal Kanal 1, mal Kanal 2 –
// deshalb wird nicht fest eingestellt, sondern jedes Mal gefragt. Achtung: Der JD-668BT hat zusätzlich einen „WeChat“-Dienst
// (Kanal 23), der im Profil ebenfalls „Serial Port“ nennt – entscheidend ist deshalb
// die Dienstklasse (Attribut 0x0001), nicht irgendein Vorkommen der UUID.

const (
	uuidSerialPort = 0x1101
	uuidRFCOMM     = 0x0003
	attrClassIDs   = 0x0001
	attrProtocols  = 0x0004
)

// dataElement ist ein SDP-Datenelement (vereinfacht).
type dataElement struct {
	typ   byte // 1 uint, 2 int, 3 UUID, 4 Text, 5 bool, 6 Folge, 7 Alternative, 8 URL
	value []byte
	items []dataElement
}

func (d dataElement) uint() (uint32, bool) {
	if d.typ != 1 && d.typ != 2 {
		return 0, false
	}
	var v uint32
	for _, b := range d.value {
		v = v<<8 | uint32(b)
	}
	return v, true
}

// uuid16 liefert 16-Bit-UUIDs, auch wenn sie als 32- oder 128-Bit-Basis-UUID kodiert sind.
func (d dataElement) uuid16() (uint16, bool) {
	if d.typ != 3 {
		return 0, false
	}
	switch len(d.value) {
	case 2:
		return binary.BigEndian.Uint16(d.value), true
	case 4, 16:
		if binary.BigEndian.Uint16(d.value[:2]) == 0 {
			return binary.BigEndian.Uint16(d.value[2:4]), true
		}
	}
	return 0, false
}

// parseDE liest ein Datenelement; liefert es und die Anzahl verbrauchter Bytes.
func parseDE(b []byte) (dataElement, int, error) {
	if len(b) < 1 {
		return dataElement{}, 0, errors.New("SDP: leer")
	}
	typ, size := b[0]>>3, b[0]&7
	pos := 1
	var n int
	switch {
	case typ == 0:
		return dataElement{typ: 0}, 1, nil
	case size <= 4 && typ != 4 && typ != 6 && typ != 7 && typ != 8:
		n = 1 << size
	case size == 5:
		if len(b) < 2 {
			return dataElement{}, 0, errors.New("SDP: too short")
		}
		n, pos = int(b[1]), 2
	case size == 6:
		if len(b) < 3 {
			return dataElement{}, 0, errors.New("SDP: too short")
		}
		n, pos = int(binary.BigEndian.Uint16(b[1:3])), 3
	case size == 7:
		if len(b) < 5 {
			return dataElement{}, 0, errors.New("SDP: too short")
		}
		n, pos = int(binary.BigEndian.Uint32(b[1:5])), 5
	default:
		return dataElement{}, 0, fmt.Errorf("SDP: size %d for type %d", size, typ)
	}
	if pos+n > len(b) {
		return dataElement{}, 0, errors.New("SDP: element longer than data")
	}
	d := dataElement{typ: typ, value: b[pos : pos+n]}
	if typ == 6 || typ == 7 {
		for rest := d.value; len(rest) > 0; {
			c, used, err := parseDE(rest)
			if err != nil {
				return dataElement{}, 0, err
			}
			d.items = append(d.items, c)
			rest = rest[used:]
		}
	}
	return d, pos + n, nil
}

// sdpSummary beschreibt alle Dienste fürs Log, z. B. „SerialPort: Kanal 2 (Serial Port)“.
var sdpSummary func(string)

// serialChannel sucht in den Attributlisten aller Dienste den RFCOMM-Kanal des
// Dienstes, dessen Klasse „Serial Port“ ist.
func serialChannel(lists dataElement) (int, error) {
	found := -1
	var desc []string
	for _, rec := range lists.items {
		var isSerial bool
		channel := -1
		name := "?"
		for i := 0; i+1 < len(rec.items); i += 2 {
			id, _ := rec.items[i].uint()
			val := rec.items[i+1]
			switch id {
			case attrClassIDs:
				for _, u := range val.items {
					if v, ok := u.uuid16(); ok && v == uuidSerialPort {
						isSerial = true
					}
				}
			case 0x0100: // Dienstname
				if val.typ == 4 {
					name = strings.TrimRight(string(val.value), "\x00")
				}
			case attrProtocols:
				for _, proto := range val.items {
					if len(proto.items) >= 2 {
						if v, ok := proto.items[0].uuid16(); ok && v == uuidRFCOMM {
							if ch, ok := proto.items[1].uint(); ok {
								channel = int(ch)
							}
						}
					}
				}
			}
		}
		kind := "other class"
		if isSerial {
			kind = "Serial Port"
		}
		if channel > 0 {
			desc = append(desc, fmt.Sprintf("%s: Kanal %d (%s)", name, channel, kind))
		}
		if isSerial && channel > 0 && found < 0 {
			found = channel
		}
	}
	if sdpSummary != nil && len(desc) > 0 {
		sdpSummary(strings.Join(desc, ", "))
	}
	if found > 0 {
		return found, nil
	}
	return 0, errors.New("no \"Serial Port\" service with an RFCOMM channel found")
}

// sdpRequest baut eine ServiceSearchAttributeRequest für „Serial Port“, Attribute 0–4.
func sdpRequest(tid uint16, cont []byte) []byte {
	params := []byte{
		0x35, 0x03, 0x19, 0x11, 0x01, // Suchmuster: UUID16 0x1101
		0xff, 0xff, // höchstens 65535 Bytes
		0x35, 0x05, 0x0a, 0x00, 0x00, 0x01, 0x00, // Attribute 0x0000–0x0100 (inkl. Dienstname)
	}
	if len(cont) == 0 {
		params = append(params, 0)
	} else {
		params = append(params, byte(len(cont)))
		params = append(params, cont...)
	}
	pdu := []byte{0x06, byte(tid >> 8), byte(tid), byte(len(params) >> 8), byte(len(params))}
	return append(pdu, params...)
}

// lookupSerialChannel fragt den SDP-Server des Geräts (L2CAP PSM 1) ab.
func lookupSerialChannel(mac string) (int, error) {
	addr, err := parseMAC(mac)
	if err != nil {
		return 0, err
	}
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, unix.BTPROTO_L2CAP)
	if err != nil {
		return 0, fmt.Errorf("L2CAP-Socket: %w", err)
	}
	defer unix.Close(fd)
	tv := unix.Timeval{Sec: 10}
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv)
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
	// Achtung: SockaddrL2 dreht die Adresse selbst um (SockaddrRFCOMM nicht)
	var l2 [6]byte
	for i := range addr {
		l2[i] = addr[5-i]
	}
	if err := connectTimeout(fd, &unix.SockaddrL2{PSM: 1, Addr: l2}, 10*time.Second); err != nil {
		if unreachable(err) {
			return 0, err
		}
		return 0, fmt.Errorf("SDP-Verbindung: %w", err)
	}
	var all []byte
	var cont []byte
	buf := make([]byte, 1024)
	deadline := time.Now().Add(15 * time.Second)
	for tid := uint16(1); time.Now().Before(deadline); tid++ {
		if _, err := writeRetry(fd, sdpRequest(tid, cont)); err != nil {
			return 0, err
		}
		n, err := readRetry(fd, buf)
		if err != nil {
			return 0, fmt.Errorf("SDP-Antwort: %w", err)
		}
		part, next, err := parseSDPResponse(buf[:n])
		if err != nil {
			return 0, err
		}
		all = append(all, part...)
		if len(next) == 0 {
			break
		}
		cont = next
	}
	lists, _, err := parseDE(all)
	if err != nil {
		return 0, err
	}
	return serialChannel(lists)
}

// parseSDPResponse liefert die Attributbytes und den Fortsetzungszustand einer Antwort.
func parseSDPResponse(b []byte) (data, cont []byte, err error) {
	if len(b) < 7 || b[0] != 0x07 {
		if len(b) > 0 && b[0] == 0x01 {
			return nil, nil, errors.New("SDP: error reply")
		}
		return nil, nil, fmt.Errorf("SDP: unexpected reply % x", b[:min(len(b), 8)])
	}
	cnt := int(binary.BigEndian.Uint16(b[5:7]))
	if 7+cnt+1 > len(b) {
		return nil, nil, errors.New("SDP: reply too short")
	}
	data = b[7 : 7+cnt]
	cl := int(b[7+cnt])
	if cl > 0 && 8+cnt+cl <= len(b) {
		cont = b[8+cnt : 8+cnt+cl]
	}
	return data, cont, nil
}
