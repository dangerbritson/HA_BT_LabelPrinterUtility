package main

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"strconv"
)

// Drucker: 203 dpi = 8 Punkte pro mm.
const dotsPerMM = 8

// LabelConfig beschreibt Etikett und Druckparameter.
type LabelConfig struct {
	WidthMM, HeightMM, GapMM float64
	Density, Speed           int
	NoCompression            bool // Modus 0 (unkomprimiert) für Drucker ohne zlib-Modus
}

func (c LabelConfig) Dots() (w, h int) {
	return int(c.WidthMM*dotsPerMM + 0.5), int(c.HeightMM*dotsPerMM + 0.5)
}

func mm(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// tsplHeader: Etikettengröße, Abstand, Lesrichtung, Druckparameter, Puffer leeren.
// DIRECTION 0 lässt das Etikett lesbar aus dem Drucker kommen.
func tsplHeader(c LabelConfig) []byte {
	return []byte(fmt.Sprintf("\r\nSIZE %s mm,%s mm\r\nGAP %s mm,0 mm\r\nDIRECTION 0\r\nREFERENCE 0,0\r\nDENSITY %d\r\nSPEED %d\r\nCLS\r\n",
		mm(c.WidthMM), mm(c.HeightMM), mm(c.GapMM), c.Density, c.Speed))
}

// bitmapCommand erzeugt einen zlib-komprimierten BITMAP-Befehl (Modus 3).
// Gegenüber dem unkomprimierten Modus 0 ist das etwa 15-mal kleiner, was bei
// den ~5 KB/s der Bluetooth-Verbindung des Druckers den Unterschied zwischen
// 5 s und 27 s pro Etikett ausmacht. In Modus 3 bedeutet Bit 1 = schwarz.
func bitmapCommand(x, y int, m *Mono) []byte {
	var z bytes.Buffer
	w, _ := zlib.NewWriterLevel(&z, zlib.BestCompression)
	w.Write(m.Bits)
	w.Close()
	var b bytes.Buffer
	fmt.Fprintf(&b, "BITMAP %d,%d,%d,%d,3,%d,", x, y, m.Stride, m.H, z.Len())
	b.Write(z.Bytes())
	b.WriteString("\r\n")
	return b.Bytes()
}

// bitmapCommandRaw erzeugt einen unkomprimierten BITMAP-Befehl (Modus 0, TSPL-Standard).
// Hier gilt die Standard-Bedeutung: Bit 1 = weiß, deshalb wird invertiert.
func bitmapCommandRaw(x, y int, m *Mono) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "BITMAP %d,%d,%d,%d,0,", x, y, m.Stride, m.H)
	for _, v := range m.Bits {
		b.WriteByte(^v)
	}
	b.WriteString("\r\n")
	return b.Bytes()
}

// BuildJob baut einen vollständigen Druckauftrag für eine Etikettenseite.
func BuildJob(c LabelConfig, page *Mono, copies int) []byte {
	if copies < 1 {
		copies = 1
	}
	var b bytes.Buffer
	b.Write(tsplHeader(c))
	if c.NoCompression {
		b.Write(bitmapCommandRaw(0, 0, page))
	} else {
		b.Write(bitmapCommand(0, 0, page))
	}
	fmt.Fprintf(&b, "PRINT 1,%d\r\n", copies)
	return b.Bytes()
}

// Einfache Befehle für die Tasten in Home Assistant.
var (
	cmdFeed      = []byte("\r\nFORMFEED\r\n")
	cmdCalibrate = []byte("\r\nGAPDETECT\r\n")
	cmdStatus    = []byte{0x1b, '!', '?'}
	cmdClear     = []byte("\r\nCLS\r\n")
	endReceive   = []byte("ENDRECEIVE")
)

// Status des Druckers (Antwort auf ESC !?).
const (
	stReady       = "ready"
	stPrinting    = "printing"
	stHeadOpen    = "cover open"
	stPaperJam    = "paper jam"
	stPaperOut    = "out of paper"
	stPaused      = "paused"
	stError       = "Error"
	stUnreachable = "unreachable"
	stUnknown     = "unknown"
)

var statusOptions = []string{stReady, stPrinting, stHeadOpen, stPaperJam, stPaperOut, stPaused, stError, stUnreachable, stUnknown}

// decodeStatus wertet das Statusbyte nach TSPL aus. Fehler haben Vorrang vor „druckt“.
func decodeStatus(b byte) string {
	switch {
	case b&0x01 != 0:
		return stHeadOpen
	case b&0x02 != 0:
		return stPaperJam
	case b&0x04 != 0:
		return stPaperOut
	case b&0x10 != 0:
		return stPaused
	case b&0xC8 != 0:
		return stError
	case b&0x20 != 0:
		return stPrinting
	}
	return stReady
}

// bitmapPayloadEnd liefert das Ende der Binärdaten des ersten BITMAP-Befehls in job
// (für das Freispülen nach einem abgebrochenen Auftrag); 0, wenn es keinen gibt.
func bitmapPayloadEnd(job []byte) int {
	i := bytes.Index(job, []byte("BITMAP "))
	if i < 0 {
		return 0
	}
	// BITMAP x,y,wb,h,mode,len,<daten>  bzw. Modus 0: BITMAP x,y,wb,h,0,<daten>
	j, commas := i, 0
	var fields []int
	start := i + len("BITMAP ")
	for j = start; j < len(job) && commas < 6; j++ {
		if job[j] == ',' {
			n, err := strconv.Atoi(string(bytes.TrimSpace(job[start:j])))
			if err != nil {
				return 0
			}
			fields = append(fields, n)
			start = j + 1
			commas++
			if commas == 5 && fields[4] < 3 { // Modus 0–2: Länge = Breite × Höhe
				return j + 1 + fields[2]*fields[3]
			}
		}
	}
	if len(fields) < 6 {
		return 0
	}
	return j + fields[5]
}
