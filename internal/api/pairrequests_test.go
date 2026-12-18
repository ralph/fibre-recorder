package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/config"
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

func TestPairRequestFlow(t *testing.T) {
	f := newFixture(t, nil)
	ada, adaToken := f.pair(t, "Ada")
	a := f.ask(t, "Ada", lanClient)
	if len(a.Number) != 6 || len(a.Secret) < 40 {
		t.Fatalf("%+v", a)
	}

	// Paired devices see it, without its number or secret.
	rec := f.do("GET", "/api/v1/pair-requests", adaToken, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), a.Number) || strings.Contains(rec.Body.String(), a.Secret) {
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
	wrong := "000000"
	if a.Number == wrong {
		wrong = "000001"
	}
	wantProblem(t, f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", adaToken, `{"number":"`+wrong+`"}`), http.StatusForbidden, "number_wrong")
	if rec := f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", adaToken, `{"number":"`+a.Number+`"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", adaToken, `{"number":"`+a.Number+`"}`), http.StatusNotFound, "pair_request_gone")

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
	approve := func(a asked, token string) *httptest.ResponseRecorder {
		return f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", token, `{"number":"`+a.Number+`"}`)
	}

	a := f.ask(t, "bob", lanClient)
	wantProblem(t, approve(a, adaToken), http.StatusConflict, "person_taken")
	if rec := approve(a, f.admin); rec.Code != http.StatusNoContent {
		t.Fatalf("the admin: %d %s", rec.Code, rec.Body)
	}
	rec := f.wait(a, a.Secret)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), bob.Person.ID) {
		t.Fatalf("bob's: %d %s", rec.Code, rec.Body)
	}

	// Somebody new is fine, and the probe for a name doesn't make one.
	a = f.ask(t, "Cy", lanClient)
	if rec := approve(a, adaToken); rec.Code != http.StatusNoContent {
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
		number := "00000" + string(rune('0'+i))
		if number == a.Number {
			number = "99999" + string(rune('0'+i))
		}
		wantProblem(t, f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", token, `{"number":"`+number+`"}`), http.StatusForbidden, "number_wrong")
	}
	wantProblem(t, f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", token, `{"number":"`+a.Number+`"}`), http.StatusNotFound, "pair_request_gone")
	wantProblem(t, f.wait(a, a.Secret), http.StatusNotFound, "pair_request_gone")

	// It expires.
	a = f.ask(t, "Eve", "192.168.1.11:50000")
	f.clk.Advance(10 * time.Minute)
	wantProblem(t, f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", token, `{"number":"`+a.Number+`"}`), http.StatusNotFound, "pair_request_gone")
}

// A device that waits gets "pending" when the wait is over, and the token as
// soon as it's approved.
func TestPairRequestWaits(t *testing.T) {
	f := newFixture(t, nil)
	_, token := f.pair(t, "Ada")
	a := f.ask(t, "Ada", lanClient)
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- f.wait(a, a.Secret) }()
	for f.clk.Waiters() < 2 { // the wait and the request's expiry
		time.Sleep(time.Millisecond)
	}
	f.clk.Advance(waitFor)
	rec := <-done
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"pending"`) {
		t.Fatalf("pending: %d %s", rec.Code, rec.Body)
	}

	go func() { done <- f.wait(a, a.Secret) }()
	for f.clk.Waiters() < 2 {
		time.Sleep(time.Millisecond)
	}
	if rec := f.do("POST", "/api/v1/pair-requests/"+a.ID+"/approve", token, `{"number":"`+a.Number+`"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if rec := <-done; rec.Code != http.StatusCreated {
		t.Fatalf("paired: %d %s", rec.Code, rec.Body)
	}
}

func TestPairRequestLimits(t *testing.T) {
	f := newFixture(t, nil)
	for range 3 {
		f.ask(t, "Ada", lanClient)
	}
	wantProblem(t, f.do("POST", "/api/v1/pair-requests", "", `{"device_name":"x","person_name":"Ada"}`), http.StatusConflict, "limit_reached")
	wantProblem(t, f.do("POST", "/api/v1/pair-requests", "", `{"device_name":"","person_name":"Ada"}`, from("192.168.1.20:1")), http.StatusBadRequest, "invalid_request")
	for i := range 7 {
		f.ask(t, "Ada", fmt.Sprintf("192.168.1.%d:1", 30+i))
	}
	wantProblem(t, f.do("POST", "/api/v1/pair-requests", "", `{"device_name":"x","person_name":"Ada"}`, from("192.168.1.99:1")), http.StatusConflict, "limit_reached")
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
	if rec := behind(true).do("POST", "/api/v1/pair-requests", "", body, proxied...); rec.Code != http.StatusCreated {
		t.Fatalf("allowed: %d %s", rec.Code, rec.Body)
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
