package main

import (
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
)

// Eigener kleiner mDNS/DNS-SD-Responder für den Druckdialog. Bis 1.3.1 lief das über
// github.com/grandcat/zeroconf, die drei Fehler hat:
//   - Nachfragen nach SRV/TXT eines Namens mit Leerzeichen („JADENS Etikettendrucker“)
//     blieben unbeantwortet: Sie vergleicht den rohen Namen mit dem maskierten aus
//     der Anfrage („JADENS\ Etikettendrucker“).
//   - Untertypen (_universal._sub._ipp._tcp, danach suchen iPhones) wurden nie
//     beantwortet, weil der Name doppelt zusammengesetzt wird.
//   - A-Abfragen nach dem eigenen Hostnamen (jadens-label.local) beantwortet sie gar nicht.
// Geräte, die nur die Zusatzdaten der ersten Antwort nutzen, fanden den Drucker
// trotzdem, andere (Avahi, iPhone, manche Android-Versionen) nicht.

const (
	mdnsAddr   = "224.0.0.251:5353"
	ttlHost    = 120  // SRV, A (RFC 6762 10)
	ttlService = 4500 // PTR, TXT
)

type mdnsService struct {
	instance string   // Anzeigename, roh, z. B. „JADENS Etikettendrucker“
	service  string   // „_ipp._tcp“
	subtypes []string // „_universal“, „_print“
	host     string   // „label-printer“
	port     int
	txt      []string
}

func escapeLabel(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '.' || c == '\\' || c == ' ' || c == '"' || c == '(' || c == ')' || c == ';' || c == '@':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, "\\%03d", c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (s *mdnsService) typeName() string { return s.service + ".local." }
func (s *mdnsService) instName() string { return escapeLabel(s.instance) + "." + s.typeName() }
func (s *mdnsService) hostName() string { return s.host + ".local." }
func (s *mdnsService) subName(sub string) string {
	return sub + "._sub." + s.typeName()
}

// sameName vergleicht zwei DNS-Namen in Draht-Form ohne Groß/Klein – egal, wie die
// Sonderzeichen maskiert sind (\032 oder \ ).
func sameName(a, b string) bool {
	wa, wb := make([]byte, 256), make([]byte, 256)
	na, ea := dns.PackDomainName(dns.Fqdn(a), wa, 0, nil, false)
	nb, eb := dns.PackDomainName(dns.Fqdn(b), wb, 0, nil, false)
	return ea == nil && eb == nil && strings.EqualFold(string(wa[:na]), string(wb[:nb]))
}

func hdr(name string, t uint16, ttl uint32, unique bool) dns.RR_Header {
	class := uint16(dns.ClassINET)
	if unique {
		class |= 1 << 15 // cache flush
	}
	return dns.RR_Header{Name: name, Rrtype: t, Class: class, Ttl: ttl}
}

func (s *mdnsService) ptr(owner string) dns.RR {
	return &dns.PTR{Hdr: hdr(owner, dns.TypePTR, ttlService, false), Ptr: s.instName()}
}
func (s *mdnsService) srv() dns.RR {
	return &dns.SRV{Hdr: hdr(s.instName(), dns.TypeSRV, ttlHost, true), Port: uint16(s.port), Target: s.hostName()}
}
func (s *mdnsService) txtRR() dns.RR {
	return &dns.TXT{Hdr: hdr(s.instName(), dns.TypeTXT, ttlService, true), Txt: s.txt}
}
func (s *mdnsService) aRRs(ips []net.IP) []dns.RR {
	var rr []dns.RR
	for _, ip := range ips {
		rr = append(rr, &dns.A{Hdr: hdr(s.hostName(), dns.TypeA, ttlHost, true), A: ip.To4()})
	}
	return rr
}

// all: alles, was angekündigt wird (Start, Abmeldung mit TTL 0).
func (s *mdnsService) all(ips []net.IP) []dns.RR {
	rr := []dns.RR{s.ptr(s.typeName())}
	for _, sub := range s.subtypes {
		rr = append(rr, s.ptr(s.subName(sub)))
	}
	rr = append(rr, &dns.PTR{Hdr: hdr("_services._dns-sd._udp.local.", dns.TypePTR, ttlService, false), Ptr: s.typeName()})
	rr = append(rr, s.srv(), s.txtRR())
	return append(rr, s.aRRs(ips)...)
}

// answer baut die Antwort auf eine Anfrage. ips sind die Adressen auf der Karte, über
// die sie kam. unicast: Antwort direkt an den Fragenden (QU-Bit oder kein Port 5353).
func (s *mdnsService) answer(q *dns.Msg, ips []net.IP) (resp *dns.Msg, unicast bool) {
	resp = new(dns.Msg)
	resp.Response, resp.Authoritative = true, true
	extra := map[string]bool{}
	add := func(rr dns.RR) {
		for _, k := range q.Answer { // Known-Answer-Unterdrückung (RFC 6762 7.1)
			if dns.IsDuplicate(k, rr) && k.Header().Ttl >= rr.Header().Ttl/2 {
				return
			}
		}
		for _, have := range resp.Answer {
			if dns.IsDuplicate(have, rr) {
				return
			}
		}
		resp.Answer = append(resp.Answer, rr)
	}
	match := func(qt, t uint16) bool { return qt == t || qt == dns.TypeANY }
	for _, qq := range q.Question {
		if qq.Qclass&(1<<15) != 0 {
			unicast = true
		}
		switch {
		case match(qq.Qtype, dns.TypePTR) && sameName(qq.Name, s.typeName()):
			add(s.ptr(s.typeName()))
			extra["svc"] = true
		case match(qq.Qtype, dns.TypePTR) && sameName(qq.Name, "_services._dns-sd._udp.local."):
			add(&dns.PTR{Hdr: hdr("_services._dns-sd._udp.local.", dns.TypePTR, ttlService, false), Ptr: s.typeName()})
		case sameName(qq.Name, s.instName()):
			if match(qq.Qtype, dns.TypeSRV) {
				add(s.srv())
				extra["host"] = true
			}
			if match(qq.Qtype, dns.TypeTXT) {
				add(s.txtRR())
			}
		case sameName(qq.Name, s.hostName()):
			if match(qq.Qtype, dns.TypeA) {
				for _, rr := range s.aRRs(ips) {
					add(rr)
				}
			}
		default:
			for _, sub := range s.subtypes {
				if match(qq.Qtype, dns.TypePTR) && sameName(qq.Name, s.subName(sub)) {
					add(s.ptr(s.subName(sub)))
					extra["svc"] = true
				}
			}
		}
	}
	if len(resp.Answer) == 0 {
		return nil, false
	}
	inAnswer := func(rr dns.RR) bool {
		for _, a := range resp.Answer {
			if dns.IsDuplicate(a, rr) {
				return true
			}
		}
		return false
	}
	var more []dns.RR
	if extra["svc"] {
		more = append(more, s.srv(), s.txtRR())
		extra["host"] = true
	}
	if extra["host"] {
		more = append(more, s.aRRs(ips)...)
	}
	for _, rr := range more {
		if !inAnswer(rr) {
			resp.Extra = append(resp.Extra, rr)
		}
	}
	return resp, unicast
}

// legacy: Anfrage nicht von Port 5353 (z. B. dig) – Antwort wie normales DNS
// mit ID, Frage und kurzer TTL ohne Cache-Flush (RFC 6762 6.7).
func legacyReply(q, resp *dns.Msg) {
	resp.Id = q.Id
	resp.Question = q.Question
	for _, set := range [][]dns.RR{resp.Answer, resp.Extra} {
		for _, rr := range set {
			h := rr.Header()
			h.Class &^= 1 << 15
			if h.Ttl > 10 {
				h.Ttl = 10
			}
		}
	}
}

type mdnsResponder struct {
	svc    *mdnsService
	pc     *ipv4.PacketConn
	ifaces map[int][]net.IP
	group  *net.UDPAddr
	mu     sync.Mutex
	closed bool
}

// announceIPP meldet den Drucker per mDNS/DNS-SD im Netz an (_ipp._tcp mit den
// Untertypen _universal für AirPrint und _print). iPhone, Android, Mac, Windows und
// Linux finden ihn damit von selbst – allerdings nur im selben Netz: Über VPN kommt
// mDNS nicht an, dort den Drucker mit seiner IP-Adresse hinzufügen.
func announceIPP(name, host string, port int, uuid, adminURL string) (func(), error) {
	ifs, _ := lanInterfaces()
	svc := &mdnsService{
		instance: name, service: "_ipp._tcp", subtypes: []string{"_universal", "_print"},
		host: host, port: port,
		txt: []string{
			"txtvers=1", "qtotal=1", "rp=ipp/print",
			"ty=JADENS 4x6 Labeldrucker", "product=(JADENS 4x6 Labeldrucker)",
			"note=Home Assistant", "priority=50",
			"pdl=application/pdf,image/urf,image/pwg-raster,image/jpeg,image/png",
			"URF=V1.4,CP1,W8,RS300,IS1,MT1",
			"Color=F", "Duplex=F", "Bind=F", "Punch=F", "Sort=F", "Staple=F", "Fax=F", "Scan=F",
			"kind=label", "PaperMax=<legal-A4",
			"UUID=" + uuid, "adminurl=" + adminURL,
		},
	}
	r, err := startResponder(svc, ifs)
	if err != nil {
		return nil, err
	}
	var all []string
	for _, ips := range r.ifaces {
		for _, ip := range ips {
			all = append(all, ip.String())
		}
	}
	log.Printf("mDNS: \"%s\" announced as %s.local (%s). Not visible over VPN; there enter ipp://<IP>:%d/ipp/print by hand", name, host, strings.Join(all, ", "), port)
	return r.shutdown, nil
}

func startResponder(svc *mdnsService, ifs []net.Interface) (*mdnsResponder, error) {
	group, _ := net.ResolveUDPAddr("udp4", mdnsAddr)
	c, err := net.ListenMulticastUDP("udp4", nil, group) // setzt SO_REUSEADDR – Avahi des Hosts bleibt
	if err != nil {
		return nil, err
	}
	pc := ipv4.NewPacketConn(c)
	pc.SetControlMessage(ipv4.FlagInterface, true)
	pc.SetMulticastTTL(255)
	pc.SetMulticastLoopback(true)
	r := &mdnsResponder{svc: svc, pc: pc, ifaces: map[int][]net.IP{}, group: group}
	for _, i := range ifs {
		pc.JoinGroup(&i, group) // schon beigetreten → Fehler egal
		r.ifaces[i.Index] = ifaceIPs(i)
	}
	go r.serve()
	go func() { // Ankündigung dreimal, Abstand verdoppelt (RFC 6762 8.3)
		for n := 0; n < 3; n++ {
			r.announce(ttlFromSvc)
			time.Sleep(time.Duration(1<<n) * time.Second)
		}
	}()
	return r, nil
}

const ttlFromSvc = -1

func (r *mdnsResponder) announce(ttl int) {
	for idx, ips := range r.ifaces {
		m := new(dns.Msg)
		m.Response, m.Authoritative = true, true
		m.Answer = r.svc.all(ips)
		if ttl >= 0 {
			for _, rr := range m.Answer {
				rr.Header().Ttl = uint32(ttl)
			}
		}
		r.send(m, idx, r.group)
	}
}

func (r *mdnsResponder) send(m *dns.Msg, ifIndex int, to net.Addr) {
	b, err := m.Pack()
	if err != nil {
		log.Printf("mDNS: could not build reply: %v", err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.pc.WriteTo(b, &ipv4.ControlMessage{IfIndex: ifIndex}, to)
}

func (r *mdnsResponder) serve() {
	buf := make([]byte, 9000)
	for {
		n, cm, from, err := r.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		if cm == nil {
			continue
		}
		ips, ok := r.ifaces[cm.IfIndex]
		if !ok {
			continue // Docker-/Supervisor-Netz
		}
		q := new(dns.Msg)
		if q.Unpack(buf[:n]) != nil || q.Response || q.Opcode != dns.OpcodeQuery || len(q.Question) == 0 {
			continue
		}
		resp, unicast := r.svc.answer(q, ips)
		if resp == nil {
			continue
		}
		var to net.Addr = r.group
		if u, ok := from.(*net.UDPAddr); ok && u.Port != 5353 {
			legacyReply(q, resp)
			to = u
		} else if unicast {
			to = from
		}
		r.send(resp, cm.IfIndex, to)
	}
}

// shutdown meldet den Drucker ab (TTL 0), damit Geräte ihn sofort aus der Liste nehmen.
func (r *mdnsResponder) shutdown() {
	r.announce(0)
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.pc.Close()
}

func ifaceIPs(i net.Interface) []net.IP {
	var out []net.IP
	addrs, _ := i.Addrs()
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.To4() == nil || !ipn.IP.IsGlobalUnicast() || dockerNet(ipn.IP) {
			continue
		}
		out = append(out, ipn.IP.To4())
	}
	return out
}

// lanInterfaces liefert die Netzwerkkarten ins Heimnetz – ohne Docker-/Supervisor-Netze.
func lanInterfaces() ([]net.Interface, []string) {
	all, _ := net.Interfaces()
	var ifs []net.Interface
	var ips []string
	for _, i := range all {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || i.Flags&net.FlagMulticast == 0 {
			continue
		}
		n := i.Name
		if strings.HasPrefix(n, "docker") || strings.HasPrefix(n, "veth") || strings.HasPrefix(n, "hassio") || strings.HasPrefix(n, "br-") {
			continue
		}
		mine := ifaceIPs(i)
		if len(mine) > 0 {
			ifs = append(ifs, i)
			for _, ip := range mine {
				ips = append(ips, ip.String())
			}
		}
	}
	return ifs, ips
}

// dockerNet: Supervisor-Netz 172.30.32.0/23 und Docker-Standardnetz 172.17.0.0/16.
func dockerNet(ip net.IP) bool {
	for _, c := range []string{"172.30.32.0/23", "172.17.0.0/16"} {
		_, n, _ := net.ParseCIDR(c)
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
