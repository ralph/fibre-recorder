package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
)

func decode[T any](t *testing.T, body string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	return v
}

type problemJSON struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
	Code   string `json:"code"`
}

func wantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	res := rec.Result()
	var p problemJSON
	json.NewDecoder(res.Body).Decode(&p)
	if res.StatusCode != status || p.Status != status || p.Code != code || p.Type != "about:blank" ||
		res.Header.Get("Content-Type") != "application/problem+json" {
		t.Fatalf("got %d %+v (%s), want %d %q", res.StatusCode, p, res.Header.Get("Content-Type"), status, code)
	}
}

func TestPairingFlow(t *testing.T) {
	f := newFixture(t, nil)

	// The admin asks for a code, a new client redeems it.
	rec := f.do("POST", "/api/v1/pairing-codes", f.admin, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("pairing-codes: %d %s", rec.Code, rec.Body)
	}
	code := decode[struct{ Code string }](t, rec.Body.String()).Code
	rec = f.do("POST", "/api/v1/pair", "", `{"code":"`+code+`","device_name":"Fibre Tuner","person_name":"Ada"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("pair: %d %s", rec.Code, rec.Body)
	}
	paired := decode[struct {
		DeviceID string `json:"device_id"`
		Token    string `json:"token"`
	}](t, rec.Body.String())
	if paired.DeviceID == "" || !strings.HasPrefix(paired.Token, "frd_") {
		t.Fatalf("pair response %s", rec.Body)
	}
	if strings.Contains(f.logs.String(), paired.Token) || strings.Contains(f.logs.String(), code) {
		t.Errorf("token or code in the log: %s", f.logs.String())
	}

	// The device token works, and a paired device can pair another.
	if rec := f.do("POST", "/api/v1/pairing-codes", paired.Token, ""); rec.Code != http.StatusCreated {
		t.Errorf("device token: %d %s", rec.Code, rec.Body)
	}
	rec = f.do("GET", "/api/v1/devices", paired.Token, "")
	list := decode[struct {
		Items []struct {
			ID, Name   string
			LastSeenAt *string `json:"last_seen_at"`
		}
	}](t, rec.Body.String())
	if rec.Code != http.StatusOK || len(list.Items) != 1 || list.Items[0].Name != "Fibre Tuner" || list.Items[0].LastSeenAt == nil {
		t.Fatalf("devices: %d %s", rec.Code, rec.Body)
	}

	// Revoking signs the device out.
	if rec := f.do("DELETE", "/api/v1/devices/"+paired.DeviceID, paired.Token, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("a device revoking itself: %d %s", rec.Code, rec.Body)
	}
	if want := `by="device ` + paired.DeviceID + `"`; !strings.Contains(f.logs.String(), want) {
		t.Errorf("revocation log lacks %s: %s", want, f.logs.String())
	}
	wantProblem(t, f.do("GET", "/api/v1/info", paired.Token, ""), http.StatusUnauthorized, "token_invalid")
	wantProblem(t, f.do("DELETE", "/api/v1/devices/"+paired.DeviceID, f.admin, ""), http.StatusNotFound, "not_found")
}

func TestPairRejects(t *testing.T) {
	f := newFixture(t, nil)
	wantProblem(t, f.do("POST", "/api/v1/pair", "", `{"code":"123456","device_name":"x","person_name":"Ada"}`), http.StatusForbidden, "pairing_code_invalid")
	wantProblem(t, f.do("POST", "/api/v1/pair", "", `{"code":"123456","device_name":"x","person_name":"Ada","admin":true}`), http.StatusBadRequest, "invalid_request")
	wantProblem(t, f.do("POST", "/api/v1/pair", "", `{"code":"123456"} {}`), http.StatusBadRequest, "invalid_request")
	wantProblem(t, f.do("POST", "/api/v1/pair", "", `{"code":"123456","device_name":"`+strings.Repeat("x", 70<<10)+`"}`), http.StatusRequestEntityTooLarge, "body_too_large")
	code, _, _ := f.auth.NewPairingCode(t.Context(), "")
	wantProblem(t, f.do("POST", "/api/v1/pair", "", `{"code":"`+code+`","device_name":"","person_name":"Ada"}`), http.StatusBadRequest, "invalid_request")
	if rec := f.do("POST", "/api/v1/pair", "", `{"code":"`+code+`","device_name":"ok","person_name":"Ada"}`); rec.Code != http.StatusCreated {
		t.Errorf("a bad name must not use up the code: %d %s", rec.Code, rec.Body)
	}
}

func TestAuthFailuresAreLimitedAndLogged(t *testing.T) {
	f := newFixture(t, nil)
	wantProblem(t, f.do("GET", "/api/v1/info", "", ""), http.StatusUnauthorized, "unauthorized")
	for range auth.MaxFailures {
		rec := f.do("GET", "/api/v1/info", "frd_wrong", "")
		wantProblem(t, rec, http.StatusUnauthorized, "token_invalid")
		if !strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
			t.Fatal("401 without WWW-Authenticate")
		}
	}
	if !strings.Contains(f.logs.String(), `level=WARN msg="authentication failed" client=192.168.1.10 route="GET /api/v1/info"`) {
		t.Errorf("no fail2ban line in %s", f.logs.String())
	}
	if strings.Contains(f.logs.String(), "frd_wrong") {
		t.Error("the wrong token was logged")
	}
	rec := f.do("GET", "/api/v1/info", f.admin, "")
	wantProblem(t, rec, http.StatusTooManyRequests, "too_many_failures")
	if rec.Header().Get("Retry-After") != "900" {
		t.Errorf("Retry-After %q", rec.Header().Get("Retry-After"))
	}
	wantProblem(t, f.do("POST", "/api/v1/pair", "", `{"code":"1","device_name":"x","person_name":"Ada"}`), http.StatusTooManyRequests, "too_many_failures")
	if rec := f.do("GET", "/api/v1/info", "", "", from("192.168.1.11:5000"), header("Authorization", "bearer "+f.admin)); rec.Code != http.StatusOK {
		t.Errorf("another client: %d", rec.Code)
	}
}

func TestDevicesPagingAndETag(t *testing.T) {
	f := newFixture(t, nil)
	for _, name := range []string{"a", "b", "c"} {
		code, _, _ := f.auth.NewPairingCode(t.Context(), "")
		if _, _, err := f.auth.Pair(t.Context(), code, name, "Ada"); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		Items      []struct{ Name string }
		NextCursor string `json:"next_cursor"`
	}
	rec := f.do("GET", "/api/v1/devices?limit=2", f.admin, "")
	p1 := decode[page](t, rec.Body.String())
	if len(p1.Items) != 2 || p1.Items[0].Name != "a" || p1.NextCursor == "" {
		t.Fatalf("page 1: %s", rec.Body)
	}
	etag := rec.Header().Get("ETag")
	if rec := f.do("GET", "/api/v1/devices?limit=2", f.admin, "", header("If-None-Match", etag)); rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Errorf("If-None-Match: %d", rec.Code)
	}
	rec = f.do("GET", "/api/v1/devices?limit=2&cursor="+p1.NextCursor, f.admin, "")
	p2 := decode[page](t, rec.Body.String())
	if len(p2.Items) != 1 || p2.Items[0].Name != "c" || p2.NextCursor != "" {
		t.Fatalf("page 2: %s", rec.Body)
	}
	wantProblem(t, f.do("GET", "/api/v1/devices?limit=0", f.admin, ""), http.StatusBadRequest, "invalid_request")
	wantProblem(t, f.do("GET", "/api/v1/devices?cursor=!!", f.admin, ""), http.StatusBadRequest, "invalid_request")
}

func TestInfo(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.PublicURL = "https://tv.example.invalid" })
	rec := f.do("GET", "/api/v1/info", f.admin, "")
	body := rec.Body.String()
	for _, want := range []string{`"server_id":"test-server-id"`, `"name":"Test Recorder"`, `"public_url":"https://tv.example.invalid"`,
		`"person":{"id":"admin","name":"admin"}`, `"separate":false`, `"exposure":"lan"`, `"sources":["m3u"]`, `"protocols":["ts","hls"]`, `"record_now":true`, `"watch_while_recording":true`, `"series":true`, `"max_concurrent":2`, `"max_duration_seconds":43200`} {
		if !strings.Contains(body, want) {
			t.Errorf("info lacks %s: %s", want, body)
		}
	}
}

func TestUnknownAPIPath(t *testing.T) {
	f := newFixture(t, nil)
	wantProblem(t, f.do("GET", "/api/v1/nothing", f.admin, ""), http.StatusNotFound, "not_found")
}

func TestBadJSONIsNotEchoed(t *testing.T) {
	f := newFixture(t, nil)
	for _, body := range []string{`{"123456": "x"}`, `{"code": 123456, "name": "x"}`, `{"code": "123456"`, `123456`, ``} {
		rec := f.do("POST", "/api/v1/pair", "", body)
		wantProblem(t, rec, http.StatusBadRequest, "invalid_request")
		if strings.Contains(rec.Body.String(), "123456") {
			t.Errorf("body %s: the response quotes it: %s", body, rec.Body)
		}
	}
}

func TestPairPerson(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.Recording.Separate = true })
	_, ada := f.pair(t, "Ada")
	_, ben := f.pair(t, "Ben")
	code := decode[struct{ Code string }](t, f.do("POST", "/api/v1/pairing-codes", ada, "").Body.String()).Code
	wantProblem(t, f.do("POST", "/api/v1/pair", "", `{"code":"`+code+`","device_name":"x","person_name":"Ben"}`), http.StatusConflict, "person_taken")
	wantProblem(t, f.do("POST", "/api/v1/pair", "", `{"code":"`+code+`","device_name":"x"}`), http.StatusBadRequest, "invalid_request")
	type person struct{ ID, Name string }
	me := decode[struct {
		Person   person
		Separate bool
	}](t, f.do("GET", "/api/v1/info", ada, "").Body.String())
	again := decode[struct{ Person person }](t, f.do("POST", "/api/v1/pair", "", `{"code":"`+code+`","device_name":"x","person_name":"ada"}`).Body.String())
	if me.Person.Name != "Ada" || again.Person != me.Person || !me.Separate {
		t.Errorf("%+v, then %+v", me, again)
	}
	devices := decode[struct{ Items []struct{ Person person } }](t, f.do("GET", "/api/v1/devices", ben, "").Body.String()).Items
	if len(devices) != 3 || devices[0].Person != me.Person || devices[1].Person.Name != "Ben" || devices[2].Person != me.Person {
		t.Errorf("%+v", devices)
	}
}

func TestProof(t *testing.T) {
	f := newFixture(t, nil)
	d, token := f.pair(t, "Ada")
	nonce := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	body := func(id, nonce string) string {
		b, _ := json.Marshal(map[string]string{"device_id": id, "nonce": nonce})
		return string(b)
	}
	ask := func(host string) proofJSON {
		t.Helper()
		rec := f.do("POST", "/api/v1/proof", "", body(d.ID, nonce), func(r *http.Request) { r.Host = host })
		if rec.Code != http.StatusOK {
			t.Fatalf("proof: %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), token) {
			t.Fatal("the token in the answer")
		}
		return decode[proofJSON](t, rec.Body.String())
	}

	// The device can check it with its own token, for this address only.
	want := auth.ProofFor(token, "test-server-id", d.ID, "192.168.1.20:8080", nonce, false)
	if got := ask("192.168.1.20:8080"); got != (proofJSON{"test-server-id", want, false}) {
		t.Errorf("proof %+v, want %s", got, want)
	}
	if ask("tv.example.invalid").Proof == want {
		t.Error("the same proof for another address")
	}
	if auth.ProofFor("frd_other", "test-server-id", d.ID, "192.168.1.20:8080", nonce, false) == want {
		t.Error("another token makes the same proof")
	}

	// Revoked: still a proof, which says so and can't be changed to say otherwise.
	if err := f.auth.Revoke(t.Context(), d.ID); err != nil {
		t.Fatal(err)
	}
	revoked := auth.ProofFor(token, "test-server-id", d.ID, "192.168.1.20:8080", nonce, true)
	if got := ask("192.168.1.20:8080"); got != (proofJSON{"test-server-id", revoked, true}) || revoked == want {
		t.Errorf("revoked: %+v", got)
	}

	// Unknown devices count as failures; bad nonces don't get that far.
	wantProblem(t, f.do("POST", "/api/v1/proof", "", body("nobody", nonce)), http.StatusNotFound, "device_unknown")
	if !strings.Contains(f.logs.String(), `msg="authentication failed" client=192.168.1.10 route="POST /api/v1/proof"`) {
		t.Errorf("no failure logged: %s", f.logs.String())
	}
	canonical := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 17)) // ends in "w": 4 bits that must be 0
	for _, bad := range []string{base64.RawURLEncoding.EncodeToString(make([]byte, 15)), nonce + "=", strings.Repeat("A", 87), "",
		nonce[:20] + "\n" + nonce[20:], canonical[:len(canonical)-1] + "x"} {
		wantProblem(t, f.do("POST", "/api/v1/proof", "", body(d.ID, bad)), http.StatusBadRequest, "invalid_request")
	}
}

// Through the way in from the internet a request could name the home address
// as Host and pass an app's question on: no proofs there.
func TestNoProofWithoutLAN(t *testing.T) {
	f := newFixture(t, func(c *config.Config) {
		c.Exposure = "internet"
		c.TrustedProxies = []string{"192.168.1.2/32"}
	})
	d, _ := f.pair(t, "Ada")
	nonce := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	rec := f.do("POST", "/api/v1/proof", "", `{"device_id":"`+d.ID+`","nonce":"`+nonce+`"}`, from("192.168.1.2:4000"),
		header("X-Forwarded-For", "203.0.113.9"), header("X-Forwarded-Proto", "https"),
		func(r *http.Request) { r.Host = "192.168.1.20:8080" })
	wantProblem(t, rec, http.StatusNotFound, "not_found")
}
