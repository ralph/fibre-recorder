package discovery

import (
	"net/netip"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	serviceType = "_fibre-recorder._tcp.local."
	// metaQuery is the name under which tools ask which services there are
	// (RFC 6763 §9).
	metaQuery = "_services._dns-sd._udp.local."

	// uniqueBit in a record's class: this is all there is under the name, so
	// forget what you knew. In a question it asks for a unicast answer.
	uniqueBit = 1 << 15

	// How long others may remember the records, in seconds (RFC 6762 §10).
	// What has an address in it changes more often.
	ttlNames     = 75 * 60
	ttlAddresses = 2 * 60
	// ttlLegacy is for simple DNS clients, which don't hear about changes.
	ttlLegacy = 10
)

// names are what the recorder is called on the network. They contain a part
// of the server's id, so nobody else has them, and there's no need to ask
// around first (RFC 6762 §8.1).
type names struct {
	instance string // what people see: "NAS [1a2b3c4d]"
	host     string
	txt      []string
}

func (s Service) names() names {
	id := s.ID[max(0, len(s.ID)-8):]
	name := s.Name()
	n := names{
		instance: label(name, " ["+id+"]") + "." + serviceType,
		host:     "fibre-recorder-" + id + ".local.",
		txt:      []string{"v=1", "id=" + s.ID, "name=" + cut(name, 200)},
	}
	if s.TLS {
		n.txt = append(n.txt, "tls=1")
	}
	return n
}

// label makes one label of a DNS name, which has at most 63 bytes. A dot
// would end it.
func label(name, suffix string) string {
	name = strings.Map(func(r rune) rune {
		if r == '.' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, name)
	return cut(name, 63-len(suffix)) + suffix
}

// cut shortens s to n bytes, but not within a character.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// answer says what to put into a message.
type answer struct {
	names
	port  int
	addrs []netip.Addr
	meta  bool // also that the service type exists
	// bye tells everybody to forget the recorder.
	bye bool
	// For a simple DNS client, which wants its question back.
	id       uint16
	question *dnsmessage.Question
}

// pack makes the message. It always has all records: an app needs all of
// them anyway.
func (a answer) pack() ([]byte, error) {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: a.id, Response: true, Authoritative: true})
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if a.question != nil {
		if err := b.Question(*a.question); err != nil {
			return nil, err
		}
	}
	if err := b.StartAnswers(); err != nil {
		return nil, err
	}
	var failed error
	header := func(name string, unique bool, ttl uint32) dnsmessage.ResourceHeader {
		n, err := dnsmessage.NewName(name)
		if err != nil {
			failed = err
		}
		h := dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET, TTL: ttl}
		if a.question != nil {
			h.TTL = min(ttl, ttlLegacy)
		} else if unique {
			h.Class |= uniqueBit
		}
		if a.bye {
			h.TTL = 0
		}
		return h
	}
	add := func(err error) {
		if err != nil && failed == nil {
			failed = err
		}
	}
	instance, err := dnsmessage.NewName(a.instance)
	add(err)
	host, err := dnsmessage.NewName(a.host)
	add(err)
	if a.meta {
		add(b.PTRResource(header(metaQuery, false, ttlNames), dnsmessage.PTRResource{PTR: dnsmessage.MustNewName(serviceType)}))
	}
	add(b.PTRResource(header(serviceType, false, ttlNames), dnsmessage.PTRResource{PTR: instance}))
	add(b.SRVResource(header(a.instance, true, ttlAddresses), dnsmessage.SRVResource{Port: uint16(a.port), Target: host}))
	add(b.TXTResource(header(a.instance, true, ttlNames), dnsmessage.TXTResource{TXT: a.txt}))
	for _, ip := range a.addrs {
		add(b.AResource(header(a.host, true, ttlAddresses), dnsmessage.AResource{A: ip.As4()}))
	}
	if failed != nil {
		return nil, failed
	}
	return b.Finish()
}

// query is what somebody wants to know from us.
type query struct {
	id       uint16
	question dnsmessage.Question // the first one that is for us
	meta     bool
}

// parse reads a message. It's false if that asks nothing we have to answer.
func parse(b []byte, n names) (q query, ours bool) {
	var p dnsmessage.Parser
	h, err := p.Start(b)
	if err != nil || h.Response || h.OpCode != 0 {
		return query{}, false
	}
	var wantType, wantOther bool
	for {
		question, err := p.Question()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			return query{}, false
		}
		is := func(name string, types ...dnsmessage.Type) bool {
			class := question.Class &^ uniqueBit
			return (class == dnsmessage.ClassINET || class == dnsmessage.ClassANY) &&
				strings.EqualFold(question.Name.String(), name) &&
				slices.Contains(append(types, dnsmessage.TypeALL), question.Type)
		}
		switch {
		case is(metaQuery, dnsmessage.TypePTR):
			q.meta = true
		case is(serviceType, dnsmessage.TypePTR):
			wantType = true
		case is(n.instance, dnsmessage.TypeSRV, dnsmessage.TypeTXT), is(n.host, dnsmessage.TypeA):
			wantOther = true
		default:
			continue
		}
		if !ours {
			q.id, q.question, ours = h.ID, question, true
		}
	}
	// Whoever knows the answer already says so (RFC 6762 §7.1).
	for ours {
		r, err := p.Answer()
		if err != nil {
			break // there are no more, or they are damaged
		}
		ptr, ok := r.Body.(*dnsmessage.PTRResource)
		if !ok || r.Header.TTL < ttlNames/2 {
			continue
		}
		name, known := r.Header.Name.String(), ptr.PTR.String()
		if strings.EqualFold(name, serviceType) && strings.EqualFold(known, n.instance) {
			wantType = false
		}
		if strings.EqualFold(name, metaQuery) && strings.EqualFold(known, serviceType) {
			q.meta = false
		}
	}
	return q, q.meta || wantType || wantOther
}
