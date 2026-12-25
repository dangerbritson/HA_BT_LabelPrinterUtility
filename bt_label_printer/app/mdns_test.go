package main

import (
	"net"
	"testing"

	"github.com/miekg/dns"
)

func testSvc() *mdnsService {
	return &mdnsService{instance: "JADENS Etikettendrucker", service: "_ipp._tcp",
		subtypes: []string{"_universal", "_print"}, host: "label-printer", port: 631,
		txt: []string{"txtvers=1", "rp=ipp/print"}}
}

var testIPs = []net.IP{net.IPv4(192, 168, 0, 20)}

// ask schickt die Anfrage wie ein echtes Gerät: gepackt und wieder entpackt, damit
// der Name so maskiert ankommt wie aus dem Netz (Leerzeichen → „\ “).
func ask(t *testing.T, s *mdnsService, name string, qt uint16, qu bool) (*dns.Msg, bool) {
	t.Helper()
	q := new(dns.Msg)
	q.SetQuestion(name, qt)
	q.Id = 0
	if qu {
		q.Question[0].Qclass |= 1 << 15
	}
	b, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	in := new(dns.Msg)
	if err := in.Unpack(b); err != nil {
		t.Fatal(err)
	}
	return s.answer(in, testIPs)
}

func has(m *dns.Msg, t uint16) bool {
	if m == nil {
		return false
	}
	for _, rr := range append(append([]dns.RR{}, m.Answer...), m.Extra...) {
		if rr.Header().Rrtype == t {
			return true
		}
	}
	return false
}

// Live gefunden mit 1.3.1: PTR kam, SRV/TXT zum Namen mit Leerzeichen, der
// Untertyp _universal und A für jadens-label.local blieben unbeantwortet.
func TestMDNSAnswersWhatZeroconfMissed(t *testing.T) {
	s := testSvc()
	inst := `JADENS\032Etikettendrucker._ipp._tcp.local.`
	cases := []struct {
		name string
		qt   uint16
		want uint16
	}{
		{"_ipp._tcp.local.", dns.TypePTR, dns.TypePTR},
		{inst, dns.TypeSRV, dns.TypeSRV},
		{`jadens\ etikettendrucker._IPP._tcp.local.`, dns.TypeTXT, dns.TypeTXT}, // Groß/Klein, andere Maskierung
		{"_universal._sub._ipp._tcp.local.", dns.TypePTR, dns.TypePTR},
		{"_print._sub._ipp._tcp.local.", dns.TypePTR, dns.TypePTR},
		{"label-printer.local.", dns.TypeA, dns.TypeA},
		{"_services._dns-sd._udp.local.", dns.TypePTR, dns.TypePTR},
		{inst, dns.TypeANY, dns.TypeSRV},
	}
	for _, c := range cases {
		m, _ := ask(t, s, c.name, c.qt, false)
		if m == nil || len(m.Answer) == 0 || m.Answer[0].Header().Rrtype != c.want {
			t.Errorf("%s %s: keine passende Antwort: %v", c.name, dns.TypeToString[c.qt], m)
		}
	}
	// Browsing-Antwort bringt alles mit, was zum Drucken nötig ist
	m, _ := ask(t, s, "_universal._sub._ipp._tcp.local.", dns.TypePTR, false)
	if !has(m, dns.TypeSRV) || !has(m, dns.TypeTXT) || !has(m, dns.TypeA) {
		t.Errorf("Zusatzdaten fehlen: %v", m)
	}
	srv := m.Extra[0].(*dns.SRV)
	if srv.Port != 631 || srv.Target != "label-printer.local." {
		t.Errorf("SRV %v", srv)
	}
	// Fremdes wird nicht beantwortet, QU-Bit heißt direkt antworten
	if m, _ := ask(t, s, "_ipp._tcp.local.", dns.TypeA, false); m != nil {
		t.Errorf("falscher Typ beantwortet: %v", m)
	}
	if m, _ := ask(t, s, "anderer._ipp._tcp.local.", dns.TypeSRV, false); m != nil {
		t.Errorf("fremder Name beantwortet: %v", m)
	}
	if _, uni := ask(t, s, inst, dns.TypeSRV, true); !uni {
		t.Error("QU-Anfrage muss direkt beantwortet werden")
	}
}

func TestMDNSKnownAnswerAndUmlauts(t *testing.T) {
	s := testSvc()
	q := new(dns.Msg)
	q.SetQuestion("_ipp._tcp.local.", dns.TypePTR)
	q.Answer = []dns.RR{s.ptr(s.typeName())} // Gerät kennt den Drucker schon
	if m, _ := s.answer(q, testIPs); m != nil {
		t.Errorf("bekannte Antwort wiederholt: %v", m)
	}
	s.instance = "Drucker Küche"
	b := make([]byte, 256)
	if _, err := dns.PackDomainName(s.instName(), b, 0, nil, false); err != nil {
		t.Fatalf("Name mit Umlaut nicht packbar: %v", err)
	}
	if m, _ := ask(t, s, s.instName(), dns.TypeSRV, false); m == nil {
		t.Error("Name mit Umlaut nicht beantwortet")
	}
	all := s.all(testIPs)
	if len(all) != 7 {
		t.Errorf("Ankündigung: %d Einträge", len(all))
	}
}
