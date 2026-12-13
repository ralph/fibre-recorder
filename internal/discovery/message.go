package discovery

import (
	"net/netip"
	"slices"
	"strings"
	"unicode"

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
	return strings.ToValidUTF8(s[:min(n, len(s))], "")
}

// answer says what to put into a message.
type answer struct {
	names
	port  uint16
	addrs []netip.Addr
	// bye tells everybody to forget the recorder.
	bye bool
	// For a simple DNS client, which wants its question back.
	id       uint16
	question *dnsmessage.Question
}

// pack makes the message. It always has all records: an app needs all of
// them anyway.
func (a answer) pack() ([]byte, error) {
	instance, err := dnsmessage.NewName(a.instance)
	if err != nil {
		return nil, err
	}
	host, err := dnsmessage.NewName(a.host)
	if err != nil {
		return nil, err
	}
	m := dnsmessage.Message{Header: dnsmessage.Header{ID: a.id, Response: true, Authoritative: true}}
	if a.question != nil {
		m.Questions = []dnsmessage.Question{*a.question}
	}
	add := func(name dnsmessage.Name, unique bool, ttl uint32, body dnsmessage.ResourceBody) {
		h := dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET, TTL: ttl}
		if a.question != nil {
			h.TTL = ttlLegacy
		} else if unique {
			h.Class |= uniqueBit
		}
		if a.bye {
			h.TTL = 0
		}
		m.Answers = append(m.Answers, dnsmessage.Resource{Header: h, Body: body})
	}
	service := dnsmessage.MustNewName(serviceType)
	add(service, false, ttlNames, &dnsmessage.PTRResource{PTR: instance})
	add(instance, true, ttlAddresses, &dnsmessage.SRVResource{Port: a.port, Target: host})
	add(instance, true, ttlNames, &dnsmessage.TXTResource{TXT: a.txt})
	for _, ip := range a.addrs {
		add(host, true, ttlAddresses, &dnsmessage.AResource{A: ip.As4()})
	}
	if !a.bye { // there may be another recorder
		add(dnsmessage.MustNewName(metaQuery), false, ttlNames, &dnsmessage.PTRResource{PTR: service})
	}
	return m.Pack()
}

// query is what somebody wants to know from us.
type query struct {
	id       uint16
	question dnsmessage.Question // the first one that is for us
}

// parse reads a question. It's false if there's nothing we have to answer.
func parse(b []byte, n names) (q query, ours bool) {
	var p dnsmessage.Parser
	h, err := p.Start(b)
	if err != nil || h.OpCode != 0 {
		return query{}, false
	}
	// The parser refuses names with a dot within a label, such as that of a
	// printer called "Model 2.0". They aren't ours, but may come first.
	var wantMeta, wantType, wantOther bool
	for {
		question, err := p.Question()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			if p.SkipQuestion() != nil {
				return query{}, false
			}
			continue
		}
		is := func(name string, types ...dnsmessage.Type) bool {
			class := question.Class &^ uniqueBit
			return (class == dnsmessage.ClassINET || class == dnsmessage.ClassANY) &&
				strings.EqualFold(question.Name.String(), name) &&
				slices.Contains(append(types, dnsmessage.TypeALL), question.Type)
		}
		switch {
		case is(metaQuery, dnsmessage.TypePTR):
			wantMeta = true
		case is(serviceType, dnsmessage.TypePTR):
			wantType = true
		case is(n.instance, dnsmessage.TypeSRV, dnsmessage.TypeTXT), is(n.host, dnsmessage.TypeA):
			wantOther = true
		default:
			continue
		}
		if !ours {
			q, ours = query{h.ID, question}, true
		}
	}
	// Whoever knows the answer already says so (RFC 6762 §7.1).
	for ours {
		h, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		var ptr dnsmessage.PTRResource
		if err == nil && h.Type == dnsmessage.TypePTR {
			ptr, err = p.PTRResource()
		}
		if err != nil || h.Type != dnsmessage.TypePTR {
			if p.SkipAnswer() != nil {
				break // they are damaged
			}
			continue
		}
		if h.TTL < ttlNames/2 {
			continue
		}
		name, known := h.Name.String(), ptr.PTR.String()
		if strings.EqualFold(name, serviceType) && strings.EqualFold(known, n.instance) {
			wantType = false
		}
		if strings.EqualFold(name, metaQuery) && strings.EqualFold(known, serviceType) {
			wantMeta = false
		}
	}
	return q, wantMeta || wantType || wantOther
}
