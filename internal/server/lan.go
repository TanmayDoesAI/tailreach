package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

// Local Wi-Fi mode (opt-in, off by default): a browser on the same network can use the
// Mac without Tailscale. There is no tailnet identity there, so the device password is
// the only key, and everything else stays tailnet-only:
//
//   - Turned on only from the Mac itself (the control socket), and only with a device
//     password set. Turning the password off turns this off too.
//   - Listens only on the Mac's private (RFC 1918) and link-local IPv4 addresses, never on
//     a public or tailnet one, and drops connections from anything else.
//   - HTTPS with a certificate made on this Mac (browsers warn once): WebCodecs, the
//     clipboard and WebRTC need a secure page.
//   - Password sign-in, the viewer and the stream only. No passkeys, guests, lock-screen
//     unlock (VNC) or file sending. Hub headers are never believed (stripped on arrival).
//   - Wrong passwords: 5 in 15 minutes locks that address (15 minutes, doubling each time
//     to a day), 20 from the whole network locks Wi-Fi sign-in for everyone. Kept apart
//     from the tailnet's own count, so nobody on the Wi-Fi can lock the owner out.
//   - A sign-in trusts that browser for 7 days (its own cookie; revocable with the other
//     trusted devices in settings). Video goes over the LAN directly (WebRTC on the LAN
//     address the page was opened on).
const (
	lanPort       = 8443
	lanRTCPort    = "50051"
	lanCookie     = "md_lan"
	lanTrustTTL   = 7 * 24 * time.Hour
	lanIPFailMax  = 5
	lanAllFailMax = 20
	lanFailWindow = 15 * time.Minute
	lanLockMax    = 24 * time.Hour
	lanNodePrefix = "lan:" // trust entries for Wi-Fi browsers; never matches a tailnet node
)

// lanIP: private or link-local IPv4. Not loopback, not Tailscale's 100.64/10, not public.
func lanIP(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && (ip4.IsPrivate() || ip4.IsLinkLocalUnicast())
}

func lanAddrIP(addr string) net.IP {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	return net.ParseIP(host)
}

// lanAddrs are this Mac's LAN addresses right now.
func lanAddrs() []string {
	var out []string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && lanIP(n.IP) {
				out = append(out, n.IP.To4().String())
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ---------- wrong-password limits ----------

type lanLimiter struct {
	mu        sync.Mutex
	now       func() time.Time
	fails     map[string][]time.Time // per address, within the window
	all       []time.Time            // every address
	lockedTil map[string]time.Time
	locks     map[string]int // times locked lately: each lock lasts twice the last
	allTil    time.Time
}

func newLANLimiter() *lanLimiter {
	return &lanLimiter{now: time.Now, fails: map[string][]time.Time{}, lockedTil: map[string]time.Time{}, locks: map[string]int{}}
}

var errLANLocked = errors.New("too many wrong attempts from this network, try again later")

// check says whether a password may be tried from ip now.
func (l *lanLimiter) check(ip string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Before(l.allTil) || now.Before(l.lockedTil[ip]) {
		return errLANLocked
	}
	return nil
}

func recent(ts []time.Time, now time.Time) []time.Time {
	return slices.DeleteFunc(ts, func(t time.Time) bool { return now.Sub(t) > lanFailWindow })
}

// failed counts a wrong password from ip; it says whether that locked anything.
func (l *lanLimiter) failed(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.fails[ip] = append(recent(l.fails[ip], now), now)
	l.all = append(recent(l.all, now), now)
	locked := false
	if len(l.fails[ip]) >= lanIPFailMax {
		d := min(lanFailWindow<<l.locks[ip], lanLockMax)
		l.locks[ip]++
		l.lockedTil[ip] = now.Add(d)
		delete(l.fails, ip)
		locked = true
	}
	if len(l.all) >= lanAllFailMax {
		l.allTil = now.Add(lanFailWindow)
		l.all = nil
		locked = true
	}
	if len(l.fails) > 1024 { // a flood of addresses: forget the oldest records, keep the locks
		for k := range l.fails {
			delete(l.fails, k)
			break
		}
	}
	return locked
}

func (l *lanLimiter) succeeded(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, ip)
	delete(l.locks, ip)
}

// ---------- trust for Wi-Fi browsers ----------

// verifyPassword checks the device password without touching the tailnet's attempt count.
func (s *security) verifyPassword(pw string) bool {
	s.mu.Lock()
	salt, hash, on := s.cfg.Salt, s.cfg.Hash, s.cfg.PasswordEnabled
	s.mu.Unlock()
	return on && len(hash) > 0 && subtle.ConstantTimeCompare(hashPassword(pw, salt), hash) == 1
}

func (s *security) addLANTrust(w http.ResponseWriter, ip string) {
	tok := base64.RawURLEncoding.EncodeToString(randBytes(32))
	now := time.Now()
	s.mu.Lock()
	s.trust = slices.DeleteFunc(s.trust, func(t trustEntry) bool { return !now.Before(t.Expires) })
	s.trust = append(s.trust, trustEntry{ID: tokenHash(tok), Node: lanNodePrefix + hex.EncodeToString(randBytes(8)),
		Device: "Wi-Fi browser at " + ip, Created: now, Expires: now.Add(lanTrustTTL)})
	s.saveLocked()
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: lanCookie, Value: tok, Path: "/", MaxAge: int(lanTrustTTL.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
}

// lanTrusted is the trust entry of this Wi-Fi browser's cookie, if it's valid.
func (s *security) lanTrusted(r *http.Request) (string, bool) {
	c, err := r.Cookie(lanCookie)
	if err != nil {
		return "", false
	}
	return s.lanTrustValid(tokenHash(c.Value))
}

func (s *security) lanTrustValid(id string) (string, bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.cfg.PasswordEnabled || len(s.cfg.Hash) == 0 {
		return "", false
	}
	for _, t := range s.trust {
		if t.ID == id && strings.HasPrefix(t.Node, lanNodePrefix) && now.Before(t.Expires) {
			return t.ID, true
		}
	}
	return "", false
}

func (s *security) dropLANTrust(r *http.Request) {
	c, err := r.Cookie(lanCookie)
	if err != nil {
		return
	}
	id := tokenHash(c.Value)
	s.mu.Lock()
	s.trust = slices.DeleteFunc(s.trust, func(t trustEntry) bool { return t.ID == id })
	s.saveLocked()
	s.mu.Unlock()
}

// ---------- requests ----------

type lanPeerKey struct{}

// lanPeer marks a request that came in over the Wi-Fi listener and is signed in.
type lanPeer struct {
	ip    string // the browser's
	local string // the Mac's LAN address it reached (WebRTC uses the same one)
	trust string // its trust entry
}

func lanPeerOf(r *http.Request) *lanPeer {
	p, _ := r.Context().Value(lanPeerKey{}).(*lanPeer)
	return p
}

// lanOpen are the paths a Wi-Fi browser may load before signing in.
func lanOpen(p string) bool {
	return p == "/login" || p == "/lan/password" || p == "/manifest.webmanifest" || strings.HasPrefix(p, "/icons/")
}

// lanHandler is everything the Wi-Fi listener serves.
func (a *app) lanHandler() http.Handler {
	mux := http.NewServeMux()
	static := http.FileServer(http.FS(a.web))
	mux.Handle("GET /icons/", static)
	mux.Handle("GET /manifest.webmanifest", static)
	mux.HandleFunc("GET /login", a.lanLoginPage)
	mux.HandleFunc("POST /lan/password", a.lanPasswordLogin)
	mux.HandleFunc("POST /auth/logout", func(w http.ResponseWriter, r *http.Request) {
		a.sec.dropLANTrust(r)
		http.SetCookie(w, &http.Cookie{Name: lanCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
		a.audit("signed-out", a.viewerName(r), "Wi-Fi")
		w.WriteHeader(http.StatusNoContent)
	})
	viewer := a.viewer()
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/websockify", "/upload": // lock-screen unlock and files: tailnet only
			http.Error(w, "not available over Wi-Fi", http.StatusForbidden)
		case "/caps":
			writeJSON(w, map[string]any{"name": a.opt.name, "fast": a.fastAvailable(), "vnc": false, "lan": true})
		default:
			viewer.ServeHTTP(w, r)
		}
	}))
	return a.lanGuard(mux)
}

// lanGuard: only LAN addresses, only while on, never a hub header, and signed in for all
// but the sign-in page. POSTs must come from this very page (same origin).
func (a *app) lanGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := lanAddrIP(r.RemoteAddr)
		if ip == nil || !lanIP(ip) || !lanState.on.Load() {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		for k := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-tailreach") {
				r.Header.Del(k)
			}
		}
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' wss:; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		if r.Method == http.MethodPost && r.Header.Get("Origin") != "https://"+r.Host {
			http.Error(w, "bad origin", http.StatusForbidden)
			return
		}
		if lanOpen(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		id, ok := a.sec.lanTrusted(r)
		if !ok {
			if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
				http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
				return
			}
			http.Error(w, "sign in required", http.StatusUnauthorized)
			return
		}
		local := ""
		if la, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
			if lip := lanAddrIP(la.String()); lip != nil && lanIP(lip) {
				local = lip.To4().String()
			}
		}
		p := &lanPeer{ip: ip.String(), local: local, trust: id}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), lanPeerKey{}, p)))
	})
}

var lanCheckSem = make(chan struct{}, 1) // one password check at a time: each costs 64 MB of Argon2

func (a *app) lanPasswordLogin(w http.ResponseWriter, r *http.Request) {
	ip := lanAddrIP(r.RemoteAddr).String()
	if err := lanState.limit.check(ip); err != nil {
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	}
	var body struct{ Password string }
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	lanCheckSem <- struct{}{}
	ok := a.sec.verifyPassword(body.Password)
	<-lanCheckSem
	who := "Wi-Fi browser at " + ip
	if !ok {
		locked := lanState.limit.failed(ip)
		a.audit("password-failed", who, "Wi-Fi")
		if locked {
			log.Printf("✗ Wi-Fi sign-in locked after wrong passwords from %s", ip)
			notify("Wi-Fi sign-in locked", "too many wrong passwords from "+ip)
		}
		http.Error(w, "wrong password", http.StatusForbidden)
		return
	}
	lanState.limit.succeeded(ip)
	a.sec.addLANTrust(w, ip)
	a.audit("password-ok", who, "Wi-Fi, trusted for 7 days")
	notify("Wi-Fi browser signed in", ip)
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) lanLoginPage(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, lanLoginHTML, html.EscapeString(a.opt.name), strconv.Quote(next))
}

const lanLoginHTML = `<!doctype html><html lang="en"><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>tailreach</title>
<body style="font:16px system-ui;background:#0b0d12;color:#e9ecf2;display:grid;place-items:center;min-height:90vh;margin:0">
<form id="f" style="display:grid;gap:12px;width:min(320px,90vw)">
<h1 style="font-size:20px;margin:0">%s · Wi-Fi</h1>
<p style="margin:0;color:#9aa3b5">Enter this Mac's device password.</p>
<input id="pw" type="password" autocomplete="current-password" required autofocus
 style="font:inherit;padding:12px;border-radius:10px;border:1px solid #2a3140;background:#141824;color:inherit">
<button style="font:inherit;padding:12px;border-radius:10px;border:0;background:#4f8cff;color:#fff">Sign in</button>
<p id="err" style="margin:0;color:#ff7b7b;min-height:1.2em"></p></form>
<script>
const next = %s;
document.getElementById('f').onsubmit = async (e) => {
  e.preventDefault();
  const r = await fetch('/lan/password', { method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ password: document.getElementById('pw').value }) }).catch(() => null);
  if (r && r.status === 204) return location.replace(next);
  document.getElementById('err').textContent = r ? (await r.text()).trim() : 'The Mac did not answer';
};
</script>`

// ---------- the listener ----------

var lanState struct {
	mu    sync.Mutex
	on    atomic.Bool
	srv   *http.Server
	lns   []net.Listener
	addrs []string
	fp    string // the certificate's SHA-256, for checking the browser's warning
	err   string
	stop  chan struct{}
	limit *lanLimiter
}

// lanFilter drops connections from anything but a LAN address before TLS starts.
type lanFilter struct{ net.Listener }

func (l lanFilter) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if ip := lanAddrIP(c.RemoteAddr().String()); ip != nil && lanIP(ip) {
			return c, nil
		}
		c.Close()
	}
}

// startLAN opens the Wi-Fi listeners (on every LAN address), and keeps them following
// the Mac's addresses as it changes networks.
func (a *app) startLAN() error {
	lanState.mu.Lock()
	defer lanState.mu.Unlock()
	if lanState.limit == nil {
		lanState.limit = newLANLimiter()
	}
	if lanState.stop != nil {
		return nil
	}
	if err := a.bindLANLocked(); err != nil {
		lanState.err = err.Error()
		return err
	}
	lanState.on.Store(true)
	stop := make(chan struct{})
	lanState.stop = stop
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			lanState.mu.Lock()
			if lanState.stop == stop && !slices.Equal(lanAddrs(), lanState.addrs) {
				log.Printf("Wi-Fi mode: the Mac's network changed, listening again")
				a.unbindLANLocked()
				if err := a.bindLANLocked(); err != nil {
					lanState.err = err.Error()
				}
			}
			lanState.mu.Unlock()
		}
	}()
	return nil
}

func (a *app) bindLANLocked() error {
	addrs := lanAddrs()
	lanState.addrs = addrs
	lanState.err = ""
	if len(addrs) == 0 {
		lanState.err = "not on a local network"
		return nil // keeps watching: it listens once the Mac joins one
	}
	cert, fp, err := lanCert(a.opt.stateDir, addrs)
	if err != nil {
		return err
	}
	lanState.fp = fp
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv := &http.Server{Handler: a.lanHandler(), ReadHeaderTimeout: 10 * time.Second}
	for _, ip := range addrs {
		ln, err := net.Listen("tcp4", net.JoinHostPort(ip, strconv.Itoa(lanPort)))
		if err != nil {
			log.Printf("Wi-Fi mode: can't listen on %s: %v", ip, err)
			continue
		}
		lanState.lns = append(lanState.lns, ln)
		go srv.Serve(tls.NewListener(lanFilter{ln}, cfg))
	}
	lanState.srv = srv
	if len(lanState.lns) == 0 {
		return errors.New("couldn't listen on any local address")
	}
	log.Printf("✓ Wi-Fi mode: %s (certificate SHA-256 %s)", strings.Join(lanURLs(addrs), "  "), fp)
	return nil
}

func (a *app) unbindLANLocked() {
	for _, ln := range lanState.lns {
		ln.Close()
	}
	lanState.lns = nil
	if lanState.srv != nil {
		lanState.srv.Close() // ends open connections too
		lanState.srv = nil
	}
	closeLANMuxes()
}

// stopLAN closes the Wi-Fi listeners and ends every session that came through them.
func (a *app) stopLAN() {
	lanState.mu.Lock()
	defer lanState.mu.Unlock()
	lanState.on.Store(false)
	if lanState.stop != nil {
		close(lanState.stop)
		lanState.stop = nil
	}
	a.unbindLANLocked()
	lanState.addrs = nil
}

func lanURLs(addrs []string) []string {
	var out []string
	for _, ip := range addrs {
		out = append(out, fmt.Sprintf("https://%s:%d/", ip, lanPort))
	}
	return out
}

// lanStatus is what settings and the CLI show.
func lanStatus() map[string]any {
	lanState.mu.Lock()
	defer lanState.mu.Unlock()
	st := map[string]any{"enabled": lanState.on.Load()}
	if lanState.on.Load() {
		st["urls"] = lanURLs(lanState.addrs)
		st["fingerprint"] = lanState.fp
		if lanState.err != "" {
			st["error"] = lanState.err
		}
	}
	return st
}

// lanCert is the Wi-Fi listener's certificate, made on this Mac and kept in the state dir.
// A new one is made when it is close to expiring or doesn't name the current addresses
// (the browser then warns once more).
func lanCert(stateDir string, addrs []string) (tls.Certificate, string, error) {
	certPath, keyPath := filepath.Join(stateDir, "lan-cert.pem"), filepath.Join(stateDir, "lan-key.pem")
	if c, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		if leaf, err := x509.ParseCertificate(c.Certificate[0]); err == nil && time.Until(leaf.NotAfter) > 30*24*time.Hour {
			named := true
			for _, ip := range addrs {
				named = named && slices.ContainsFunc(leaf.IPAddresses, func(x net.IP) bool { return x.String() == ip })
			}
			if named {
				return c, certFingerprint(c.Certificate[0]), nil
			}
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "tailreach (Wi-Fi)"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, ip := range addrs {
		tmpl.IPAddresses = append(tmpl.IPAddresses, net.ParseIP(ip))
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	os.MkdirAll(stateDir, 0o700)
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return tls.Certificate{}, "", err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return tls.Certificate{}, "", err
	}
	c, err := tls.LoadX509KeyPair(certPath, keyPath)
	return c, certFingerprint(der), err
}

func certFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// ---------- WebRTC over the LAN ----------

var lanMuxes struct {
	sync.Mutex
	m map[string]ice.UDPMux
}

// lanICEMux is one UDP socket on this LAN address for the Wi-Fi sessions' WebRTC.
func lanICEMux(ip string) (ice.UDPMux, error) {
	if pip := net.ParseIP(ip); pip == nil || !lanIP(pip) {
		return nil, errors.New("not a LAN address")
	}
	lanMuxes.Lock()
	defer lanMuxes.Unlock()
	if m := lanMuxes.m[ip]; m != nil {
		return m, nil
	}
	pc, err := net.ListenPacket("udp4", net.JoinHostPort(ip, lanRTCPort))
	if err != nil {
		return nil, err
	}
	if lanMuxes.m == nil {
		lanMuxes.m = map[string]ice.UDPMux{}
	}
	m := webrtc.NewICEUDPMux(nil, pc)
	lanMuxes.m[ip] = m
	return m, nil
}

func closeLANMuxes() {
	lanMuxes.Lock()
	defer lanMuxes.Unlock()
	for ip, m := range lanMuxes.m {
		m.Close()
		delete(lanMuxes.m, ip)
	}
}
