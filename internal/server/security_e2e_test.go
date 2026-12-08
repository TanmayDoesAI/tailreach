package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

// A fake tailnet: who Tailscale says is at each address.
type fakePeer struct {
	login, host string
	id          tailcfg.StableNodeID
	tags        []string
}

func fakeTailnet(peers map[string]fakePeer) func(context.Context, string) (*apitype.WhoIsResponse, error) {
	return func(_ context.Context, addr string) (*apitype.WhoIsResponse, error) {
		p, ok := peers[addr]
		if !ok {
			return nil, errors.New("no such peer")
		}
		return &apitype.WhoIsResponse{
			Node:        &tailcfg.Node{Name: p.host + ".example.ts.net.", ComputedName: p.host, StableID: p.id, Tags: p.tags},
			UserProfile: &tailcfg.UserProfile{LoginName: p.login},
		}, nil
	}
}

// auth lets in only the owner's and --allow'ed untagged devices: never a stranger, a
// tagged node (a server, even the owner's), or an address Tailscale can't name.
func TestAuthWhoIs(t *testing.T) {
	a := &app{owner: "owner@example.com", allow: map[string]bool{"friend@example.com": true}}
	a.whoIsFn = fakeTailnet(map[string]fakePeer{
		"203.0.113.1:1": {login: "owner@example.com", host: "phone", id: "n1"},
		"203.0.113.2:1": {login: "friend@example.com", host: "laptop", id: "n2"},
		"203.0.113.3:1": {login: "stranger@example.com", host: "evil", id: "n3"},
		"203.0.113.4:1": {login: "owner@example.com", host: "server", id: "n4", tags: []string{"tag:server"}},
	})
	h := a.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) }))
	for addr, want := range map[string]int{
		"203.0.113.1:1": 299, "203.0.113.2:1": 299, "203.0.113.3:1": 403, "203.0.113.4:1": 403,
		"192.168.1.10:5": 403, // not on the tailnet at all
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: %d, want %d", addr, w.Code, want)
		}
		if w.Code == 299 && (w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("Content-Security-Policy") == "") {
			t.Errorf("%s: security headers missing: %v", addr, w.Header())
		}
	}
}

// The hub's X-Tailreach-Viewer header names the viewer only when it really comes from the
// pinned hub node, and only on a device behind a hub (no sign-in of its own).
func TestViewerHeaderOnlyFromPinnedHub(t *testing.T) {
	dir := t.TempDir()
	a := &app{opt: options{via: "hub", name: "mac", stateDir: dir}}
	a.whoIsFn = fakeTailnet(map[string]fakePeer{
		"203.0.113.9:1": {login: "owner@example.com", host: "hub", id: "hub-node"},
		"203.0.113.1:1": {login: "owner@example.com", host: "phone", id: "n1"},
		"203.0.113.8:1": {login: "owner@example.com", host: "hub", id: "another-node"}, // renamed to "hub"
	})
	if err := os.MkdirAll(dir+"/mac", 0o700); err != nil {
		t.Fatal(err)
	}
	name := func(addr string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = addr
		r.Header.Set("X-Tailreach-Viewer", "forged")
		return a.viewerName(r)
	}
	if got := name("203.0.113.1:1"); got != "phone" {
		t.Errorf("a phone set its own name: %q", got)
	}
	if got := name("203.0.113.9:1"); got != "forged" {
		t.Errorf("the hub's header ignored: %q", got)
	}
	if got := name("203.0.113.8:1"); got == "forged" {
		t.Error("another node calling itself hub was believed after the hub was pinned")
	}
	a.auth2 = &authState{} // a device with its own sign-in never takes the header
	if got := name("203.0.113.9:1"); got == "forged" {
		t.Error("header believed on a standalone device")
	}
}

// A trust cookie works only for the device it was given to.
func TestTrustBoundToNode(t *testing.T) {
	s := newSecurity(t.TempDir())
	w := httptest.NewRecorder()
	s.addTrust(w, "n1", "phone")
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("trust cookie: %+v", cookies)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(cookies[0])
	if !s.trusted(r, "n1") {
		t.Error("not trusted on its own device")
	}
	if s.trusted(r, "n2") || s.trusted(r, "") {
		t.Error("cookie trusted on another device")
	}
	if s.trusted(httptest.NewRequest("GET", "/", nil), "n1") {
		t.Error("trusted without the cookie")
	}
}

// Five wrong passwords lock that device, and the right one doesn't get it in meanwhile;
// the owner's other devices still can. Many devices guessing together lock everyone.
func TestPasswordLockout(t *testing.T) {
	s := newSecurity(t.TempDir())
	s.cfg.PasswordEnabled = true
	s.cfg.Salt = []byte("0123456789abcdef")
	s.cfg.Hash = hashPassword("right one", s.cfg.Salt)
	if s.checkPassword("right one", "laptop") != nil {
		t.Fatal("right password refused")
	}
	for i := 1; i < maxPwFailures; i++ {
		if err := s.checkPassword("wrong", "guest-phone"); err == nil || err == errLocked {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if err := s.checkPassword("wrong", "guest-phone"); err != errLocked {
		t.Fatalf("attempt %d not locked: %v", maxPwFailures, err)
	}
	if err := s.checkPassword("right one", "guest-phone"); err != errLocked {
		t.Fatalf("right password let in while locked: %v", err)
	}
	if err := s.checkPassword("right one", "laptop"); err != nil {
		t.Fatalf("another device locked out by one device's guesses: %v", err)
	}
	// 4 wrong from each of several devices: none locked alone, but 20 in all lock everyone.
	var err error
	for d := 0; err != errLocked && d < 10; d++ {
		for i := 0; i < maxPwFailures-1; i++ {
			if err = s.checkPassword("wrong", fmt.Sprintf("node-%d", d)); err == errLocked {
				break
			}
		}
	}
	if err != errLocked {
		t.Fatal("many devices guessing never locked")
	}
	if s.checkPassword("right one", "laptop") != errLocked {
		t.Fatal("everyone should be locked after guesses from many devices")
	}
}
