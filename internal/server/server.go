package server

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tsnet"
)

type app struct {
	opt     options
	srv     *tsnet.Server
	lc      *local.Client
	web     fs.FS
	domain  string // MagicDNS suffix, e.g. tail1234.ts.net
	selfDNS string // this node, e.g. tailreach.tail1234.ts.net
	tsIP4   string // this node's tailnet IPv4 (WebRTC media only ever uses it)
	owner   string // Tailscale login of whoever signed this device in
	https   bool   // the tailnet issues HTTPS certificates (the viewer needs them)
	allow   map[string]bool
	auth2   *authState   // passkeys (hub / standalone)
	invites *inviteStore // guests (hub / standalone only; nil behind a hub)
	sec     *security    // device password + trusted devices
	updates *updateChecker

	hubMu sync.Mutex
	hubID string // pinned StableID of the hub (devices behind a hub)

	mu        sync.RWMutex
	devices   map[string]*device // hub only, keyed by device name
	nodePins  map[string]string  // hub only: device name → the Tailscale node it was first seen on
	pinWarned map[string]bool
	nodeAt    func(ctx context.Context, ip string) string                            // tests stand in for Tailscale WhoIs
	whoIsFn   func(ctx context.Context, addr string) (*apitype.WhoIsResponse, error) // tests stand in for Tailscale here too

	vncMu    sync.Mutex
	vncAt    time.Time
	vncState bool
}

// device is one machine running tailreach, as seen by the hub.
type device struct {
	Name     string    `json:"name"`
	Host     string    `json:"host"` // tailnet hostname
	OS       string    `json:"os"`
	Online   bool      `json:"online"` // reachable on the tailnet and tailreach is running
	Screen   bool      `json:"screen"` // its VNC / Screen Sharing is on
	Local    bool      `json:"local"`  // this is the hub machine itself
	LastSeen time.Time `json:"lastSeen"`
	IP       string    `json:"-"`
	Node     string    `json:"-"` // its Tailscale StableNodeID (pinned, see pinNode)
}

// info is what every node reports at /.well-known/tailreach.json.
type info struct {
	Name    string `json:"name"`
	OS      string `json:"os"`
	Screen  bool   `json:"screen"`
	Version string `json:"version"`
}

// ---------- routing ----------

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/tailreach.json", a.serveInfo)
	if a.auth2 != nil {
		a.authRoutes(mux)
	}

	// App manifest and icons (no secrets; needed before sign-in for Add to Home Screen)
	static := http.FileServer(http.FS(a.web))
	mux.Handle("GET /icons/", static)
	mux.Handle("GET /manifest.webmanifest", static)
	// The service worker and the page it shows when the Mac can't be reached (asleep,
	// offline). Open like the icons: the browser fetches them for itself, cookies or not.
	fresh := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		static.ServeHTTP(w, r)
	})
	mux.Handle("GET /sw.js", fresh)
	mux.Handle("GET /offline.html", fresh)

	viewer := a.viewer()
	viewerFiles := a.viewerFiles() // the hub's own copy, also for the devices behind it
	if a.opt.hub {
		mux.HandleFunc("GET /{$}", a.serveFile("dashboard/index.html"))
		mux.HandleFunc("GET /api/devices", a.serveDevices)
		mux.HandleFunc("/{name}/", func(w http.ResponseWriter, r *http.Request) {
			name := r.PathValue("name")
			if name == a.opt.name {
				http.StripPrefix("/"+name, viewer).ServeHTTP(w, r)
				return
			}
			if guestOf(r) != nil { // a guest is invited to this Mac only, never the owner's other devices
				http.NotFound(w, r)
				return
			}
			a.serveDevice(w, r, name, viewerFiles)
		})
		mux.HandleFunc("GET /{name}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/"+r.PathValue("name")+"/", http.StatusFound)
		})
	} else {
		mux.Handle("/", viewer)
		mux.Handle("/"+a.opt.name+"/", http.StripPrefix("/"+a.opt.name, viewer))
	}
	return a.auth(a.gate(mux))
}

// gate is the second layer after Tailscale identity:
// the hub (and standalone devices) require a passkey session; devices behind a hub
// only talk to that hub.
func (a *app) gate(next http.Handler) http.Handler {
	if a.auth2 != nil {
		return a.requireSession(next)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.fromHub(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			hub := "https://" + a.opt.via + "." + a.domain + "/" + a.opt.name + "/"
			fmt.Fprintf(w, `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><body style="font:16px system-ui;background:#0b0d12;color:#e9ecf2;padding:40px">This device is reached through your hub: <a style="color:#4f8cff" href="%s">%s</a>`, hub, html.EscapeString(hub))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// whoIs asks Tailscale who is at addr (ip:port): every identity check goes through here.
func (a *app) whoIs(ctx context.Context, addr string) (*apitype.WhoIsResponse, error) {
	if a.whoIsFn != nil {
		return a.whoIsFn(ctx, addr)
	}
	return a.lc.WhoIs(ctx, addr)
}

// fromHub reports whether the request comes from this device's hub. The first time
// the hub connects, its stable node ID is pinned; after that only that exact node counts.
func (a *app) fromHub(r *http.Request) bool {
	if a.opt.via == "" {
		return false
	}
	who, err := a.whoIs(r.Context(), r.RemoteAddr)
	if err != nil || who.Node == nil {
		return false
	}
	host, _, _ := strings.Cut(who.Node.Name, ".")
	if host != a.opt.via {
		return false
	}
	id := string(who.Node.StableID)
	a.hubMu.Lock()
	defer a.hubMu.Unlock()
	pin := filepath.Join(a.opt.stateDir, a.opt.name, "hub-id")
	if a.hubID == "" {
		if b, err := os.ReadFile(pin); err == nil {
			a.hubID = strings.TrimSpace(string(b))
		}
	}
	if a.hubID == "" {
		a.hubID = id
		os.WriteFile(pin, []byte(id), 0o600)
		log.Printf("✓ Paired with hub %s", who.Node.Name)
	}
	if a.hubID != id {
		log.Printf("✗ %s claims to be the hub but isn't the one this device paired with (delete %s to re-pair)", who.Node.Name, pin)
		return false
	}
	return true
}

// plainHandler serves port 80: the hub talks to devices over it (the tailnet
// already encrypts it); browsers get redirected to https.
func (a *app) plainHandler() http.Handler {
	h := a.handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Tailreach-Hub") != "" || strings.HasPrefix(r.URL.Path, "/.well-known/") {
			h.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, "https://"+a.selfDNS+r.URL.RequestURI(), http.StatusFound)
	})
}

// viewer serves the remote-screen page and its WebSocket.
func (a *app) viewer() http.Handler {
	files := a.viewerFiles()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/websockify":
			// Screen Sharing (VNC) means full control with the Mac's own account: never for guests.
			if guestOf(r) != nil {
				http.Error(w, "not available to guests", http.StatusForbidden)
				return
			}
			a.relayVNC(w, r)
			return
		case "/stream":
			a.relayStream(w, r)
			return
		case "/upload":
			a.receiveFile(w, r)
			return
		case "/caps":
			if a.fastAvailable() {
				go warmHelper("") // the viewer is about to connect: get capture ready
			}
			if g := guestOf(r); g != nil { // no macOS account name for guests: they can't unlock the Mac
				writeJSON(w, map[string]any{"name": a.opt.name, "fast": a.fastAvailable(), "vnc": false, "guest": true, "viewOnly": g.ViewOnly, "expires": g.Expires})
				return
			}
			writeJSON(w, map[string]any{"name": a.opt.name, "fast": a.fastAvailable(), "vnc": a.vncUp(), "user": consoleUser()})
			return
		}
		files.ServeHTTP(w, r)
	})
}

// viewerFiles serves the viewer's static files (page, scripts, styles, noVNC).
func (a *app) viewerFiles() http.Handler {
	sub, _ := fs.Sub(a.web, "viewer")
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

// deviceEndpoints are the viewer's only dynamic paths (relative to /<name>): the hub
// forwards just these to a device behind it and serves everything else itself.
var deviceEndpoints = map[string]bool{"/stream": true, "/websockify": true, "/caps": true, "/upload": true}

func (a *app) serveFile(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(a.web, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	}
}

// ---------- security ----------

// auth lets in only the Tailscale user who signed this device in (plus --allow), and
// guests whose invite is running (invites.go), who are marked on the request.
// Tailscale tells us who is on the other end of every connection, so there is
// no password to leak; the Mac's own login is still required for the screen.
func (a *app) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, err := a.whoIs(r.Context(), r.RemoteAddr)
		if err != nil || who.Node == nil || who.UserProfile == nil {
			dlog("denied %s from %s: not identified on the tailnet (%v)", r.URL.Path, r.RemoteAddr, err)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		login := who.UserProfile.LoginName
		var guest *invite
		if !who.Node.IsTagged() && login != a.owner && !a.allow[login] && a.invites != nil {
			if inv, ok := a.invites.get(login); ok {
				inv.CodeHash = ""
				guest = &inv
			}
		}
		if who.Node.IsTagged() || (login != a.owner && !a.allow[login] && guest == nil) {
			log.Printf("✗ denied %s from %s (%s)", r.URL.Path, login, who.Node.ComputedName)
			http.Error(w, "forbidden: "+login+" is not allowed on this device", http.StatusForbidden)
			return
		}
		if guest != nil {
			r = r.WithContext(context.WithValue(r.Context(), guestKey{}, guest))
		}
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' wss:; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

type guestKey struct{}

// guestOf is the invite of the guest making this request, or nil for the owner (and --allow).
func guestOf(r *http.Request) *invite {
	g, _ := r.Context().Value(guestKey{}).(*invite)
	return g
}

// ---------- the screen relay ----------

func (a *app) relayVNC(w http.ResponseWriter, r *http.Request) {
	if streamsBlocked() {
		http.Error(w, blockedReason(), http.StatusLocked)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"binary"},
		// Only pages served from this tailnet may open the socket.
		OriginPatterns:  []string{"*." + a.domain},
		CompressionMode: websocket.CompressionDisabled, // VNC data is already compressed
	})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(16 << 20)

	tcp, err := net.DialTimeout("tcp", a.opt.vncAddr, 5*time.Second)
	if err != nil {
		ws.Close(websocket.StatusTryAgainLater, "screen sharing is off on this device")
		return
	}
	// The viewer's unlock asks to keep the connection once it hangs up (vnchold.go).
	hold := r.URL.Query().Get("hold") == "1"
	var macEnded, kept atomic.Bool
	defer func() {
		if !kept.Load() {
			tcp.Close()
		}
	}()

	who := a.viewerName(r)
	log.Printf("▶ VNC session started for %s", who)
	a.audit("vnc-start", who, "")
	notify("Screen is being viewed (VNC)", "from "+who)
	start := time.Now()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer trackSession("vnc", who, "", cancel, false)()
	go func() {
		<-ctx.Done()
		if !kept.Load() {
			tcp.Close()
		}
	}()
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	go func() {
		// Only a failed read means the Mac hung up (a wrong password, for one): nothing to
		// keep. A failed write is just the viewer having left while the Mac still sent.
		buf := make([]byte, 32<<10)
		for {
			n, err := tcp.Read(buf)
			if n > 0 {
				if _, werr := conn.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				macEnded.Store(true)
				cancel()
				return
			}
		}
	}()
	io.Copy(tcp, conn)
	if hold && !macEnded.Load() {
		kept.Store(true)
		holdVNC(tcp)
	}
	log.Printf("■ VNC session ended after %s", time.Since(start).Round(time.Second))
	a.audit("vnc-end", who, time.Since(start).Round(time.Second).String())
}

func (a *app) vncUp() bool {
	a.vncMu.Lock()
	defer a.vncMu.Unlock()
	if time.Since(a.vncAt) < 5*time.Second {
		return a.vncState
	}
	c, err := net.DialTimeout("tcp", a.opt.vncAddr, 500*time.Millisecond)
	if err == nil {
		c.Close()
	}
	a.vncState, a.vncAt = err == nil, time.Now()
	return a.vncState
}

func (a *app) serveInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, info{Name: a.opt.name, OS: runtime.GOOS, Screen: a.vncUp(), Version: Version})
}

// ---------- hub: finding devices ----------

func (a *app) serveDevices(w http.ResponseWriter, r *http.Request) {
	self := &device{Name: a.opt.name, Host: a.selfDNS, OS: runtime.GOOS, Online: true, Screen: a.vncUp(), Local: true, LastSeen: time.Now()}
	if g := guestOf(r); g != nil { // a guest sees only this Mac, and nothing about the owner
		self.Screen = a.fastAvailable() || self.Screen
		writeJSON(w, map[string]any{"devices": []*device{self}, "guest": true, "viewOnly": g.ViewOnly, "expires": g.Expires, "hub": a.selfDNS})
		return
	}
	a.mu.RLock()
	list := []*device{self}
	for _, d := range a.devices {
		if d.Name != a.opt.name {
			c := *d
			list = append(list, &c)
		}
	}
	a.mu.RUnlock()
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Local != list[j].Local {
			return list[i].Local
		}
		if list[i].Online != list[j].Online {
			return list[i].Online
		}
		return list[i].Name < list[j].Name
	})
	out := map[string]any{"devices": list, "owner": a.owner, "hub": a.selfDNS}
	if up := a.updateNotice(); up != nil {
		out["update"] = up
	}
	writeJSON(w, out)
}

func (a *app) discoverLoop(ctx context.Context) {
	for {
		a.discover(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}

// discover asks every online peer owned by the same person whether it runs tailreach.
func (a *app) discover(ctx context.Context) {
	st, err := a.lc.Status(ctx)
	if err != nil {
		return
	}
	client := a.srv.HTTPClient()
	client.Timeout = 3 * time.Second

	peers := map[string]bool{} // every node still on the tailnet
	for _, p := range st.Peer {
		peers[string(p.ID)] = true
	}
	seen := map[string]bool{}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, p := range st.Peer {
		if p.UserID != st.Self.UserID || !p.Online || len(p.TailscaleIPs) == 0 {
			continue
		}
		ip := p.TailscaleIPs[0].String()
		host := strings.TrimSuffix(p.DNSName, ".")
		node := string(p.ID)
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+ip+"/.well-known/tailreach.json", nil)
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			var in info
			if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&in) != nil {
				return
			}
			name := sanitizeName(in.Name)
			if name == "" {
				return
			}
			a.mu.Lock()
			ok := a.pinNode(name, node, host, peers)
			if ok {
				a.devices[name] = &device{Name: name, Host: host, OS: in.OS, Online: true, Screen: in.Screen, LastSeen: time.Now(), IP: ip, Node: node}
			}
			a.mu.Unlock()
			if ok {
				mu.Lock()
				seen[name] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	a.mu.Lock()
	for name, d := range a.devices {
		if !seen[name] {
			d.Online, d.Screen = false, false
		}
	}
	a.mu.Unlock()
	a.saveKnown()
}

// pinNode ties a device name to the Tailscale node it was first found on, so another of
// the owner's machines can't later answer as "mac2" and be sent mac2's viewers. The pin
// moves only once the pinned machine is gone from the tailnet (removed in the admin
// console). Called with a.mu held; reports whether node may be this device.
func (a *app) pinNode(name, node, host string, peers map[string]bool) bool {
	if node == "" {
		return false
	}
	pinned := a.nodePins[name]
	if pinned == node {
		return true
	}
	if pinned != "" && peers[pinned] {
		if !a.pinWarned[name+" "+node] {
			a.pinWarned[name+" "+node] = true
			log.Printf("✗ %s says it is %q, but that name belongs to another machine on your tailnet: not listing it. If you reinstalled %s, remove the old machine at https://login.tailscale.com/admin/machines (or delete its line in %s).", host, name, name, a.pinsPath())
		}
		return false
	}
	if pinned != "" {
		log.Printf("ℹ %s is now %s (the machine it was on before is gone from the tailnet)", name, host)
	}
	a.nodePins[name] = node
	if a.opt.stateDir != "" {
		b, _ := json.MarshalIndent(a.nodePins, "", "  ")
		os.WriteFile(a.pinsPath(), b, 0o600)
	}
	return true
}

// forgetDevice drops a device's pinned node (and its entry), so the next machine that
// answers as that name is taken as it: a reinstall, or a Mac replaced by a new one.
func (a *app) forgetDevice(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nodePins == nil {
		return false
	}
	_, pinned := a.nodePins[name]
	_, known := a.devices[name]
	if !pinned && !known {
		return false
	}
	delete(a.nodePins, name)
	delete(a.devices, name)
	for k := range a.pinWarned {
		if strings.HasPrefix(k, name+" ") {
			delete(a.pinWarned, k)
		}
	}
	b, _ := json.MarshalIndent(a.nodePins, "", "  ")
	os.WriteFile(a.pinsPath(), b, 0o600)
	log.Printf("✓ forgot %s: the next machine that answers as %s is taken as it", name, name)
	return true
}

func (a *app) pinsPath() string { return filepath.Join(a.opt.stateDir, "device-nodes.json") }

func (a *app) loadPins() {
	a.nodePins, a.pinWarned = map[string]string{}, map[string]bool{}
	if b, err := os.ReadFile(a.pinsPath()); err == nil {
		json.Unmarshal(b, &a.nodePins)
	}
}

// nodeAtIP is the Tailscale node (StableNodeID) that holds this tailnet IP right now.
func (a *app) nodeAtIP(ctx context.Context, ip string) string {
	if a.nodeAt != nil {
		return a.nodeAt(ctx, ip)
	}
	who, err := a.whoIs(ctx, net.JoinHostPort(ip, "80"))
	if err != nil || who.Node == nil {
		return ""
	}
	return string(who.Node.StableID)
}

// Known devices are remembered so the dashboard can list them while they're offline.
func (a *app) knownPath() string {
	return filepath.Join(a.opt.stateDir, "devices.json")
}

func (a *app) loadKnown() {
	b, err := os.ReadFile(a.knownPath())
	if err != nil {
		return
	}
	var list []*device
	if json.Unmarshal(b, &list) == nil {
		for _, d := range list {
			d.Online, d.Screen = false, false
			a.devices[d.Name] = d
		}
	}
}

func (a *app) saveKnown() {
	a.mu.RLock()
	list := make([]*device, 0, len(a.devices))
	for _, d := range a.devices {
		list = append(list, d)
	}
	a.mu.RUnlock()
	b, _ := json.MarshalIndent(list, "", "  ")
	os.WriteFile(a.knownPath(), b, 0o600)
}

// ---------- hub: /<name>/ for a device behind it ----------
//
// The hub serves the viewer itself, from its own copy, and forwards only the dynamic
// endpoints (deviceEndpoints) to the device, over the tailnet, to the node pinned for that
// name. The browser's cookies (the hub's session and trust) never leave the hub, and
// nothing a device sends can set a cookie or run as a page under the hub's address.

func (a *app) serveDevice(w http.ResponseWriter, r *http.Request, name string, files http.Handler) {
	a.mu.RLock()
	d := a.devices[name]
	var ip, node string
	online := false
	if d != nil {
		ip, node, online = d.IP, d.Node, d.Online
	}
	a.mu.RUnlock()

	if d == nil || !online || ip == "" || node == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		state := "isn't known to this hub"
		if d != nil {
			state = "is offline"
		}
		fmt.Fprintf(w, `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><body style="font:16px system-ui;background:#0b0d12;color:#e9ecf2;padding:40px"><h2>%s %s</h2><p><a style="color:#4f8cff" href="/">← All devices</a></p>`, html.EscapeString(name), state)
		return
	}
	if !deviceEndpoints[strings.TrimPrefix(r.URL.Path, "/"+name)] {
		http.StripPrefix("/"+name, files).ServeHTTP(w, r)
		return
	}
	// The address could have moved to another machine since discovery: only the pinned one.
	if got := a.nodeAtIP(r.Context(), ip); got != node {
		log.Printf("✗ not forwarding to %s: %s isn't the machine pinned for it", name, ip)
		http.Error(w, name+" isn't the machine this hub knows by that name", http.StatusBadGateway)
		return
	}
	var transport http.RoundTripper
	if a.srv != nil {
		transport = a.srv.HTTPClient().Transport
	}
	deviceProxy(name, ip, a.viewerName(r), transport).ServeHTTP(w, r)
}

// deviceProxy forwards one request to a device behind the hub (host = its tailnet IP).
func deviceProxy(name, host, viewer string, transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: host})
			pr.Out.Host = host
			stripProxyRequest(pr.Out.Header)
			pr.Out.Header.Set("X-Tailreach-Hub", "1")
			pr.Out.Header.Set("X-Tailreach-Viewer", viewer)
		},
		ModifyResponse: stripProxyResponse,
		Transport:      transport,
		FlushInterval:  -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, name+" didn't answer: "+err.Error(), http.StatusBadGateway)
		},
	}
}

// stripProxyRequest drops the browser's credentials for the hub: a device behind it trusts
// the hub's node (fromHub), never cookies, and must never see them.
func stripProxyRequest(h http.Header) {
	h.Del("Cookie")
	h.Del("Authorization")
	h.Del("Proxy-Authorization")
}

// stripProxyResponse keeps a device from setting cookies on the hub's address, and from
// having anything it returns treated as a page there (a sandboxed, plain-text answer).
func stripProxyResponse(resp *http.Response) error {
	h := resp.Header
	h.Del("Set-Cookie")
	h.Del("Set-Cookie2")
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return nil
	}
	if mt, _, _ := mime.ParseMediaType(h.Get("Content-Type")); mt != "application/json" && mt != "text/plain" {
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	return nil
}

// consoleUser is the macOS account name, used to unlock the lock screen over Screen Sharing.
func consoleUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}
