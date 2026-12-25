package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

// IPP (RFC 8010/8011): binäres Nachrichtenformat über HTTP POST.

// Gruppen-Tags
const (
	tagOperation   = 0x01
	tagJob         = 0x02
	tagEnd         = 0x03
	tagPrinter     = 0x04
	tagUnsupported = 0x05
)

// Wert-Tags
const (
	tagUnsupportedVal = 0x10
	tagUnknown        = 0x12
	tagNoValue        = 0x13
	tagInteger        = 0x21
	tagBoolean        = 0x22
	tagEnum           = 0x23
	tagOctetString    = 0x30
	tagDateTime       = 0x31
	tagResolution     = 0x32
	tagRange          = 0x33
	tagBegCollection  = 0x34
	tagEndCollection  = 0x37
	tagText           = 0x41
	tagName           = 0x42
	tagKeyword        = 0x44
	tagURI            = 0x45
	tagURIScheme      = 0x46
	tagCharset        = 0x47
	tagLanguage       = 0x48
	tagMimeType       = 0x49
	tagMemberName     = 0x4a
)

type ippResolution struct {
	X, Y int32
	Unit int8 // 3 = dpi
}

type ippRange struct{ Lo, Hi int32 }

// ippValue: V ist int32, bool, string, []byte, time.Time, ippResolution, ippRange oder []ippAttr (Collection).
type ippValue struct {
	Tag byte
	V   any
}

type ippAttr struct {
	Name   string
	Values []ippValue
}

type ippGroup struct {
	Tag   byte
	Attrs []ippAttr
}

type ippMsg struct {
	Major, Minor byte
	Code         uint16 // Operation (Anfrage) bzw. Status (Antwort)
	ReqID        uint32
	Groups       []ippGroup
}

// ---------------------------------------------------------------- Hilfen zum Bauen

func iInt(name string, v ...int) ippAttr {
	a := ippAttr{Name: name}
	for _, x := range v {
		a.Values = append(a.Values, ippValue{tagInteger, int32(x)})
	}
	return a
}

func iEnum(name string, v ...int) ippAttr {
	a := iInt(name, v...)
	for i := range a.Values {
		a.Values[i].Tag = tagEnum
	}
	return a
}

func iBool(name string, v bool) ippAttr { return ippAttr{name, []ippValue{{tagBoolean, v}}} }

func iStr(tag byte, name string, v ...string) ippAttr {
	a := ippAttr{Name: name}
	for _, x := range v {
		a.Values = append(a.Values, ippValue{tag, x})
	}
	return a
}

func iKey(name string, v ...string) ippAttr  { return iStr(tagKeyword, name, v...) }
func iText(name string, v ...string) ippAttr { return iStr(tagText, name, v...) }
func iRes(name string, dpi ...int) ippAttr {
	a := ippAttr{Name: name}
	for _, d := range dpi {
		a.Values = append(a.Values, ippValue{tagResolution, ippResolution{int32(d), int32(d), 3}})
	}
	return a
}
func iRange(name string, lo, hi int) ippAttr {
	return ippAttr{name, []ippValue{{tagRange, ippRange{int32(lo), int32(hi)}}}}
}
func iTime(name string, t time.Time) ippAttr {
	return ippAttr{name, []ippValue{{tagDateTime, t}}}
}
func iCol(name string, cols ...[]ippAttr) ippAttr {
	a := ippAttr{Name: name}
	for _, c := range cols {
		a.Values = append(a.Values, ippValue{tagBegCollection, c})
	}
	return a
}

// ---------------------------------------------------------------- Lesen

func (m *ippMsg) attr(group byte, name string) (ippAttr, bool) {
	for _, g := range m.Groups {
		if g.Tag != group {
			continue
		}
		for _, a := range g.Attrs {
			if a.Name == name {
				return a, true
			}
		}
	}
	return ippAttr{}, false
}

// str/num liefern den ersten Wert eines Attributs (Operations- oder Job-Gruppe).
func (m *ippMsg) str(name string) string {
	for _, g := range []byte{tagOperation, tagJob} {
		if a, ok := m.attr(g, name); ok && len(a.Values) > 0 {
			if s, ok := a.Values[0].V.(string); ok {
				return s
			}
		}
	}
	return ""
}

func (m *ippMsg) num(name string) (int, bool) {
	for _, g := range []byte{tagOperation, tagJob} {
		if a, ok := m.attr(g, name); ok && len(a.Values) > 0 {
			switch v := a.Values[0].V.(type) {
			case int32:
				return int(v), true
			}
		}
	}
	return 0, false
}

func (m *ippMsg) strs(name string) []string {
	var out []string
	if a, ok := m.attr(tagOperation, name); ok {
		for _, v := range a.Values {
			if s, ok := v.V.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// decodeIPP liest den Kopf einer IPP-Nachricht; r steht danach am Beginn der Dokumentdaten.
func decodeIPP(r io.Reader) (*ippMsg, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, fmt.Errorf("IPP-Kopf: %w", err)
	}
	m := &ippMsg{Major: hdr[0], Minor: hdr[1], Code: binary.BigEndian.Uint16(hdr[2:4]), ReqID: binary.BigEndian.Uint32(hdr[4:8])}
	var cur *ippGroup
	var tag [1]byte
	for {
		if _, err := io.ReadFull(r, tag[:]); err != nil {
			return nil, fmt.Errorf("IPP: %w", err)
		}
		t := tag[0]
		if t == tagEnd {
			return m, nil
		}
		if t < 0x10 { // neue Gruppe
			m.Groups = append(m.Groups, ippGroup{Tag: t})
			cur = &m.Groups[len(m.Groups)-1]
			continue
		}
		if cur == nil {
			return nil, errors.New("IPP: attribute outside a group")
		}
		name, val, err := readValue(r, t)
		if err != nil {
			return nil, err
		}
		if val.Tag == tagBegCollection {
			col, err := readCollection(r)
			if err != nil {
				return nil, err
			}
			val.V = col
		}
		if name == "" && len(cur.Attrs) > 0 { // weiterer Wert desselben Attributs
			last := &cur.Attrs[len(cur.Attrs)-1]
			last.Values = append(last.Values, val)
			continue
		}
		cur.Attrs = append(cur.Attrs, ippAttr{Name: name, Values: []ippValue{val}})
	}
}

func readLenBytes(r io.Reader) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint16(l[:])
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}

func readValue(r io.Reader, t byte) (string, ippValue, error) {
	name, err := readLenBytes(r)
	if err != nil {
		return "", ippValue{}, fmt.Errorf("IPP-Name: %w", err)
	}
	raw, err := readLenBytes(r)
	if err != nil {
		return "", ippValue{}, fmt.Errorf("IPP-Wert %q: %w", name, err)
	}
	v := ippValue{Tag: t}
	switch t {
	case tagInteger, tagEnum:
		if len(raw) == 4 {
			v.V = int32(binary.BigEndian.Uint32(raw))
		}
	case tagBoolean:
		v.V = len(raw) == 1 && raw[0] != 0
	case tagRange:
		if len(raw) == 8 {
			v.V = ippRange{int32(binary.BigEndian.Uint32(raw)), int32(binary.BigEndian.Uint32(raw[4:]))}
		}
	case tagResolution:
		if len(raw) == 9 {
			v.V = ippResolution{int32(binary.BigEndian.Uint32(raw)), int32(binary.BigEndian.Uint32(raw[4:])), int8(raw[8])}
		}
	case tagBegCollection, tagEndCollection, tagNoValue, tagUnknown, tagUnsupportedVal:
		v.V = nil
	case tagOctetString, tagDateTime:
		v.V = raw
	default: // Text, Name, Keyword, URI, Charset, Sprache, MIME …
		v.V = string(raw)
	}
	return string(name), v, nil
}

// readCollection liest Mitglieder bis zum endCollection.
func readCollection(r io.Reader) ([]ippAttr, error) {
	var out []ippAttr
	var tag [1]byte
	for {
		if _, err := io.ReadFull(r, tag[:]); err != nil {
			return nil, err
		}
		_, v, err := readValue(r, tag[0])
		if err != nil {
			return nil, err
		}
		switch tag[0] {
		case tagEndCollection:
			return out, nil
		case tagMemberName:
			out = append(out, ippAttr{Name: v.V.(string)})
		default:
			if len(out) == 0 {
				return nil, errors.New("IPP: collection value without a name")
			}
			if tag[0] == tagBegCollection {
				sub, err := readCollection(r)
				if err != nil {
					return nil, err
				}
				v.V = sub
			}
			last := &out[len(out)-1]
			last.Values = append(last.Values, v)
		}
	}
}

// ---------------------------------------------------------------- Schreiben

func (m *ippMsg) encode() []byte {
	var b bytes.Buffer
	b.Write([]byte{m.Major, m.Minor})
	binary.Write(&b, binary.BigEndian, m.Code)
	binary.Write(&b, binary.BigEndian, m.ReqID)
	for _, g := range m.Groups {
		b.WriteByte(g.Tag)
		for _, a := range g.Attrs {
			for i, v := range a.Values {
				name := a.Name
				if i > 0 {
					name = ""
				}
				writeValue(&b, name, v)
			}
		}
	}
	b.WriteByte(tagEnd)
	return b.Bytes()
}

func writeLen(b *bytes.Buffer, s []byte) {
	binary.Write(b, binary.BigEndian, uint16(len(s)))
	b.Write(s)
}

func writeValue(b *bytes.Buffer, name string, v ippValue) {
	b.WriteByte(v.Tag)
	writeLen(b, []byte(name))
	switch x := v.V.(type) {
	case int32:
		writeLen(b, binary.BigEndian.AppendUint32(nil, uint32(x)))
	case bool:
		if x {
			writeLen(b, []byte{1})
		} else {
			writeLen(b, []byte{0})
		}
	case string:
		writeLen(b, []byte(x))
	case []byte:
		writeLen(b, x)
	case ippRange:
		writeLen(b, binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, uint32(x.Lo)), uint32(x.Hi)))
	case ippResolution:
		r := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, uint32(x.X)), uint32(x.Y))
		writeLen(b, append(r, byte(x.Unit)))
	case time.Time:
		writeLen(b, ippDate(x))
	case []ippAttr: // Collection
		writeLen(b, nil)
		for _, mem := range x {
			b.WriteByte(tagMemberName)
			writeLen(b, nil)
			writeLen(b, []byte(mem.Name))
			for _, mv := range mem.Values {
				writeValue(b, "", mv)
			}
		}
		b.WriteByte(tagEndCollection)
		writeLen(b, nil)
		writeLen(b, nil)
	default:
		writeLen(b, nil)
	}
}

// ippDate kodiert RFC 2579 DateAndTime (11 Bytes, UTC).
func ippDate(t time.Time) []byte {
	t = t.UTC()
	return []byte{byte(t.Year() >> 8), byte(t.Year()), byte(t.Month()), byte(t.Day()),
		byte(t.Hour()), byte(t.Minute()), byte(t.Second()), byte(t.Nanosecond() / 1e8), '+', 0, 0}
}
