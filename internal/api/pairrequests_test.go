package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/config"
)

type asked struct {
	ID, Secret, Number string
}

// ask makes a pair request from client, and returns it.
func (f *fixture) ask(t *testing.T, person, client string) asked {
	t.Helper()
	rec := f.do("POST", "/api/v1/pair-requests", "", `{"device_name":"Apple TV","person_name":"`+person+`"}`, from(client))
	if rec.Code != http.StatusCreated {
		t.Fatalf("ask: %d %s", rec.Code, rec.Body)
	}
	return decode[asked](t, rec.Body.String())
}

// wait waits for a request once, as its device.
func (f *fixture) wait(a asked, secret string) *httptest.ResponseRecorder {
	return f.do("POST", "/api/v1/pair-requests/"+a.ID+"/wait", "", `{"secret":"`+secret+`"}`)
}

// approve approves a request with number, as the device of token.
func (f *fixture) approve(a asked, token, number string) *httptest.ResponseRecorder {
	return f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", token, `{"number":"`+number+`"}`)
}

// wrongNumber is the i-th number that isn't the request's.
func wrongNumber(a asked, i int) string {
	n := fmt.Sprintf("%06d", i)
	if n == a.Number {
		n = fmt.Sprintf("%06d", 999_999-i)
	}
	return n
}

// waiting returns once a wait for a request has begun.
func (f *fixture) waiting() {
	for f.clk.Waiters() < 1 {
		time.Sleep(time.Millisecond)
	}
}

func TestPairRequestFlow(t *testing.T) {
	f := newFixture(t, nil)
	ada, adaToken := f.pair(t, "Ada")
	a := f.ask(t, "Ada", lanClient)
	if len(a.Number) != 6 || len(a.Secret) < 40 {
		t.Fatalf("%+v", a)
	}

	// Paired devices see it, without its number or secret.
	rec := f.do("GET", "/api/v1/pair-requests", adaToken, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"number"`) || strings.Contains(rec.Body.String(), a.Secret) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	list := decode[struct {
		Items []pairRequestJSON
	}](t, rec.Body.String())
	if len(list.Items) != 1 || list.Items[0].ID != a.ID || list.Items[0].DeviceName != "Apple TV" ||
		list.Items[0].PersonName != "Ada" || list.Items[0].Client != "192.168.1.10" ||
		!list.Items[0].ExpiresAt.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("list: %s", rec.Body)
	}

	// Only the number the new device shows approves it.
	wantProblem(t, f.approve(a, adaToken, wrongNumber(a, 0)), http.StatusForbidden, "number_wrong")
	if rec := f.approve(a, adaToken, a.Number); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.approve(a, adaToken, a.Number), http.StatusNotFound, "pair_request_gone")

	// The secret is needed, and the token comes once.
	wantProblem(t, f.wait(a, "x"+a.Secret), http.StatusNotFound, "pair_request_gone")
	rec = f.wait(a, a.Secret)
	if rec.Code != http.StatusCreated {
		t.Fatalf("wait: %d %s", rec.Code, rec.Body)
	}
	paired := decode[struct {
		DeviceID string `json:"device_id"`
		Token    string
		Person   struct{ ID, Name string }
	}](t, rec.Body.String())
	if !strings.HasPrefix(paired.Token, "frd_") || paired.Person.ID != ada.Person.ID {
		t.Fatalf("paired: %s", rec.Body)
	}
	if rec := f.do("GET", "/api/v1/info", paired.Token, ""); rec.Code != http.StatusOK {
		t.Errorf("the new token: %d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.wait(a, a.Secret), http.StatusNotFound, "pair_request_gone")
	for _, secret := range []string{a.Secret, a.Number, paired.Token} {
		if strings.Contains(f.logs.String(), secret) {
			t.Errorf("a secret in the log: %s", f.logs.String())
		}
	}
	if rec := f.do("GET", "/api/v1/pair-requests", adaToken, ""); !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Errorf("still listed: %s", rec.Body)
	}
}

// Somebody's name is theirs (decision 34b): only they or the admin approve it.
func TestPairRequestPerson(t *testing.T) {
	f := newFixture(t, nil)
	_, adaToken := f.pair(t, "Ada")
	bob, _ := f.pair(t, "Bob")

	a := f.ask(t, "bob", lanClient)
	wantProblem(t, f.approve(a, adaToken, a.Number), http.StatusConflict, "person_taken")
	if rec := f.approve(a, f.admin, a.Number); rec.Code != http.StatusNoContent {
		t.Fatalf("the admin: %d %s", rec.Code, rec.Body)
	}
	rec := f.wait(a, a.Secret)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), bob.Person.ID) {
		t.Fatalf("bob's: %d %s", rec.Code, rec.Body)
	}

	// Somebody new is fine, and the probe for a name doesn't make one.
	a = f.ask(t, "Cy", lanClient)
	if rec := f.approve(a, adaToken, a.Number); rec.Code != http.StatusNoContent {
		t.Fatalf("new: %d %s", rec.Code, rec.Body)
	}
	var people int
	if err := f.db.QueryRow(`SELECT count(*) FROM people WHERE name = 'Cy'`).Scan(&people); err != nil || people != 0 {
		t.Fatalf("Cy is there before pairing: %d %v", people, err)
	}
	if rec := f.wait(a, a.Secret); rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"Cy"`) {
		t.Fatalf("Cy: %d %s", rec.Code, rec.Body)
	}
}

func TestPairRequestDenyAndVoid(t *testing.T) {
	f := newFixture(t, nil)
	_, token := f.pair(t, "Ada")

	a := f.ask(t, "Eve", lanClient)
	if rec := f.do("DELETE", "/api/v1/pair-requests/"+a.ID, token, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("deny: %d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.wait(a, a.Secret), http.StatusForbidden, "pair_request_denied")
	wantProblem(t, f.wait(a, a.Secret), http.StatusNotFound, "pair_request_gone")
	wantProblem(t, f.do("DELETE", "/api/v1/pair-requests/"+a.ID, token, ""), http.StatusNotFound, "pair_request_gone")

	// Three wrong numbers void it.
	a = f.ask(t, "Eve", lanClient)
	for i := range 3 {
		wantProblem(t, f.approve(a, token, wrongNumber(a, i)), http.StatusForbidden, "number_wrong")
	}
	wantProblem(t, f.approve(a, token, a.Number), http.StatusNotFound, "pair_request_gone")
	wantProblem(t, f.wait(a, a.Secret), http.StatusNotFound, "pair_request_gone")

	// It expires.
	a = f.ask(t, "Eve", "192.168.1.11:50000")
	f.clk.Advance(10 * time.Minute)
	wantProblem(t, f.approve(a, token, a.Number), http.StatusNotFound, "pair_request_gone")
}

// A device that waits gets "pending" when the wait is over, and the token as
// soon as it's approved.
func TestPairRequestWaits(t *testing.T) {
	f := newFixture(t, nil)
	_, token := f.pair(t, "Ada")
	a := f.ask(t, "Ada", lanClient)
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- f.wait(a, a.Secret) }()
	f.waiting()
	f.clk.Advance(waitFor)
	rec := <-done
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"pending"`) {
		t.Fatalf("pending: %d %s", rec.Code, rec.Body)
	}

	go func() { done <- f.wait(a, a.Secret) }()
	f.waiting()
	if rec := f.approve(a, token, a.Number); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if rec := <-done; rec.Code != http.StatusCreated {
		t.Fatalf("paired: %d %s", rec.Code, rec.Body)
	}
}

// One wait at a time: a new one ends the one before, which gets "pending".
func TestPairRequestOneWait(t *testing.T) {
	f := newFixture(t, nil)
	_, token := f.pair(t, "Ada")
	a := f.ask(t, "Ada", lanClient)
	first, second := make(chan *httptest.ResponseRecorder), make(chan *httptest.ResponseRecorder)
	go func() { first <- f.wait(a, a.Secret) }()
	f.waiting()
	go func() { second <- f.wait(a, a.Secret) }()
	if rec := <-first; rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pending") {
		t.Fatalf("the first: %d %s", rec.Code, rec.Body)
	}
	f.waiting()
	if rec := f.approve(a, token, a.Number); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if rec := <-second; rec.Code != http.StatusCreated {
		t.Fatalf("the second: %d %s", rec.Code, rec.Body)
	}
}

// A request whose approver was revoked before its device came for the token
// is turned down.
func TestPairRequestApproverRevoked(t *testing.T) {
	f := newFixture(t, nil)
	ada, token := f.pair(t, "Ada")
	a := f.ask(t, "Ada", lanClient)
	if rec := f.approve(a, token, a.Number); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("DELETE", "/api/v1/devices/"+ada.ID, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.wait(a, a.Secret), http.StatusForbidden, "pair_request_denied")
}

func TestPairRequestBadBodies(t *testing.T) {
	f := newFixture(t, nil)
	_, token := f.pair(t, "Ada")
	a := f.ask(t, "Ada", lanClient)
	for _, body := range []string{`{}`, `{"number":null}`, `{"number":"12345"}`, `{"number":"1234567"}`, `{"number":"12a456"}`} {
		wantProblem(t, f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", token, body), http.StatusBadRequest, "invalid_request")
	}
	wantProblem(t, f.do("POST", "/api/v1/pair-requests/"+a.ID+"/wait", "", `{}`), http.StatusBadRequest, "invalid_request")
	// None of them counted as a wrong number.
	if rec := f.approve(a, token, a.Number); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
}

// At most 3 requests from one address, and 10 in all.
func TestPairRequestLimits(t *testing.T) {
	f := newFixture(t, nil)
	tryAsk := func(client string) *httptest.ResponseRecorder {
		return f.do("POST", "/api/v1/pair-requests", "", `{"device_name":"x","person_name":"Ada"}`, from(client))
	}
	for range 3 {
		f.ask(t, "Ada", lanClient)
	}
	wantProblem(t, tryAsk(lanClient), http.StatusConflict, "limit_reached")
	wantProblem(t, f.do("POST", "/api/v1/pair-requests", "", `{"device_name":"","person_name":"Ada"}`, from("192.168.1.20:1")), http.StatusBadRequest, "invalid_request")
	for i := 3; i < 10; i++ { // one each from 7 more addresses
		f.ask(t, "Ada", fmt.Sprintf("192.168.1.%d:1", 30+i))
	}
	wantProblem(t, tryAsk("192.168.1.99:1"), http.StatusConflict, "limit_reached")

	// Those turned down don't count, though their devices haven't heard yet.
	_, token := f.pair(t, "Ada")
	rec := f.do("GET", "/api/v1/pair-requests", token, "")
	for _, r := range decode[struct{ Items []pairRequestJSON }](t, rec.Body.String()).Items {
		if rec := f.do("DELETE", "/api/v1/pair-requests/"+r.ID, token, ""); rec.Code != http.StatusNoContent {
			t.Fatalf("deny: %d %s", rec.Code, rec.Body)
		}
	}
	f.ask(t, "Ada", "192.168.1.99:1")
}

// Each request counts against the address, so one can't send many.
func TestPairRequestsCountAsFailures(t *testing.T) {
	f := newFixture(t, nil)
	for range 3 {
		f.ask(t, "Ada", lanClient)
	}
	f.clk.Advance(10 * time.Minute) // they expire, the failures don't
	for range 7 {
		f.do("POST", "/api/v1/pair", "", `{"code":"000000","device_name":"x","person_name":"y"}`)
	}
	wantProblem(t, f.do("POST", "/api/v1/pair-requests", "", `{"device_name":"x","person_name":"Ada"}`), http.StatusTooManyRequests, "too_many_failures")
}

func TestPairRequestsFromInternet(t *testing.T) {
	behind := func(allow bool) *fixture {
		return newFixture(t, func(c *config.Config) {
			c.Exposure, c.TrustedProxies, c.Pairing.RequestsFromInternet = "internet", []string{"192.168.1.2/32"}, allow
		})
	}
	proxied := []func(*http.Request){from("192.168.1.2:443"), header("X-Forwarded-For", "203.0.113.7"), header("X-Forwarded-Proto", "https")}
	body := `{"device_name":"x","person_name":"Ada"}`
	wantProblem(t, behind(false).do("POST", "/api/v1/pair-requests", "", body, proxied...), http.StatusNotFound, "not_found")
	f := behind(true)
	rec := f.do("POST", "/api/v1/pair-requests", "", body, proxied...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("allowed: %d %s", rec.Code, rec.Body)
	}
	a := decode[asked](t, rec.Body.String())
	if rec := f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", f.admin, `{"number":"`+a.Number+`"}`, proxied...); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}

	// Switched off (a reload), nothing goes any more, also not the approved one.
	f.cfg.Pairing.RequestsFromInternet = false
	for _, call := range [][3]string{
		{"GET", "/api/v1/pair-requests", f.admin},
		{"DELETE", "/api/v1/pair-requests/" + a.ID, f.admin},
		{"POST", "/api/v1/pair-requests/" + a.ID + "/approve", f.admin},
		{"POST", "/api/v1/pair-requests/" + a.ID + "/wait", ""},
	} {
		body := ""
		switch {
		case strings.HasSuffix(call[1], "/approve"):
			body = `{"number":"` + a.Number + `"}`
		case strings.HasSuffix(call[1], "/wait"):
			body = `{"secret":"` + a.Secret + `"}`
		}
		wantProblem(t, f.do(call[0], call[1], call[2], body, proxied...), http.StatusNotFound, "not_found")
	}
}

// Paired devices hear of requests on the event channel, also of those made
// before it opened.
func TestPairRequestEvents(t *testing.T) {
	f := newFixture(t, nil)
	_, token := f.pair(t, "Ada")
	first := f.ask(t, "Ada", lanClient)
	events := f.listen(t, token, "")
	isRequest := func(id string) func(sse) bool {
		return func(e sse) bool { return e.kind == "pair_request" && strings.Contains(e.data, id) }
	}
	until(t, events, isRequest(first.ID))
	second := f.ask(t, "Bo", lanClient)
	e := until(t, events, isRequest(second.ID))
	var shown map[string]any
	if err := json.Unmarshal([]byte(e.data), &shown); err != nil || shown["number"] != nil || shown["device_name"] != "Apple TV" {
		t.Fatalf("%v %s", err, e.data)
	}
	if rec := f.do("DELETE", "/api/v1/pair-requests/"+first.ID, token, ""); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	until(t, events, func(e sse) bool { return e.kind == "pair_request_removed" && strings.Contains(e.data, first.ID) })
}
