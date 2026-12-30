package main

// The desktop side of a home library: finding a server, pairing with it, and
// running the app's calls, events, music and covers through it.
//
// While connected, this PC's own library and settings are left untouched and
// come back on disconnect.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kazoo/backend"

	"crypto/rand"

	"github.com/gorilla/websocket"
)

// homePersonalSettings are this device's own while connected. All other
// settings decide how downloads are filed, so they come from the server.
var homePersonalSettings = map[string]bool{
	"theme": true, "themeMode": true, "fontFamily": true, "customFonts": true,
	"sfxEnabled": true, "previewVolume": true, "autoCheckUpdates": true,
}

// homeConfig is home.json: which server this device is paired with.
type homeConfig struct {
	Name        string             `json:"name"`
	OS          string             `json:"os"`
	Port        int                `json:"port"`
	Addresses   []string           `json:"addresses"`
	Fingerprint string             `json:"fingerprint"`
	Token       string             `json:"token"`
	Person      backend.HomePerson `json:"person"`
	// Shared is the server's settings as last read, so the app still knows
	// them, and never mistakes this PC's own for them, while it is offline.
	Shared map[string]interface{} `json:"shared,omitempty"`
}

// HomeStatus tells the frontend whether calls go to a home library.
type HomeStatus struct {
	Connected    bool               `json:"connected"`
	Online       bool               `json:"online"`
	SignedOut    bool               `json:"signedOut"`
	Name         string             `json:"name"`
	OS           string             `json:"os"`
	Person       backend.HomePerson `json:"person"`
	LocalMethods []string           `json:"localMethods"`
}

type HomeFound struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Version string `json:"version"`
}

type homeClient struct {
	emit func(name string, data ...interface{})
	http *http.Client
	stop context.CancelFunc

	online    atomic.Bool
	signedOut atomic.Bool

	mu             sync.Mutex
	conf           homeConfig
	lastDiscovered time.Time
}

var errHomeOffline = errors.New("the home library can't be reached right now")
var errHomeSignedOut = errors.New("this device was removed from the home library")

func homeConfigPath() (string, error) {
	dir, err := backend.EnsureAppDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "home.json"), nil
}

func loadHomeConfig() (homeConfig, bool, error) {
	var c homeConfig
	path, err := homeConfigPath()
	if err != nil {
		return c, false, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, false, fmt.Errorf("reading home.json: %w", err)
	}
	if c.Token == "" || c.Fingerprint == "" || len(c.Addresses) == 0 {
		return c, false, errors.New("home.json is incomplete")
	}
	return c, true, nil
}

func saveHomeConfig(c homeConfig) error {
	path, err := homeConfigPath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return backend.WriteFileAtomic(path, data, 0600)
}

// ── Transport ───────────────────────────────────────────────────────────

// homeTLSConfig trusts exactly one certificate. The usual checks (public
// authority, host name, expiry) don't apply to a server in someone's house;
// matching the fingerprint learned when pairing is stricter than all three.
func homeTLSConfig(fingerprint string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{"http/1.1"},
		InsecureSkipVerify: true, // replaced by VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 ||
				subtle.ConstantTimeCompare([]byte(certFingerprint(cs.PeerCertificates[0].Raw)), []byte(fingerprint)) != 1 {
				return errors.New("this is not the home server that was paired")
			}
			return nil
		},
	}
}

const homeHeadStart = 250 * time.Millisecond

func dialHome(ctx context.Context, address string, conf *tls.Config) (net.Conn, error) {
	d := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 4 * time.Second, KeepAliveConfig: net.KeepAliveConfig{
			Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 4}},
		Config: conf,
	}
	return d.DialContext(ctx, "tcp", address)
}

func newHomeClient(conf homeConfig, emit func(string, ...interface{})) *homeClient {
	c := &homeClient{conf: conf, emit: emit}
	c.http = &http.Client{Transport: &http.Transport{
		DialTLSContext:      func(ctx context.Context, _, _ string) (net.Conn, error) { return c.dial(ctx) },
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}}
	return c
}

// dial tries the known addresses, home network first, and keeps the first that
// proves to be the paired server. If none does, it looks for it on the network.
func (c *homeClient) dial(ctx context.Context) (net.Conn, error) {
	c.mu.Lock()
	addresses, port, fingerprint := c.conf.Addresses, c.conf.Port, c.conf.Fingerprint
	c.mu.Unlock()

	conn, err := raceHome(ctx, joinPort(addresses, port), fingerprint)
	if err == nil || ctx.Err() != nil {
		return conn, err
	}
	// One search at a time: many calls fail together when the server goes away.
	c.mu.Lock()
	discover := time.Since(c.lastDiscovered) > 30*time.Second
	if discover {
		c.lastDiscovered = time.Now()
	}
	c.mu.Unlock()
	if !discover {
		return nil, err
	}
	for _, f := range discoverHomes(ctx, time.Second) {
		if conn, derr := raceHome(ctx, []string{f.Address}, fingerprint); derr == nil {
			if host, _, serr := net.SplitHostPort(f.Address); serr == nil {
				c.update(func(conf *homeConfig) { conf.Addresses = append([]string{host}, conf.Addresses...) })
			}
			return conn, nil
		}
	}
	return nil, err
}

func joinPort(addresses []string, port int) []string {
	out := make([]string, len(addresses))
	for i, a := range addresses {
		out[i] = net.JoinHostPort(a, strconv.Itoa(port))
	}
	return out
}

// raceHome gives the first address a short head start, so a working one isn't
// joined by a needless connection to each of the others every time.
func raceHome(ctx context.Context, addresses []string, fingerprint string) (net.Conn, error) {
	if len(addresses) == 0 {
		return nil, errHomeOffline
	}
	type result struct {
		conn net.Conn
		err  error
	}
	ctx, cancel := context.WithCancel(ctx)
	results := make(chan result, len(addresses))
	conf := homeTLSConfig(fingerprint)
	try := func(list []string) {
		for _, a := range list {
			go func() {
				conn, err := dialHome(ctx, a, conf)
				results <- result{conn, err}
			}()
		}
	}
	try(addresses[:1])
	rest, headStart := addresses[1:], time.NewTimer(homeHeadStart)
	defer headStart.Stop()
	var firstErr error
	for i := 0; i < len(addresses); {
		var r result
		select {
		case <-headStart.C:
			try(rest)
			rest = nil
			continue
		case r = <-results:
			i++
		}
		if r.err == nil {
			cancel()
			go func(left int) { // close the slower winners
				for range left { // only those that were started
					if r := <-results; r.conn != nil {
						r.conn.Close()
					}
				}
			}(len(addresses) - len(rest) - i)
			return r.conn, nil
		}
		try(rest)
		rest = nil
		if firstErr == nil {
			firstErr = r.err
		}
	}
	cancel()
	return nil, firstErr
}

// update changes the stored connection details.
func (c *homeClient) update(change func(*homeConfig)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(&c.conf)
	seen := map[string]bool{}
	kept := []string{}
	for _, a := range c.conf.Addresses {
		if a != "" && !seen[a] && len(kept) < 8 {
			seen[a] = true
			kept = append(kept, a)
		}
	}
	c.conf.Addresses = kept
	if err := saveHomeConfig(c.conf); err != nil {
		backend.Dbgf("home library: saving home.json: %v\n", err)
	}
}

// call runs one method on the server and returns its raw JSON result.
func (c *homeClient) call(ctx context.Context, method string, args []byte) ([]byte, error) {
	if c.signedOut.Load() {
		return nil, errHomeSignedOut
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://kazoo-home/api/"+url.PathEscape(method), bytes.NewReader(args))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		backend.Dbgf("home library: %s: %v\n", method, err)
		return nil, errHomeOffline
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errHomeOffline
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		c.setSignedOut()
		return nil, errHomeSignedOut
	case resp.StatusCode != http.StatusOK:
		return nil, errors.New(strings.TrimSpace(string(body)))
	}
	return body, nil
}

func (c *homeClient) callInto(ctx context.Context, method string, out interface{}, args ...interface{}) error {
	if args == nil {
		args = []interface{}{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	body, err := c.call(ctx, method, raw)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func (c *homeClient) authorize(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.Header.Set("Authorization", "Bearer "+c.conf.Token)
}

func (c *homeClient) setSignedOut() {
	if !c.signedOut.Swap(true) {
		c.setOnline(false)
	}
}

func (c *homeClient) setOnline(online bool) {
	if c.online.Swap(online) != online || c.signedOut.Load() {
		c.emit("home:status", map[string]bool{"online": online, "signedOut": c.signedOut.Load()})
	}
}

// ── Events ──────────────────────────────────────────────────────────────

const homePingWait = 70 * time.Second // the server pings every 50 s

// follow relays the server's events to the frontend until ctx ends,
// reconnecting with a growing pause.
func (c *homeClient) follow(ctx context.Context) {
	wait := time.Second
	connectedBefore := false
	for ctx.Err() == nil && !c.signedOut.Load() {
		dialer := websocket.Dialer{
			HandshakeTimeout:  8 * time.Second,
			NetDialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return c.dial(ctx) },
		}
		header := http.Header{}
		c.mu.Lock()
		header.Set("Authorization", "Bearer "+c.conf.Token)
		c.mu.Unlock()
		conn, resp, err := dialer.DialContext(ctx, "wss://kazoo-home/events", header)
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusUnauthorized {
				c.setSignedOut()
				return
			}
			c.setOnline(false)
		} else {
			wait = time.Second
			c.setOnline(true)
			if connectedBefore {
				// Whatever changed while the link was down went unheard.
				c.emit("library:changed", map[string]any{"kind": "reconnected"})
			}
			connectedBefore = true
			go c.refreshHello(ctx)
			c.relay(ctx, conn)
			c.setOnline(false)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

func (c *homeClient) relay(ctx context.Context, conn *websocket.Conn) {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		conn.Close()
	}()
	conn.SetReadDeadline(time.Now().Add(homePingWait))
	conn.SetPingHandler(func(data string) error {
		conn.SetReadDeadline(time.Now().Add(homePingWait))
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(5*time.Second))
	})
	for {
		var msg struct {
			Name string        `json:"name"`
			Data []interface{} `json:"data"`
		}
		if err := conn.ReadJSON(&msg); err != nil {
			return
		}
		c.emit(msg.Name, msg.Data...)
	}
}

// refreshHello keeps the server's name and addresses current.
func (c *homeClient) refreshHello(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://kazoo-home/hello", nil)
	if err != nil {
		return
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var hello homeHello
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&hello) != nil || hello.Port == 0 {
		return
	}
	c.update(func(conf *homeConfig) {
		conf.Name, conf.OS, conf.Port = hello.Name, hello.OS, hello.Port
		conf.Addresses = append(append([]string{}, hello.Addresses...), conf.Addresses...)
	})
}

// ── Music, covers and artist pictures ───────────────────────────────────

func (c *homeClient) mediaProxy() http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host, p.Out.Host = "https", "kazoo-home", "kazoo-home"
			// The window's own origin and cookies are not the server's business.
			for _, h := range []string{"Origin", "Referer", "Cookie"} {
				p.Out.Header.Del(h)
			}
			c.authorize(p.Out)
		},
		Transport:     c.http.Transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, errHomeOffline.Error(), http.StatusBadGateway)
		},
	}
}

// desktopMediaHandler serves /media, /cover and /artistart to the app window
// from this PC, or from the home library while connected.
func (a *App) desktopMediaHandler() http.Handler {
	local := backend.MediaHTTPHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := a.home.Load(); c != nil {
			c.mediaProxy().ServeHTTP(w, r)
			return
		}
		local.ServeHTTP(w, r)
	})
}

// ── Discovery and pairing ───────────────────────────────────────────────

func discoverHomes(ctx context.Context, wait time.Duration) []HomeFound {
	found := []HomeFound{}
	conn, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return found
	}
	defer conn.Close()
	targets := map[string]bool{"255.255.255.255": true, "127.0.0.1": true}
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			// Each network's own broadcast address too: Windows sends the
			// general one through a single adapter only.
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && len(n.Mask) == net.IPv4len {
				b := make(net.IP, net.IPv4len)
				for k := range b {
					b[k] = n.IP.To4()[k] | ^n.Mask[k]
				}
				targets[b.String()] = true
			}
		}
	}
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn.SetDeadline(deadline)
	for t := range targets {
		conn.WriteTo([]byte(homeDiscoverProbe), &net.UDPAddr{IP: net.ParseIP(t), Port: homeDefaultPort})
	}
	seen := map[string]bool{}
	buf := make([]byte, 8<<10)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || time.Now().After(deadline) {
				return found
			}
			continue // Windows reports unreachable targets here
		}
		var hello homeHello
		if json.Unmarshal(buf[:n], &hello) != nil || hello.Port < 1 || hello.Port > 65535 {
			continue
		}
		host, _, err := net.SplitHostPort(from.String())
		if err != nil {
			continue
		}
		// One server answers on several adapters; its name tells them apart
		// well enough for a list, and pairing checks the rest.
		if key := hello.Name + "|" + strings.Join(hello.Addresses, ","); !seen[key] {
			seen[key] = true
			found = append(found, HomeFound{Name: hello.Name, Address: net.JoinHostPort(host, strconv.Itoa(hello.Port)), Version: hello.Version})
		}
	}
}

// pairHome exchanges a pairing code for this device's own token. The code is
// never sent, and the answer is only accepted from the server that issued it.
func pairHome(ctx context.Context, address, code, device string) (homeConfig, error) {
	var out homeConfig
	host, port, err := splitHomeAddress(address)
	if err != nil {
		return out, err
	}
	var fingerprint string
	learn := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{"http/1.1"},
		InsecureSkipVerify: true, // unknown until paired; the proofs below cover it
		VerifyConnection: func(cs tls.ConnectionState) error {
			fp := certFingerprint(cs.PeerCertificates[0].Raw)
			if fingerprint != "" && fp != fingerprint {
				return errors.New("the server changed while pairing")
			}
			fingerprint = fp
			return nil
		},
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialTLSContext:    func(ctx context.Context, _, _ string) (net.Conn, error) { return dialHome(ctx, target, learn) },
	}}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://kazoo-home/hello", nil)
	if err != nil {
		return out, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return out, fmt.Errorf("no Kazoo home library answered at %s", target)
	}
	var hello homeHello
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&hello)
	resp.Body.Close()
	if err != nil || hello.Port == 0 {
		return out, fmt.Errorf("%s is not a Kazoo home library", target)
	}
	if hello.Protocol != homeProtocol {
		return out, fmt.Errorf("the home library runs Kazoo %s, which doesn't match this version; update the older one", hello.Version)
	}

	key, err := backend.PairKey(code, fingerprint)
	if err != nil {
		return out, err
	}
	nonceBytes := make([]byte, 32)
	if _, err := rand.Read(nonceBytes); err != nil {
		return out, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	body, err := json.Marshal(homePairRequest{Device: device, Nonce: nonce, Proof: backend.PairClientProof(key, nonce, device)})
	if err != nil {
		return out, err
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, "https://kazoo-home/pair", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		return out, errHomeOffline
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return out, errHomeOffline
	}
	if resp.StatusCode != http.StatusOK {
		return out, errors.New(strings.TrimSpace(string(answer)))
	}
	var pairing backend.HomePairing
	if err := json.Unmarshal(answer, &pairing); err != nil {
		return out, err
	}
	if subtle.ConstantTimeCompare([]byte(backend.PairServerProof(key, nonce, pairing.Token)), []byte(pairing.ServerProof)) != 1 {
		return out, errors.New("the server couldn't prove it issued this code, so nothing was connected")
	}
	return homeConfig{
		Name: hello.Name, OS: hello.OS, Port: port, Fingerprint: fingerprint, Token: pairing.Token, Person: pairing.Person,
		Addresses: append([]string{host}, hello.Addresses...),
	}, nil
}

func splitHomeAddress(address string) (string, int, error) {
	address = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(address), "https://"), "/")
	if address == "" {
		return "", 0, errors.New("an address is required")
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return strings.Trim(address, "[]"), homeDefaultPort, nil
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("invalid port in %q", address)
	}
	return host, port, nil
}

// ── App methods ─────────────────────────────────────────────────────────

// startHome connects to the paired home library, if there is one.
func (a *App) startHome() {
	if a.homeKnown != nil {
		defer close(a.homeKnown)
	}
	conf, ok, err := loadHomeConfig()
	if err != nil {
		backend.Dbgf("home library: %v\n", err)
	}
	if ok {
		a.useHome(conf)
	}
}

func (a *App) useHome(conf homeConfig) {
	ctx, cancel := context.WithCancel(context.Background())
	c := newHomeClient(conf, a.emitWindow)
	c.stop = cancel
	if old := a.home.Swap(c); old != nil {
		old.stop()
	}
	go c.follow(ctx)
}

func (a *App) HomeStatus() HomeStatus {
	// The window asks this once, and can do so before startup has run. An
	// early "not connected" would leave it showing this PC's own library.
	if a.homeKnown != nil {
		<-a.homeKnown
	}
	c := a.home.Load()
	if c == nil {
		return HomeStatus{LocalMethods: []string{}}
	}
	local := make([]string, 0, len(homeLocalMethods))
	for m := range homeLocalMethods {
		local = append(local, m)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return HomeStatus{Connected: true, Online: c.online.Load(), SignedOut: c.signedOut.Load(),
		Name: c.conf.Name, OS: c.conf.OS, Person: c.conf.Person, LocalMethods: local}
}

// HomeDiscover lists the home libraries answering on this network.
func (a *App) HomeDiscover() []HomeFound {
	return discoverHomes(context.Background(), 1500*time.Millisecond)
}

// HomeConnect pairs this PC using a code from the home library.
func (a *App) HomeConnect(address, code string) (HomeStatus, error) {
	if a.serveMode {
		return HomeStatus{}, errors.New("connecting to a home library needs the desktop app")
	}
	if a.home.Load() != nil {
		return HomeStatus{}, errors.New("already connected to a home library")
	}
	device, err := os.Hostname()
	if err != nil || device == "" {
		device = "PC"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	conf, err := pairHome(ctx, address, code, device)
	if err != nil {
		return HomeStatus{}, err
	}
	if err := saveHomeConfig(conf); err != nil {
		return HomeStatus{}, err
	}
	a.useHome(conf)
	return a.HomeStatus(), nil
}

// HomeDisconnect goes back to this PC's own library.
func (a *App) HomeDisconnect() error {
	path, err := homeConfigPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	c := a.home.Swap(nil)
	if c == nil {
		return nil
	}
	c.stop()
	// Sign out on the server as well; if it is off, the owner can do it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var me homeOverview
	if c.callInto(ctx, "HomeOverview", &me) == nil {
		c.callInto(ctx, "HomeRemoveDevice", nil, me.Device)
	}
	return nil
}

// homeImageArg is which argument of a method names a picture. A file picked
// on this PC means nothing to the server, so its contents are sent instead.
var homeImageArg = map[string]int{"SetArtistImage": 1, "SetArtistBanner": 1, "EmbedCoverFromSource": 1}

// HomeCall runs a method on the home library. args is a JSON array and the
// result is JSON.
func (a *App) HomeCall(method, args string) (string, error) {
	c := a.home.Load()
	if c == nil {
		return "", errors.New("not connected to a home library")
	}
	if homeLocalMethods[method] {
		return "", fmt.Errorf("%s runs on this PC", method)
	}
	raw := []byte(args)
	if i, ok := homeImageArg[method]; ok {
		var err error
		if raw, err = inlineLocalImage(raw, i); err != nil {
			return "", err
		}
	}
	body, err := c.call(context.Background(), method, raw)
	return string(body), err
}

func inlineLocalImage(raw []byte, i int) ([]byte, error) {
	var args []json.RawMessage
	var source string
	if json.Unmarshal(raw, &args) != nil || i >= len(args) || json.Unmarshal(args[i], &source) != nil || !filepath.IsAbs(source) {
		return raw, nil
	}
	// A server path (/srv/...) is not a file here; leave it for the server.
	if _, err := os.Stat(source); err != nil {
		return raw, nil
	}
	data, err := backend.ReadImageDataURL(source)
	if err != nil {
		return nil, err
	}
	if args[i], err = json.Marshal(data); err != nil {
		return nil, err
	}
	return json.Marshal(args)
}

// decodeUploadedImage is the server's half: a data URL becomes a temporary
// file in dir. ok is false for anything else.
func decodeUploadedImage(source, dir string) (path string, ok bool, err error) {
	rest, isData := strings.CutPrefix(source, "data:image/")
	if !isData {
		return "", false, nil
	}
	_, encoded, found := strings.Cut(rest, ";base64,")
	if !found {
		return "", true, errors.New("unreadable picture")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", true, errors.New("unreadable picture")
	}
	if _, _, err := backend.ValidateImageBytes(data); err != nil {
		return "", true, err
	}
	f, err := os.CreateTemp(dir, "home-upload-*")
	if err != nil {
		return "", true, err
	}
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", true, err
	}
	return f.Name(), true, nil
}

// ── Settings ────────────────────────────────────────────────────────────

// homeSettings overlays the server's shared settings on this PC's own.
func (a *App) homeSettings(c *homeClient) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var shared map[string]interface{}
	if err := c.callInto(ctx, "LoadSettings", &shared); err == nil {
		if shared == nil {
			shared = map[string]interface{}{}
		}
		c.update(func(conf *homeConfig) { conf.Shared = shared })
	} else {
		if shared = c.shared(); shared == nil {
			return nil, err
		}
	}
	return mergeHomeSettings(shared)
}

func (c *homeClient) shared() map[string]interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conf.Shared
}

func mergeHomeSettings(shared map[string]interface{}) (map[string]interface{}, error) {
	own, err := backend.LoadConfigSettings()
	if err != nil {
		return nil, err
	}
	out := map[string]interface{}{}
	for k, v := range shared {
		if !homePersonalSettings[k] {
			out[k] = v
		}
	}
	for k, v := range own {
		if homePersonalSettings[k] {
			out[k] = v
		}
	}
	return out, nil
}

// changedSharedSettings returns the shared settings that differ from the
// server's as last read. With nothing read yet there is nothing to compare,
// so nothing counts as a change.
func changedSharedSettings(before, now map[string]interface{}) map[string]interface{} {
	changed := map[string]interface{}{}
	if before == nil {
		return changed
	}
	for k, v := range now {
		// operatingSystem is a fact about the server, not a choice.
		if !homePersonalSettings[k] && k != "operatingSystem" && !reflect.DeepEqual(before[k], v) {
			changed[k] = v
		}
	}
	return changed
}

// saveHomeSettings keeps personal settings here and sends the shared ones
// that were changed to the server, which accepts them from the owner only.
func (a *App) saveHomeSettings(c *homeClient, settings map[string]interface{}) error {
	c.mu.Lock()
	owner := c.conf.Person.Owner
	c.mu.Unlock()
	if changed := changedSharedSettings(c.shared(), settings); owner && len(changed) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// Changes go on top of the current state, so another device's recent
		// change to a different setting is kept.
		var now map[string]interface{}
		if err := c.callInto(ctx, "LoadSettings", &now); err != nil {
			return err
		}
		if now == nil {
			now = map[string]interface{}{}
		}
		for k, v := range changed {
			now[k] = v
		}
		if err := c.callInto(ctx, "SaveSettings", nil, now); err != nil {
			return err
		}
		c.update(func(conf *homeConfig) { conf.Shared = now })
	}

	own, err := backend.LoadConfigSettings()
	if err != nil {
		return err
	}
	if own == nil {
		own = map[string]interface{}{}
	}
	for k, v := range settings {
		if homePersonalSettings[k] {
			own[k] = v
		}
	}
	return backend.SaveConfigSettings(own)
}
