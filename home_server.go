package main

// Home server: `kazoo home` shares one library with every Kazoo in the
// house. It is separate from `kazoo serve` (a browser on the same PC, bound
// to loopback). Differences that matter:
//
//   - TLS with a certificate created on first start. Devices pin its
//     fingerprint when they pair, so no other machine can stand in for it.
//   - Each device has its own token in the Authorization header. There are no
//     cookies, and any request with an Origin header is refused, so a web
//     page can never act on someone's behalf.
//   - Only private, link-local, loopback and Tailscale peers are answered.
//   - Every device gets its own App bound to its person, so playlists stay
//     with whoever made them.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"kazoo/backend"

	"github.com/gorilla/websocket"
)

const (
	homeDefaultPort = 8897
	// homeProtocol changes when an older app could misread the server.
	homeProtocol      = 1
	homeDiscoverProbe = "KAZOO-HOME?1"
	maxPairBody       = 4096
)

// homeHello is what an unpaired device may learn about the server.
type homeHello struct {
	Name     string `json:"name"`
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	Port     int    `json:"port"`
	// OS is runtime.GOOS: the app builds folder paths the server's way.
	OS        string   `json:"os"`
	Addresses []string `json:"addresses"`
}

type homePairRequest struct {
	Device string `json:"device"`
	Nonce  string `json:"nonce"`
	Proof  string `json:"proof"`
}

// homeSecretSettings can hold keys or private addresses. Downloads run on the
// server with them, so everyone gets the service, but only the owner sees them.
var homeSecretSettings = []string{"lastfmApiKey", "customTidalApi", "customQobuzApi"}

// homeOwnerMethods can only be called by the owner: they delete or move
// shared files, or change what everyone's downloads do.
var homeOwnerMethods = map[string]bool{
	"SaveSettings":               true,
	"DeleteLibraryTracks":        true,
	"DeleteAlbumRefs":            true,
	"RemoveMissingLibraryTracks": true,
	"RemoveLibraryFolder":        true,
	"EnsureLibraryFolder":        true,
	"ScanLibraryFolder":          true,
	"OrganizeLibraryFolders":     true,
	"PreviewLibraryOrganize":     true,
	"ReconcileLibraryGenres":     true,
	"RepairLibraryGenres":        true,
}

// homeSession is one paired device: its person's App and what it may call.
type homeSession struct {
	device  backend.HomeDevice
	person  backend.HomePerson
	methods map[string]apiHandler
}

type homeServer struct {
	app         *App
	name        string
	port        int
	fingerprint string
	validate    pathValidatorFunc
	hub         *eventHub

	mu       sync.Mutex
	sessions map[int64]*homeSession // by device id
}

// homePeerAllowed keeps the server to the home network and Tailscale, even
// if someone later forwards a port to it.
func homePeerAllowed(remoteAddr string) bool {
	ap, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || tailscaleRange.Contains(ip)
}

var tailscaleRange = netip.MustParsePrefix("100.64.0.0/10")

// homeCertificate loads the server's certificate, creating it on first use.
// Its fingerprint is what paired devices trust, so a damaged file is an
// error, never a reason to quietly make a new one.
func homeCertificate(dir string) (tls.Certificate, string, error) {
	certPath, keyPath := filepath.Join(dir, "home-cert.pem"), filepath.Join(dir, "home-key.pem")
	_, certErr := os.Stat(certPath)
	_, keyErr := os.Stat(keyPath)
	if os.IsNotExist(certErr) && os.IsNotExist(keyErr) {
		if err := createHomeCertificate(certPath, keyPath); err != nil {
			return tls.Certificate{}, "", fmt.Errorf("creating the home certificate: %w", err)
		}
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("loading the home certificate: %w", err)
	}
	return cert, certFingerprint(cert.Certificate[0]), nil
}

func certFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

func createHomeCertificate(certPath, keyPath string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "Kazoo home server"},
		NotBefore:    now.Add(-24 * time.Hour),
		NotAfter:     now.AddDate(30, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"kazoo-home"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := backend.WriteFileAtomic(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		return err
	}
	return backend.WriteFileAtomic(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644)
}

func (a *App) newHomeServer(name string, port int, fingerprint string, limits hubLimits) *homeServer {
	h := &homeServer{
		app:         a,
		name:        name,
		port:        port,
		fingerprint: fingerprint,
		validate:    pathValidator(buildAuthorityRoots()),
		hub:         newEventHub(limits),
		sessions:    map[int64]*homeSession{},
	}
	serveHub.Store(h.hub)
	return h
}

// forDevice returns an App that acts for one person on one device. Shared
// state (queue, databases) lives in the backend package; background work is
// tracked by the App it came from.
func (a *App) forDevice(person backend.PersonID, reply func(string, ...interface{})) *App {
	return &App{ctx: a.ctx, serveMode: true, person: person, reply: reply, root: a}
}

func (h *homeServer) session(r *http.Request) *homeSession {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	// Looked up on every request, so removing a device takes effect at once.
	device, person, ok := backend.AuthenticateHomeDevice(token)
	if !ok {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[device.ID]
	if s == nil {
		app := h.app.forDevice(person.ID, func(name string, data ...interface{}) {
			h.hub.sendTo(device.ID, name, data...)
		})
		methods := app.buildAPIAllowlist(h.validate)
		for name := range homeLocalMethods {
			delete(methods, name)
		}
		// The device reads the shared download settings through these two.
		methods["LoadSettings"] = func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			settings, err := app.LoadSettings()
			if err == nil && !person.Owner {
				// The server uses these itself; nobody else needs them.
				for _, key := range homeSecretSettings {
					if _, ok := settings[key]; ok {
						settings[key] = ""
					}
				}
			}
			return settings, err
		}
		methods["SaveSettings"] = h.saveSettings
		for name, i := range homeImageArg {
			methods[name] = acceptUploads(methods[name], i)
		}
		h.addPeopleMethods(methods, device, person)
		if !person.Owner {
			for name := range homeOwnerMethods {
				methods[name] = func([]json.RawMessage) (interface{}, error) {
					return nil, errors.New("only the owner of the home library can do this")
				}
			}
		}
		s = &homeSession{device: device, person: person, methods: methods}
		h.sessions[device.ID] = s
	}
	return s
}

// acceptUploads lets argument i of a method carry a picture's contents.
func acceptUploads(next apiHandler, i int) apiHandler {
	return func(args []json.RawMessage) (interface{}, error) {
		var source string
		if i < len(args) && json.Unmarshal(args[i], &source) == nil {
			dir, err := backend.EnsureAppDir()
			if err != nil {
				return nil, err
			}
			path, uploaded, err := decodeUploadedImage(source, dir)
			if err != nil {
				return nil, &argError{err.Error()}
			}
			if uploaded {
				defer os.Remove(path)
				quoted, err := json.Marshal(path)
				if err != nil {
					return nil, err
				}
				args = append([]json.RawMessage{}, args...)
				args[i] = quoted
			}
		}
		return next(args)
	}
}

func (h *homeServer) saveSettings(args []json.RawMessage) (interface{}, error) {
	var settings map[string]interface{}
	if err := strictUnmarshal(args, &settings); err != nil {
		return nil, err
	}
	if dp, ok := settings["downloadPath"].(string); ok && strings.TrimSpace(dp) != "" {
		if err := h.validate(dp); err != nil {
			return nil, &argError{"the download folder must be inside the home library's folders"}
		}
	}
	return nil, backend.SaveConfigSettings(settings)
}

// homeOverview is the Home page: who I am, and for the owner, everyone.
type homeOverview struct {
	Server  homeHello            `json:"server"`
	Me      backend.HomePerson   `json:"me"`
	Device  int64                `json:"device"`
	People  []backend.HomePerson `json:"people"`
	Devices []backend.HomeDevice `json:"devices"`
}

func (h *homeServer) addPeopleMethods(methods map[string]apiHandler, device backend.HomeDevice, me backend.HomePerson) {
	ownerOnly := func(fn apiHandler) apiHandler {
		if me.Owner {
			return fn
		}
		return func([]json.RawMessage) (interface{}, error) {
			return nil, errors.New("only the owner of the home library can do this")
		}
	}
	methods["HomeOverview"] = func(args []json.RawMessage) (interface{}, error) {
		if err := strictArity(args, 0); err != nil {
			return nil, err
		}
		people, err := backend.ListHomePeople()
		if err != nil {
			return nil, err
		}
		devices, err := backend.ListHomeDevices()
		if err != nil {
			return nil, err
		}
		out := homeOverview{Server: h.hello(), Me: me, Device: device.ID, People: people, Devices: devices}
		if !me.Owner {
			out.People = []backend.HomePerson{me}
			out.Devices = []backend.HomeDevice{}
			for _, d := range devices {
				if d.PersonID == me.ID {
					out.Devices = append(out.Devices, d)
				}
			}
		}
		return out, nil
	}
	methods["HomeInvitePerson"] = ownerOnly(func(args []json.RawMessage) (interface{}, error) {
		var name string
		if err := strictUnmarshal(args, &name); err != nil {
			return nil, err
		}
		if strings.TrimSpace(name) == "" {
			return nil, &argError{"a name is required"}
		}
		return backend.CreateHomeInvite(0, name, h.fingerprint)
	})
	methods["HomeInviteDevice"] = func(args []json.RawMessage) (interface{}, error) {
		if err := strictArity(args, 0); err != nil {
			return nil, err
		}
		return backend.CreateHomeInvite(me.ID, "", h.fingerprint)
	}
	methods["HomeRemovePerson"] = ownerOnly(func(args []json.RawMessage) (interface{}, error) {
		var id backend.PersonID
		if err := strictUnmarshal(args, &id); err != nil {
			return nil, err
		}
		devices, err := backend.ListHomeDevices()
		if err != nil {
			return nil, err
		}
		if err := backend.RemoveHomePerson(id); err != nil {
			return nil, err
		}
		for _, d := range devices {
			if d.PersonID == id {
				h.forget(d.ID)
			}
		}
		return nil, nil
	})
	methods["HomeRemoveDevice"] = func(args []json.RawMessage) (interface{}, error) {
		var id int64
		if err := strictUnmarshal(args, &id); err != nil {
			return nil, err
		}
		devices, err := backend.ListHomeDevices()
		if err != nil {
			return nil, err
		}
		for _, d := range devices {
			if d.ID == id && (me.Owner || d.PersonID == me.ID) {
				if err := backend.RemoveHomeDevice(id); err != nil {
					return nil, err
				}
				h.forget(id)
				return nil, nil
			}
		}
		return nil, errors.New("device not found")
	}
}

// forget drops a removed device's session and disconnects it.
func (h *homeServer) forget(device int64) {
	h.mu.Lock()
	delete(h.sessions, device)
	h.mu.Unlock()
	h.hub.closeDevice(device)
}

func (h *homeServer) hello() homeHello {
	return homeHello{Name: h.name, Protocol: homeProtocol, Version: backend.AppVersion, Port: h.port, OS: goruntime.GOOS, Addresses: homeAddresses()}
}

// homeAddresses lists where this machine can be reached, home network first,
// so a paired device can also find it over Tailscale.
func homeAddresses() []string {
	out := []string{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, i := range ifaces {
		n := strings.ToLower(i.Name)
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 ||
			strings.HasPrefix(n, "docker") || strings.HasPrefix(n, "br-") || strings.HasPrefix(n, "veth") || strings.HasPrefix(n, "virbr") {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && homePeerAllowed(net.JoinHostPort(ipn.IP.String(), "1")) && !ipn.IP.IsLinkLocalUnicast() {
				out = append(out, ipn.IP.String())
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return !tailscaleRange.Contains(netip.MustParseAddr(out[i])) && tailscaleRange.Contains(netip.MustParseAddr(out[j]))
	})
	return out
}

// handler builds the whole home server.
func (h *homeServer) handler() http.Handler {
	media := backend.MediaHTTPHandler()

	private := http.NewServeMux()
	private.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		serveAPICall(w, r, sessionOf(r).methods)
	})
	private.HandleFunc("/events", h.serveEvents)
	private.Handle("/media/", media)
	private.HandleFunc("/cover", func(w http.ResponseWriter, r *http.Request) {
		if path := r.URL.Query().Get("path"); path != "" && h.validate(path) != nil {
			http.Error(w, "path is outside the library", http.StatusForbidden)
			return
		}
		media.ServeHTTP(w, r)
	})
	private.Handle("/artistart", media)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				backend.Dbgf("home server panic on %s: %v\n", r.URL.Path, p)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		// Browsers add Origin to anything a page could use to change state or
		// read events; the app never sends it.
		if !homePeerAllowed(r.RemoteAddr) || r.Header.Get("Origin") != "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/hello":
			writeJSON(w, h.hello())
			return
		case "/pair":
			h.servePair(w, r)
			return
		}
		s := h.session(r)
		if s == nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		private.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), homeSessionKey{}, s)))
	})
}

type homeSessionKey struct{}

func sessionOf(r *http.Request) *homeSession {
	return r.Context().Value(homeSessionKey{}).(*homeSession)
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (h *homeServer) servePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req homePairRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	pairing, err := backend.RedeemHomeInvite(req.Device, req.Nonce, req.Proof)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, backend.ErrPairingRefused) {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
		return
	}
	fmt.Printf("Paired %q for %s\n", req.Device, pairing.Person.Name)
	writeJSON(w, pairing)
}

func (h *homeServer) serveEvents(w http.ResponseWriter, r *http.Request) {
	if !h.hub.reserve() {
		http.Error(w, "too many event connections", http.StatusServiceUnavailable)
		return
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.hub.release()
		return
	}
	h.hub.registerDevice(conn, sessionOf(r).device.ID)
}

// answerDiscovery replies to "is there a Kazoo home server here?" so nobody
// has to type an address. It says no more than /hello does.
func (h *homeServer) answerDiscovery(conn net.PacketConn) {
	buf := make([]byte, 64)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond) // e.g. a Windows port-unreachable report
			continue
		}
		if string(buf[:n]) != homeDiscoverProbe || !homePeerAllowed(from.String()) {
			continue
		}
		if reply, err := json.Marshal(h.hello()); err == nil {
			conn.WriteTo(reply, from)
		}
	}
}

// printHomeCode is `kazoo home-code [owner]`; the name only matters until the
// first device is paired. It only adds a code to the database, so
// it is safe while the home server is running.
func printHomeCode(args []string) error {
	dir, err := backend.EnsureAppDir()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "home-cert.pem")); err != nil {
		return errors.New("there is no home library here yet; start one with: kazoo home")
	}
	_, fingerprint, err := homeCertificate(dir)
	if err != nil {
		return err
	}
	if err := backend.InitLibraryDB(); err != nil {
		return err
	}
	defer backend.CloseLibraryDB()
	name := "Owner"
	if len(args) > 0 {
		name = args[0]
	}
	code, name, err := homeOwnerCode(name, fingerprint)
	if err != nil {
		return err
	}
	fmt.Printf("Code for %s, valid for 10 minutes: %s\n", name, code)
	return nil
}

// homeOwnerCode makes a code for the owner, or for whoever will become it.
func homeOwnerCode(name, fingerprint string) (code, owner string, err error) {
	people, err := backend.ListHomePeople()
	if err != nil {
		return "", "", err
	}
	id := backend.LocalPerson
	for _, p := range people {
		if p.Owner {
			id, name = p.ID, p.Name
		}
	}
	code, err = backend.CreateHomeInvite(id, name, fingerprint)
	return code, name, err
}

type debugWriter struct{}

func (debugWriter) Write(p []byte) (int, error) {
	backend.Dbgf("home server: %s", p)
	return len(p), nil
}

// addFirstMusic reads the music that is already in the download folder before
// anyone can connect: the first person to do so gets all of it as their own.
func (a *App) addFirstMusic() {
	path := a.serveDownloadPath()
	if path == "" {
		path = backend.GetDefaultMusicPath()
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return
	}
	if added, err := backend.EnsureLibraryFolder(path); err != nil || !added {
		return
	}
	fmt.Printf("Reading the music in %s. This can take a while the first time.\n", path)
	res, err := a.ScanLibraryFolder(path)
	if err != nil {
		fmt.Printf("Could not read it: %v\n", err)
		return
	}
	fmt.Printf("Found %d songs.\n", res.Added)
}

// runHome is `kazoo home [-listen addr] [-name name] [-owner name]`.
func (a *App) runHome(args []string) error {
	host, _ := os.Hostname()
	fs := flag.NewFlagSet("home", flag.ContinueOnError)
	listen := fs.String("listen", fmt.Sprintf("0.0.0.0:%d", homeDefaultPort), "address and port to listen on")
	name := fs.String("name", host, "what this home library is called")
	owner := fs.String("owner", "Owner", "name of the owner, used until the first device is paired")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	_, portText, err := net.SplitHostPort(*listen)
	if err != nil {
		return fmt.Errorf("invalid address %q: %w", *listen, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return fmt.Errorf("invalid port %q", portText)
	}
	dir, err := backend.EnsureAppDir()
	if err != nil {
		return err
	}
	people, err := backend.ListHomePeople()
	if err != nil {
		return err
	}
	cert, fingerprint, err := homeCertificate(dir)
	if err != nil {
		return err
	}
	if len(people) == 0 {
		a.addFirstMusic()
	}
	h := a.newHomeServer(*name, port, fingerprint, defaultHubLimits())

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	srv := newServeHTTPServer(*listen, h.handler())
	// Its messages are about other computers' failed connections.
	srv.ErrorLog = log.New(debugWriter{}, "", 0)
	tlsLn := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}})
	if udp, err := net.ListenPacket("udp4", *listen); err != nil {
		backend.Dbgf("home server: discovery is off: %v\n", err)
	} else {
		defer udp.Close()
		go h.answerDiscovery(udp)
	}

	fmt.Printf("Kazoo home library %q on %s (%s)\n", *name, *listen, strings.Join(homeAddresses(), ", "))
	if len(people) == 0 {
		code, err := backend.CreateHomeInvite(0, *owner, fingerprint)
		if err != nil {
			return err
		}
		fmt.Printf("Nobody is connected yet. In Kazoo, open Settings, choose Connect to a home library, and enter this code within 10 minutes: %s\n", code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServe(ctx, srv, tlsLn, h.hub, a.shutdown)
}
