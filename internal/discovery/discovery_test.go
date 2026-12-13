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

	"fibre-recorder/internal/clock"
)

const (
	serverID = "01900000-0000-7000-8000-00001a2b3c4d"
	instance = "NAS [1a2b3c4d]." + serviceType
	host     = "fibre-recorder-1a2b3c4d.local."
)

var (
	home = link{"eth0", []netip.Prefix{netip.MustParsePrefix("192.168.1.10/24")}}
	wifi = link{"wlan0", []netip.Prefix{netip.MustParsePrefix("10.1.0.5/16"), netip.MustParsePrefix("10.2.0.5/16")}}
)

// sent is a message of the responder.
type sent struct {
	at time.Duration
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
	start time.Time
	in    chan packet
	logs  *bytes.Buffer

	mu     sync.Mutex
	name   string
	nets   []link
	joined []string
	fail   error
	out    []sent
	closed chan struct{}
}

func (b *bench) links() ([]link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.nets), nil
}
func (b *bench) join(l link) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.joined = append(b.joined, l.name)
	return b.fail
}
func (b *bench) multicast(l link, m []byte) error { return b.record(l.name, m) }
func (b *bench) send(to netip.AddrPort, m []byte) error {
	return b.record(to.String(), m)
}
func (b *bench) record(to string, m []byte) error {
	s := sent{at: time.Since(b.start), to: to}
	if err := s.Unpack(m); err != nil {
		b.Errorf("an unreadable message: %v", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.out = append(b.out, s)
	return nil
}
func (b *bench) receive(p []byte) (int, netip.AddrPort, error) {
	select {
	case m := <-b.in:
		return copy(p, m.data), m.from, nil
	case <-b.closed:
		return 0, netip.AddrPort{}, net.ErrClosed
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

// ask sends a question, with what is known already.
func (b *bench) ask(from, name string, typ dnsmessage.Type, known ...dnsmessage.Resource) {
	b.Helper()
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 7},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}},
		Answers:   known,
	}
	p, err := m.Pack()
	if err != nil {
		b.Fatal(err)
	}
	b.in <- packet{netip.MustParseAddrPort(from), p}
}

func ptr(name, to string, ttl uint32) dnsmessage.Resource {
	return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: ttl},
		Body: &dnsmessage.PTRResource{PTR: dnsmessage.MustNewName(to)}}
}

func onBench(t *testing.T, nets []link, f func(b *bench, stop func())) {
	synctest.Test(t, func(t *testing.T) {
		b := &bench{T: t, start: time.Now(), in: make(chan packet), logs: &bytes.Buffer{}, name: "NAS", nets: nets, closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			run(ctx, Service{ID: serverID, Name: func() string { b.mu.Lock(); defer b.mu.Unlock(); return b.name }, Port: 8080}, b, clock.Real{},
				slog.New(slog.NewTextHandler(b.logs, nil)))
		}()
		stop := func() { cancel(); <-done }
		defer stop()
		f(b, stop)
	})
}

const (
	all = " PTR=4500 SRV=120! TXT=4500! A=120!"
	bye = " PTR=0 SRV=0! TXT=0! A=0!"
)

func TestAnnounces(t *testing.T) {
	onBench(t, []link{home, wifi}, func(b *bench, stop func()) {
		got := b.expect("eth0"+all, "wlan0"+all+" A=120!")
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
		b.expect("eth0"+all, "wlan0"+all+" A=120!")
		time.Sleep(time.Hour)
		b.expect()
		stop()
		b.expect("eth0"+bye, "wlan0"+bye+" A=0!")
	})
}

func TestAnswers(t *testing.T) {
	onBench(t, []link{home, wifi}, func(b *bench, _ func()) {
		time.Sleep(time.Minute)
		b.take()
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
		b.expect("eth0 PTR=4500" + all)
		b.ask("10.2.3.4:5353", serviceType, dnsmessage.TypePTR)
		time.Sleep(2 * time.Second)
		b.expect("wlan0" + all + " A=120!")
		// An answer that repeats the question, as ours to simple clients.
		answer := dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(serviceType), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET}}}
		p, err := answer.Pack()
		if err != nil {
			b.Fatal(err)
		}
		b.in <- packet{netip.MustParseAddrPort("192.168.1.77:5353"), p}
		b.ask("203.0.113.5:5353", serviceType, dnsmessage.TypePTR)
		b.ask("203.0.113.5:40000", serviceType, dnsmessage.TypePTR)
		time.Sleep(2 * time.Second)
		b.expect()
	})
}

// Who knows the answer doesn't get it again, unless it's about to forget it.
func TestKnownAnswers(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, _ func()) {
		time.Sleep(time.Minute)
		b.take()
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
		time.Sleep(time.Minute)
		b.take()
		for range 100 {
			b.ask("192.168.1.77:5353", serviceType, dnsmessage.TypePTR)
			time.Sleep(50 * time.Millisecond)
		}
		got := b.take()
		if len(got) < 4 || len(got) > 5 {
			t.Errorf("%d answers in 5 s", len(got))
		}
		for i := range got[1:] {
			if d := got[i+1].at - got[i].at; d < time.Second {
				t.Errorf("%s between two answers", d)
			}
		}
	})
}

// dig and others that only speak normal DNS.
func TestSimpleClient(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, _ func()) {
		time.Sleep(time.Minute)
		b.take()
		b.ask("192.168.1.77:40000", serviceType, dnsmessage.TypePTR)
		got := b.expect("192.168.1.77:40000 PTR=10 SRV=10 TXT=10 A=10")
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
		b.expect("wlan0"+all+" A=120!", "wlan0"+all+" A=120!") // nothing new on the other one
		moved := home
		moved.addrs = []netip.Prefix{netip.MustParsePrefix("192.168.1.11/24")}
		b.set(func() { b.nets = []link{moved} })
		time.Sleep(20 * time.Second)
		if got := b.expect("eth0"+all, "eth0"+all); got[0].Answers[3].Body.(*dnsmessage.AResource).A != [4]byte{192, 168, 1, 11} {
			t.Errorf("%+v", got[0])
		}
		if !slices.Equal(b.joined, []string{"eth0", "wlan0", "eth0"}) {
			t.Errorf("joined %v", b.joined)
		}
	})
}

func TestRename(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, _ func()) {
		time.Sleep(time.Minute)
		b.take()
		b.set(func() { b.name = "Cellar" })
		time.Sleep(20 * time.Second)
		got := b.expect("eth0"+bye, "eth0"+all, "eth0"+all)
		if old, now := got[0].Answers[1].Header.Name.String(), got[1].Answers[1].Header.Name.String(); old != instance || now != "Cellar [1a2b3c4d]."+serviceType {
			t.Errorf("%s is now %s", old, now)
		}
	})
}

func TestNoMulticast(t *testing.T) {
	onBench(t, []link{home}, func(b *bench, stop func()) {
		stop()
		b.closed = make(chan struct{})
		b.take()
		b.fail = errors.New("no such device")
		b.logs.Reset()
		ctx, cancel := context.WithCancel(b.Context())
		defer cancel()
		go run(ctx, Service{ID: serverID, Name: func() string { return "NAS" }, Port: 8080}, b, clock.Real{}, slog.New(slog.NewTextHandler(b.logs, nil)))
		time.Sleep(time.Hour)
		b.expect()
		if n := strings.Count(b.logs.String(), "no such device"); n != 1 {
			t.Errorf("logged %d times: %s", n, b.logs)
		}
		b.set(func() { b.fail = nil })
		time.Sleep(20 * time.Second)
		b.expect("eth0"+all, "eth0"+all)
		cancel()
		synctest.Wait()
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
		if _, err := (answer{names: n, port: 1, addrs: wifi.ips(), meta: true}).pack(); err != nil {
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
		if _, err := (answer{names: n, port: 1, meta: q.meta, id: q.id, question: &q.question}).pack(); err != nil {
			t.Errorf("no answer to %+v: %v", q, err)
		}
	})
}
