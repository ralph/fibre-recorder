package discovery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	serverID = "01900000-0000-7000-8000-00001a2b3c4d"
	instance = "NAS [1a2b3c4d]." + serviceType
	host     = "fibre-recorder-1a2b3c4d.local."
)

var (
	home = link{"eth0", 2, []netip.Prefix{netip.MustParsePrefix("192.168.1.10/24")}}
	wifi = link{"wlan0", 3, []netip.Prefix{netip.MustParsePrefix("10.1.0.5/16"), netip.MustParsePrefix("10.2.0.5/16")}}
)

// sent is a message of the responder.
type sent struct {
	at time.Time
	to string
	dnsmessage.Message
}

// String has the records, in the order in which they are sent.
func (s sent) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s", s.to)
	for _, r := range s.Answers {
		fmt.Fprintf(&b, " %s=%d", strings.TrimPrefix(r.Header.Type.String(), "Type"), r.Header.TTL)
		if r.Header.Class&uniqueBit != 0 {
			b.WriteString("!")
		}
	}
	return b.String()
}

// bench is a network in a bubble with fake time.
type bench struct {
	*testing.T
	in   chan packet
	logs *bytes.Buffer

	mu     sync.Mutex
	name   string
	nets   []link
	joined map[int]bool
	fail   error // to join
	down   error // to send
	slept  time.Duration
	out    []sent
	closed chan struct{}
}

func (b *bench) links() ([]link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	links := slices.Clone(b.nets)
	for i := range links {
		links[i].addrs = slices.Clone(links[i].addrs)
	}
	return links, nil
}
func (b *bench) join(l link) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail == nil {
		if b.joined[l.index] {
			b.Errorf("joined %s twice", l.name)
		}
		b.joined[l.index] = true
	}
	return b.fail
}
func (b *bench) leave(l link) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.joined[l.index] {
		b.Errorf("left %s without having joined", l.name)
	}
	delete(b.joined, l.index)
	return nil
}
func (b *bench) multicast(l link, m []byte) error {
	b.mu.Lock()
	down := b.down
	b.mu.Unlock()
	if down != nil {
		return down
	}
	return b.record(l.name, m)
}

// The bench is a clock that can jump, as after a sleep.
func (b *bench) Now() time.Time                         { b.mu.Lock(); defer b.mu.Unlock(); return time.Now().Add(b.slept) }
func (b *bench) After(d time.Duration) <-chan time.Time { return time.After(d) }
func (b *bench) send(_ link, to netip.AddrPort, m []byte) error {
	return b.record(to.String(), m)
}
func (b *bench) record(to string, m []byte) error {
	s := sent{at: time.Now(), to: to}
	if err := s.Unpack(m); err != nil {
		b.Errorf("an unreadable message: %v", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.out = append(b.out, s)
	return nil
}
func (b *bench) receive(p []byte) (int, int, netip.AddrPort, error) {
	select {
	case m := <-b.in:
		return copy(p, m.data), m.index, m.from, m.err
	case <-b.closed:
		return 0, 0, netip.AddrPort{}, net.ErrClosed
	}
}
func (b *bench) Close() error { close(b.closed); return nil }

// set changes something while the responder runs.
func (b *bench) set(f func()) { b.mu.Lock(); defer b.mu.Unlock(); f() }

// take returns what was sent since the last time.
func (b *bench) take() []sent {
	synctest.Wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.out
	b.out = nil
	return out
}

// settle waits until the recorder has been announced.
func (b *bench) settle() {
	time.Sleep(time.Minute)
	b.take()
}

// expect compares what was sent since the last time.
func (b *bench) expect(want ...string) []sent {
	b.Helper()
	got := b.take()
	var text []string
	for _, s := range got {
		text = append(text, s.String())
	}
	slices.Sort(text)
	slices.Sort(want)
	if !slices.Equal(text, want) {
		b.Errorf("sent:\n%s\nwant:\n%s", strings.Join(text, "\n"), strings.Join(want, "\n"))
	}
	return got
}

// index is the interface on which messages from an address arrive.
func (b *bench) index(from string) int {
	for _, l := range b.nets {
		if l.has(netip.MustParseAddrPort(from).Addr()) {
			return l.index
		}
	}
	return home.index
}

// ask sends a question, with what is known already.
func (b *bench) ask(from, name string, typ dnsmessage.Type, known ...dnsmessage.Resource) {
	b.Helper()
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 7},
		Questions: []dnsmessage.Question{question(name, typ)},
		Answers:   known,
	}
	p, err := m.Pack()
	if err != nil {
		b.Fatal(err)
	}
	b.in <- packet{index: b.index(from), from: netip.MustParseAddrPort(from), data: p}
}

func question(name string, typ dnsmessage.Type) dnsmessage.Question {
	return dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}
}

func ptr(name, to string, ttl uint32) dnsmessage.Resource {
	return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: ttl},
		Body: &dnsmessage.PTRResource{PTR: dnsmessage.MustNewName(to)}}
}

func onBench(t *testing.T, nets []link, f func(b *bench, stop func())) {
	onBenchAt(t, "[::]:8080", nets, f)
}

func onBenchAt(t *testing.T, listen string, nets []link, f func(b *bench, stop func())) {
	synctest.Test(t, func(t *testing.T) {
		b := &bench{T: t, in: make(chan packet), logs: &bytes.Buffer{}, name: "NAS", nets: nets, joined: map[int]bool{}, closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			run(ctx, Service{ID: serverID, Name: func() string { b.mu.Lock(); defer b.mu.Unlock(); return b.name }, Listen: netip.MustParseAddrPort(listen)}, b, b,
				slog.New(slog.NewTextHandler(b.logs, nil)))
		}()
		stop := func() { cancel(); <-done }
		defer stop()
		f(b, stop)
	})
}

const (
	all  = " PTR=4500 SRV=120! TXT=4500! A=120! PTR=4500"
	bye  = " PTR=0 SRV=0! TXT=0! A=0!"
	all2 = " PTR=4500 SRV=120! TXT=4500! A=120! A=120! PTR=4500" // with two addresses
)

func TestAnnounces(t *testing.T) {
	onBench(t, []link{home, wifi}, func(b *bench, stop func()) {
		got := b.expect("eth0"+all, "wlan0"+all2)
		m := got[0]
		if !m.Response || !m.Authoritative || m.ID != 0 || len(m.Questions) > 0 {
			t.Errorf("%+v", m.Header)
		}
		if p := m.Answers[0]; p.Header.Name.String() != serviceType || p.Body.(*dnsmessage.PTRResource).PTR.String() != instance {
			t.Errorf("%+v", p)
		}
		if s := m.Answers[1]; s.Header.Name.String() != instance || s.Body.(*dnsmessage.SRVResource).Port != 8080 || s.Body.(*dnsmessage.SRVResource).Target.String() != host {
			t.Errorf("%+v", s)
		}
		if x := m.Answers[2].Body.(*dnsmessage.TXTResource).TXT; !slices.Equal(x, []string{"v=1", "id=" + serverID, "name=NAS"}) {
			t.Errorf("%q", x)
		}
		if a := m.Answers[3]; a.Header.Name.String() != host || a.Body.(*dnsmessage.AResource).A != [4]byte{192, 168, 1, 10} {
			t.Errorf("%+v", a)
		}
		time.Sleep(time.Second)
		b.expect("eth0"+all, "wlan0"+all2)
		time.Sleep(time.Hour)
		b.expect()
		stop()
		b.expect("eth0"+bye, "wlan0"+bye+" A=0!")
	})
}

func TestAnswers(t *testing.T) {
	onBench(t, []link{home, wifi}, func(b *bench, _ func()) {
		b.settle()
		for _, q := range []struct {
			name string
			typ  dnsmessage.Type
			ours bool
		}{
			{serviceType, dnsmessage.TypePTR, true},
			{strings.ToUpper(serviceType), dnsmessage.TypeALL, true},
			{instance, dnsmessage.TypeSRV, true},
			{instance, dnsmessage.TypeTXT, true},
			{host, dnsmessage.TypeA, true},
			{host, dnsmessage.TypeAAAA, false},
			{serviceType, dnsmessage.TypeSRV, false},
			{"_http._tcp.local.", dnsmessage.TypePTR, false},
			{"NAS." + serviceType, dnsmessage.TypeSRV, false},
		} {
			b.ask("192.168.1.77:5353", q.name, q.typ)
			time.Sleep(2 * time.Second)
			if q.ours {
				b.expect("eth0" + all)
			} else {
				b.expect()
			}
		}
		b.ask("192.168.1.77:5353", metaQuery, dnsmessage.TypePTR)
		time.Sleep(2 * time.Second)
		b.expect("eth0" + all)
		b.ask("10.2.3.4:5353", serviceType, dnsmessage.TypePTR)
		time.Sleep(2 * time.Second)
		b.expect("wlan0" + all2)
		// An answer that repeats the question, as ours to simple clients.
		answer := dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Questions: []dnsmessage.Question{question(serviceType, dnsmessage.TypePTR)}}
		p, err := answer.Pack()
		if err != nil {
			b.Fatal(err)
		}
		b.in <- packet{index: home.index, from: netip.MustParseAddrPort("192.168.1.77:5353"), data: p}
		b.ask("203.0.113.5:5353", serviceType, dnsmessage.TypePTR)
		b.ask("203.0.113.5:40000", serviceType, dnsmessage.TypePTR)
		time.Sleep(2 * time.Second)
		b.expect()
	})
}

// Two networks can have the same addresses.
func TestSameSubnet(t *testing.T) {
	other := link{"eth1", 8, []netip.Prefix{netip.MustParsePrefix("192.168.1.20/24")}}
	onBench(t, []link{home, other}, func(b *bench, _ func()) {
		b.settle()
		b.ask("192.168.1.77:5353", serviceType, dnsmessage.TypePTR)
		time.Sleep(2 * time.Second)
		b.expect("eth0" + all)
	})
}

// A printer called "Model 2.0" in the same message.
func TestDotInLabel(t *testing.T) {
	name := "\x09Model 2.0\x04_ipp\x04_tcp\x05local\x00"
	pack := func(q, known string) []byte {
		b := []byte{0, 0, 0, 0, 0, 2, 0, 2, 0, 0, 0, 0}
		b = append(b, name+"\x00\x21\x00\x01"...) // SRV
		b = append(b, q+"\x00\x0c\x00\x01"...)    // PTR
		for _, to := range []string{name, known} {
			b = append(b, q+"\x00\x0c\x00\x01\x00\x00\x11\x94\x00"+string(rune(len(to)))+to...)
		}
		return b
	}
	service := "\x0f_fibre-recorder\x04_tcp\x05local\x00"
	n := Service{ID: serverID, Name: func() string { return "NAS" }}.names()
	if q, ours := parse(pack(service, name), n); !ours || q.question.Name.String() != serviceType {
		t.Errorf("%+v, %v", q, ours)
	}
	if _, ours := parse(pack(service, "\x0eNAS [1a2b3c4d]"+service), n); ours {
		t.Error("the known answer after the printer was missed")
	}
}

// Who knows the answer doesn't get it again, unless it's about to forget it.
func TestKnownAnswers(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, _ func()) {
		b.settle()
		ask := func(want bool, name string, known ...dnsmessage.Resource) {
			t.Helper()
			b.ask("192.168.1.77:5353", name, dnsmessage.TypePTR, known...)
			time.Sleep(2 * time.Second)
			if got := b.take(); len(got) > 0 != want {
				t.Errorf("%s %v: %v", name, known, got)
			}
		}
		ask(false, serviceType, ptr(serviceType, "Other."+serviceType, 4500), ptr(serviceType, instance, 4000))
		ask(true, serviceType, ptr(serviceType, "Other."+serviceType, 4500))
		ask(true, serviceType, ptr(serviceType, instance, 2000))
		ask(false, metaQuery, ptr(metaQuery, serviceType, 4000))
		ask(true, metaQuery, ptr(serviceType, instance, 4000))
	})
}

func TestNotTooOften(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, _ func()) {
		b.settle()
		for range 100 {
			b.ask("192.168.1.77:5353", serviceType, dnsmessage.TypePTR)
			time.Sleep(50 * time.Millisecond)
		}
		got := b.take()
		if len(got) < 4 || len(got) > 5 {
			t.Errorf("%d answers in 5 s", len(got))
		}
		for i := range got[1:] {
			if d := got[i+1].at.Sub(got[i].at); d < time.Second {
				t.Errorf("%s between two answers", d)
			}
		}
	})
}

// dig and others that only speak normal DNS.
func TestSimpleClient(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, _ func()) {
		b.settle()
		b.ask("192.168.1.77:40000", serviceType, dnsmessage.TypePTR)
		got := b.expect("192.168.1.77:40000 PTR=10 SRV=10 TXT=10 A=10 PTR=10")
		if m := got[0]; m.ID != 7 || len(m.Questions) != 1 || m.Questions[0].Name.String() != serviceType {
			t.Errorf("%+v", m)
		}
	})
}

func TestNetworkChanges(t *testing.T) {
	onBench(t, nil, func(b *bench, _ func()) {
		b.expect()
		b.set(func() { b.nets = []link{home} }) // the cable is plugged in
		time.Sleep(20 * time.Second)
		b.expect("eth0"+all, "eth0"+all)
		b.set(func() { b.nets = []link{home, wifi} })
		time.Sleep(20 * time.Second)
		b.expect("wlan0"+all2, "wlan0"+all2) // nothing new on the other one
		moved := home
		moved.addrs = []netip.Prefix{netip.MustParsePrefix("192.168.1.11/24")}
		b.set(func() { b.nets = []link{moved} })
		time.Sleep(20 * time.Second)
		if got := b.expect("eth0"+all, "eth0"+all); got[0].Answers[3].Body.(*dnsmessage.AResource).A != [4]byte{192, 168, 1, 11} {
			t.Errorf("%+v", got[0])
		}
		moved.index = 7 // gone and back again, faster than we look
		b.set(func() { b.nets = []link{moved} })
		time.Sleep(20 * time.Second)
		b.expect("eth0"+all, "eth0"+all)
		if len(b.joined) != 1 || !b.joined[7] {
			t.Errorf("joined %v", b.joined)
		}
	})
}

func TestRename(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, _ func()) {
		b.settle()
		b.set(func() { b.name = "Cellar" })
		time.Sleep(20 * time.Second)
		got := b.expect("eth0"+bye, "eth0"+all, "eth0"+all)
		if old, now := got[0].Answers[1].Header.Name.String(), got[1].Answers[1].Header.Name.String(); old != instance || now != "Cellar [1a2b3c4d]."+serviceType {
			t.Errorf("%s is now %s", old, now)
		}
	})
}

// Only where the server can be reached, and by those who may.
func TestWhere(t *testing.T) {
	public := link{"eth1", 4, []netip.Prefix{netip.MustParsePrefix("203.0.113.7/24")}}
	both := link{"eth0", 2, []netip.Prefix{public.addrs[0], home.addrs[0]}}
	for listen, want := range map[string][]string{
		"0.0.0.0:8080":          {"eth0" + all, "wlan0" + all2},
		"[::]:8080":             {"eth0" + all, "wlan0" + all2},
		"192.168.1.10:8080":     {"eth0" + all},
		"10.2.0.5:8080":         {"wlan0" + all},
		"203.0.113.7:8080":      nil,
		"[2001:db8::1]:8080":    nil,
		"[::ffff:10.1.0.5]:808": {"wlan0" + all},
	} {
		onBenchAt(t, listen, []link{both, wifi, public}, func(b *bench, _ func()) {
			b.Log(listen)
			b.expect(want...)
		})
	}
}

// What couldn't be sent, e.g. because a network isn't ready yet, is sent later.
func TestNotReady(t *testing.T) {
	onBench(t, nil, func(b *bench, _ func()) {
		b.set(func() { b.nets, b.down = []link{home}, errors.New("no route to host") })
		time.Sleep(70 * time.Second) // between two looks at the networks
		b.set(func() { b.down = nil })
		time.Sleep(20 * time.Second)
		b.expect("eth0"+all, "eth0"+all)
		time.Sleep(time.Hour)
		b.expect()
	})
}

func TestSleep(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, _ func()) {
		b.settle()
		b.set(func() { b.slept = 2 * time.Hour })
		time.Sleep(20 * time.Second)
		b.expect("eth0"+all, "eth0"+all)
	})
}

func TestProblems(t *testing.T) {
	onBench(t, nil, func(b *bench, _ func()) {
		b.set(func() { b.nets, b.fail = []link{home, wifi}, errors.New("no such device") })
		time.Sleep(time.Hour)
		b.expect()
		for range 5 {
			b.in <- packet{err: errors.New("network is down")}
		}
		for _, text := range []string{"no such device", "network is down"} {
			if n := strings.Count(b.logs.String(), text); n != 1 {
				t.Errorf("%q logged %d times: %s", text, n, b.logs)
			}
		}
		b.set(func() { b.nets, b.fail = []link{home}, nil })
		time.Sleep(20 * time.Second)
		b.expect("eth0"+all, "eth0"+all)
	})
}

func TestNames(t *testing.T) {
	long := strings.Repeat("ü", 300)
	for name, want := range map[string]string{
		"NAS":            "NAS [1a2b3c4d]",
		"nas.example":    "nas example [1a2b3c4d]",
		"a\nb":           "a b [1a2b3c4d]",
		"Küche & Keller": "Küche & Keller [1a2b3c4d]",
		long:             strings.Repeat("ü", 26) + " [1a2b3c4d]",
		"":               " [1a2b3c4d]",
	} {
		n := Service{ID: serverID, Name: func() string { return name }, TLS: true}.names()
		if n.instance != want+"."+serviceType {
			t.Errorf("%q: %q", name, n.instance)
		}
		if n.txt[3] != "tls=1" || len(n.txt[2]) > 205 || !strings.HasPrefix("name="+name, n.txt[2]) {
			t.Errorf("%q: %q", name, n.txt)
		}
		if _, err := (answer{names: n, port: 1, addrs: wifi.ips()}).pack(); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func FuzzParse(f *testing.F) {
	n := Service{ID: serverID, Name: func() string { return "NAS" }}.names()
	for _, m := range []dnsmessage.Message{
		{Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(serviceType), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET | uniqueBit}}, Answers: []dnsmessage.Resource{ptr(serviceType, instance, 4500)}},
		{Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(host), Type: dnsmessage.TypeA, Class: dnsmessage.ClassANY}}},
	} {
		b, err := m.Pack()
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		q, ours := parse(b, n)
		if !ours {
			return
		}
		if _, err := (answer{names: n, port: 1, id: q.id, question: &q.question}).pack(); err != nil {
			t.Errorf("no answer to %+v: %v", q, err)
		}
	})
}
