package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestLANIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"192.168.1.20": true, "10.0.0.5": true, "172.16.3.4": true, "169.254.10.1": true,
		net.IPv4(100, 64, 0, 1).String(): false, // Tailscale's range: never Wi-Fi mode
		"8.8.8.8":                        false, "127.0.0.1": false, "172.32.0.1": false, "fe80::1": false, "fd00::1": false,
	} {
		if lanIP(net.ParseIP(ip)) != want {
			t.Errorf("%s: want %v", ip, want)
		}
	}
}

func TestLANLimiter(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := newLANLimiter()
	l.now = func() time.Time { return now }
	for i := 1; i < lanIPFailMax; i++ {
		if l.failed("192.168.1.9") {
			t.Fatalf("locked after %d", i)
		}
	}
	if !l.failed("192.168.1.9") || l.check("192.168.1.9") == nil {
		t.Fatal("not locked after 5 wrong passwords")
	}
	if l.check("192.168.1.10") != nil {
		t.Fatal("another address locked too")
	}
	now = now.Add(lanFailWindow + time.Second)
	if l.check("192.168.1.9") != nil {
		t.Fatal("still locked after the first lock ended")
	}
	for i := 0; i < lanIPFailMax; i++ {
		l.failed("192.168.1.9")
	}
	now = now.Add(lanFailWindow + time.Second)
	if l.check("192.168.1.9") == nil {
		t.Fatal("a second lock should last twice as long")
	}
	// Many addresses, a few tries each: the whole network locks.
	l2 := newLANLimiter()
	l2.now = func() time.Time { return now }
	for i := 0; i < lanAllFailMax; i++ {
		l2.failed("10.0.0." + string(rune('a'+i%26)))
	}
	if l2.check("10.0.0.200") == nil {
		t.Fatal("network-wide limit didn't lock a fresh address")
	}
}

func lanTestApp(t *testing.T) *app {
	t.Helper()
	sec := newSecurity(t.TempDir())
	sec.cfg.PasswordEnabled = true
	sec.cfg.Salt = []byte("0123456789abcdef")
	sec.cfg.Hash = hashPassword("right password", sec.cfg.Salt)
	a := &app{sec: sec, opt: options{name: "mac", stateDir: t.TempDir()},
		web: fstest.MapFS{"viewer/index.html": {Data: []byte("viewer")}}}
	lanState.limit = newLANLimiter()
	lanState.on.Store(true)
	t.Cleanup(func() { lanState.on.Store(false) })
	return a
}

func lanReq(method, path, from string, body string, cookies ...*http.Cookie) *http.Request {
	r := httptest.NewRequest(method, "https://192.168.1.2:8443"+path, strings.NewReader(body))
	r.RemoteAddr = from + ":5000"
	if method == "POST" {
		r.Header.Set("Origin", "https://192.168.1.2:8443")
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return r
}

func TestLANGuard(t *testing.T) {
	a := lanTestApp(t)
	h := a.lanHandler()
	do := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := do(lanReq("GET", "/caps", "203.0.113.7", "")); w.Code != 403 {
		t.Errorf("public address: %d", w.Code)
	}
	if w := do(lanReq("GET", "/caps", net.IPv4(100, 70, 1, 2).String(), "")); w.Code != 403 {
		t.Errorf("tailnet address on the Wi-Fi listener: %d", w.Code)
	}
	r := lanReq("GET", "/", "192.168.1.30", "")
	r.Header.Set("Accept", "text/html")
	if w := do(r); w.Code != 302 || !strings.HasPrefix(w.Header().Get("Location"), "/login") {
		t.Errorf("signed-out page: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := do(lanReq("GET", "/caps", "192.168.1.30", "")); w.Code != 401 {
		t.Errorf("signed-out caps: %d", w.Code)
	}
	if w := do(lanReq("GET", "/login", "192.168.1.30", "")); w.Code != 200 {
		t.Errorf("login page: %d", w.Code)
	}
	bad := lanReq("POST", "/lan/password", "192.168.1.30", `{"password":"right password"}`)
	bad.Header.Set("Origin", "https://evil.example")
	if w := do(bad); w.Code != 403 || len(w.Result().Cookies()) != 0 {
		t.Errorf("cross-origin sign-in: %d", w.Code)
	}
	for i := 0; i < lanIPFailMax; i++ {
		if w := do(lanReq("POST", "/lan/password", "192.168.1.30", `{"password":"nope"}`)); w.Code != 403 {
			t.Fatalf("wrong password %d: %d", i, w.Code)
		}
	}
	if w := do(lanReq("POST", "/lan/password", "192.168.1.30", `{"password":"right password"}`)); w.Code != 429 {
		t.Errorf("locked address got in: %d", w.Code)
	}
	if a.sec.checkPassword("right password", "tailnet-node") != nil {
		t.Error("Wi-Fi failures locked the tailnet sign-in")
	}
	w := do(lanReq("POST", "/lan/password", "192.168.1.31", `{"password":"right password"}`))
	cs := w.Result().Cookies()
	if w.Code != 204 || len(cs) != 1 || cs[0].Name != lanCookie || !cs[0].Secure || !cs[0].HttpOnly {
		t.Fatalf("sign-in: %d %v", w.Code, cs)
	}
	if w := do(lanReq("GET", "/caps", "192.168.1.31", "", cs[0])); w.Code != 200 || !strings.Contains(w.Body.String(), `"lan":true`) {
		t.Errorf("signed-in caps: %d %s", w.Code, w.Body)
	}
	for _, p := range []string{"/websockify", "/upload"} {
		if w := do(lanReq("GET", p, "192.168.1.31", "", cs[0])); w.Code != 403 {
			t.Errorf("%s over Wi-Fi: %d", p, w.Code)
		}
	}
	// The Wi-Fi cookie is no tailnet trust, and a tailnet trust value is no Wi-Fi cookie.
	tr := httptest.NewRecorder()
	a.sec.addTrust(tr, "tailnet-node", "phone")
	tailCookie := tr.Result().Cookies()[0]
	if w := do(lanReq("GET", "/caps", "192.168.1.31", "", &http.Cookie{Name: lanCookie, Value: tailCookie.Value})); w.Code != 401 {
		t.Errorf("tailnet trust used as a Wi-Fi cookie: %d", w.Code)
	}
	r2 := httptest.NewRequest("GET", "/", nil)
	r2.AddCookie(&http.Cookie{Name: trustCookie, Value: cs[0].Value})
	if a.sec.trusted(r2, "tailnet-node") {
		t.Error("Wi-Fi cookie trusted on the tailnet")
	}
	// Turning the password off ends Wi-Fi trust at once.
	a.sec.cfg.PasswordEnabled = false
	if w := do(lanReq("GET", "/caps", "192.168.1.31", "", cs[0])); w.Code != 401 {
		t.Errorf("trusted with the password off: %d", w.Code)
	}
	a.sec.cfg.PasswordEnabled = true
	lanState.on.Store(false)
	if w := do(lanReq("GET", "/caps", "192.168.1.31", "", cs[0])); w.Code != 403 {
		t.Errorf("served with Wi-Fi mode off: %d", w.Code)
	}
}

func TestLANCert(t *testing.T) {
	dir := t.TempDir()
	_, fp1, err := lanCert(dir, []string{"192.168.1.2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, fp2, _ := lanCert(dir, []string{"192.168.1.2"}); fp2 != fp1 {
		t.Error("certificate not kept")
	}
	if _, fp3, _ := lanCert(dir, []string{"10.0.0.4"}); fp3 == fp1 {
		t.Error("certificate kept for a new address")
	}
}
