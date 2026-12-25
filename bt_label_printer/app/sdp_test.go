package main

import (
	"bytes"
	"testing"
)

// de baut SDP-Datenelemente für den Test.
func deSeq(items ...[]byte) []byte {
	body := bytes.Join(items, nil)
	return append([]byte{0x35, byte(len(body))}, body...)
}
func deU16(v uint16) []byte    { return []byte{0x09, byte(v >> 8), byte(v)} }
func deU8(v byte) []byte       { return []byte{0x08, v} }
func deUUID16(v uint16) []byte { return []byte{0x19, byte(v >> 8), byte(v)} }
func deUUID128(b []byte) []byte {
	return append([]byte{0x1c}, b...)
}

// Nachbau der SDP-Antwort des JD-668BT: zuerst der „WeChat“-Dienst (eigene 128-Bit-Klasse,
// Profil Serial Port, Kanal 23), dann der echte Serial-Port-Dienst auf Kanal 2.
func jd668SDP() []byte {
	wechat := deSeq(
		deU16(0x0000), []byte{0x0a, 0x00, 0x01, 0x00, 0x0e},
		deU16(0x0001), deSeq(deUUID128([]byte{0xe5, 0xb1, 0x52, 0xed, 0x6b, 0x46, 0x09, 0xe9, 0x46, 0x78, 0x66, 0x5e, 0x9a, 0x97, 0x2c, 0xbc})),
		deU16(0x0004), deSeq(deSeq(deUUID16(0x0100)), deSeq(deUUID16(0x0003), deU8(23))),
		deU16(0x0009), deSeq(deSeq(deUUID16(0x1101), deU16(0x0102))),
	)
	serial := deSeq(
		deU16(0x0000), []byte{0x0a, 0x00, 0x01, 0x00, 0x0f},
		deU16(0x0001), deSeq(deUUID16(0x1101)),
		deU16(0x0004), deSeq(deSeq(deUUID16(0x0100)), deSeq(deUUID16(0x0003), deU8(2))),
	)
	return deSeq(wechat, serial)
}

func TestSerialChannelSkipsWeChat(t *testing.T) {
	lists, n, err := parseDE(jd668SDP())
	if err != nil || n != len(jd668SDP()) {
		t.Fatalf("Parsen: %v (%d Bytes)", err, n)
	}
	ch, err := serialChannel(lists)
	if err != nil || ch != 2 {
		t.Errorf("Kanal %d (%v), erwartet 2 – nicht den WeChat-Kanal 23", ch, err)
	}
}

func TestSDPResponseWithContinuation(t *testing.T) {
	data := jd668SDP()
	resp := append([]byte{0x07, 0x00, 0x01, 0x00, 0x00, byte(len(data) >> 8), byte(len(data))}, data...)
	resp = append(resp, 0x02, 0xaa, 0xbb)
	got, cont, err := parseSDPResponse(resp)
	if err != nil || !bytes.Equal(got, data) || !bytes.Equal(cont, []byte{0xaa, 0xbb}) {
		t.Errorf("Antwort falsch zerlegt: %v cont=%x", err, cont)
	}
	if _, _, err := parseSDPResponse([]byte{0x01, 0, 1, 0, 2, 0, 3}); err == nil {
		t.Error("Fehlerantwort nicht erkannt")
	}
	req := sdpRequest(5, nil)
	if req[0] != 0x06 || req[2] != 5 || req[len(req)-1] != 0 {
		t.Errorf("Anfrage falsch: % x", req)
	}
}

func TestPrinterDetection(t *testing.T) {
	for name, want := range map[string]bool{
		"JD-668BT_F071": true, "JD-268BT": true, "JADENS 426BT": true,
		"JD-668BT_F071_BLE": false, "j44-vesc": false, "DL24_SPP": false,
	} {
		if isJadensName(name) != want {
			t.Errorf("%q: %v", name, !want)
		}
	}
	if !isPrinterClass(0x040680) || isPrinterClass(0x7c010c) {
		t.Error("Geräteklasse Drucker falsch erkannt")
	}
}

func TestUncompressedMode0(t *testing.T) {
	m := NewMono(16, 3)
	m.Fill(0, 0, 8, 3, true)
	job := BuildJob(LabelConfig{WidthMM: 2, HeightMM: 1, GapMM: 2, Density: 6, Speed: 3, NoCompression: true}, m, 1)
	if !bytes.Contains(job, []byte("BITMAP 0,0,2,3,0,")) {
		t.Fatalf("kein Modus-0-BITMAP: %q", job)
	}
	// TSPL-Standard: Bit 1 = weiß → linkes Byte (schwarz) muss 0x00 sein
	i := bytes.Index(job, []byte("BITMAP 0,0,2,3,0,")) + len("BITMAP 0,0,2,3,0,")
	if job[i] != 0x00 || job[i+1] != 0xff {
		t.Errorf("Bit-Bedeutung Modus 0 falsch: % x", job[i:i+2])
	}
	back, err := decodeJobBitmap(job)
	if err != nil || !bytes.Equal(back.Bits, m.Bits) {
		t.Errorf("Simulator liest Modus 0 falsch: %v", err)
	}
	if end := bitmapPayloadEnd(job); !bytes.HasPrefix(job[end:], []byte("\r\nPRINT")) {
		t.Errorf("Ende Modus 0 falsch: %q", job[end:])
	}
}

func TestAutoChannelIsReResolved(t *testing.T) {
	p := newRFCOMM("12:34:56:78:9A:BC", 0, false, false)
	p.channel = 2 // per SDP gefunden
	p.retryChannel()
	if p.channel != 0 {
		t.Error("automatisch gefundener Kanal muss nach Fehler neu erfragt werden")
	}
	fixed := newRFCOMM("12:34:56:78:9A:BC", 3, false, false)
	fixed.retryChannel()
	if fixed.channel != 3 {
		t.Error("vom Nutzer eingestellter Kanal darf nicht verändert werden")
	}
}

// Mit keep bleibt die Verbindung offen: kein Leerlauf-Timer, der trennt.
func TestKeepConnectedNoIdleDisconnect(t *testing.T) {
	keep := newRFCOMM("12:34:56:78:9A:BC", 2, false, true)
	keep.use()
	if keep.timer != nil {
		t.Error("keep_connected: es darf kein Trenn-Timer laufen")
	}
	idle := newRFCOMM("12:34:56:78:9A:BC", 2, false, false)
	idle.use()
	if idle.timer == nil {
		t.Error("ohne keep_connected muss nach Leerlauf getrennt werden")
	}
	idle.timer.Stop()
	if keep.Connections() != 0 {
		t.Error("Zähler muss bei 0 beginnen")
	}
}
