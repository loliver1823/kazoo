package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"kazoo/backend"
)

// startTestHome runs a real home server (TLS, loopback) on an empty library.
func startTestHome(t *testing.T) (h *homeServer, address, home string) {
	t.Helper()
	home = hermeticHome(t, `{"downloadPath": `+mustJSON(t, "PLACEHOLDER")+`}`)
	music := filepath.Join(home, "Music")
	if err := os.MkdirAll(music, 0755); err != nil {
		t.Fatal(err)
	}
	if err := backend.SaveConfigSettings(map[string]interface{}{"downloadPath": music, "theme": "server-theme", "embedLyrics": true}); err != nil {
		t.Fatal(err)
	}
	if err := backend.InitLibraryDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(backend.CloseLibraryDB)
	dir, err := backend.EnsureAppDir()
	if err != nil {
		t.Fatal(err)
	}
	cert, fingerprint, err := homeCertificate(dir)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	app := &App{serveMode: true}
	t.Cleanup(app.libraryWork.Wait)
	h = app.newHomeServer("Test home", ln.Addr().(*net.TCPAddr).Port, fingerprint, defaultHubLimits())
	srv := &http.Server{Handler: h.handler()}
	go srv.Serve(tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}))
	t.Cleanup(func() { h.hub.closeAll(); srv.Close(); serveHub.Store(nil) })
	return h, ln.Addr().String(), home
}

func pairTest(t *testing.T, h *homeServer, address string, person backend.PersonID, name, device string) *homeClient {
	t.Helper()
	code, err := backend.CreateHomeInvite(person, name, h.fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := pairHome(context.Background(), address, code, device)
	if err != nil {
		t.Fatalf("pairing %s: %v", device, err)
	}
	conf.Addresses = []string{"127.0.0.1"} // keep the test off the real network
	c := newHomeClient(conf, func(string, ...interface{}) {})
	t.Cleanup(c.http.CloseIdleConnections)
	return c
}

func mustCall(t *testing.T, c *homeClient, method string, out interface{}, args ...interface{}) {
	t.Helper()
	if err := c.callInto(context.Background(), method, out, args...); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

// Every App method must be placed on purpose: on this PC or on the server.
// A method in neither would fail once connected; one in both is ambiguous.
func TestHomeMethodsAreAllPlaced(t *testing.T) {
	remote := (&App{serveMode: true}).buildAPIAllowlist(pathValidator(nil))
	typ := reflect.TypeOf(&App{})
	app := map[string]bool{}
	for i := range typ.NumMethod() {
		name := typ.Method(i).Name
		app[name] = true
		if name == "StartServe" {
			continue // main.go calls it; no window ever does
		}
		if _, onServer := remote[name]; !onServer && !homeLocalMethods[name] {
			t.Errorf("%s is neither local (homeLocalMethods) nor in the server's allowlist", name)
		}
	}
	for name := range homeLocalMethods {
		if !app[name] && remote[name] == nil {
			t.Errorf("homeLocalMethods lists %s, which does not exist", name)
		}
	}
	for name := range homeOwnerMethods {
		if remote[name] == nil {
			t.Errorf("homeOwnerMethods lists %s, which the server does not have", name)
		}
	}
}

func TestHomePlaylistsStayWithTheirPerson(t *testing.T) {
	h, address, _ := startTestHome(t)
	// Made before the library was shared: goes to the owner.
	if _, err := backend.CreatePlaylist(backend.LocalPerson, "From before"); err != nil {
		t.Fatal(err)
	}
	owner := pairTest(t, h, address, 0, "Ann", "PC")
	guest := pairTest(t, h, address, 0, "Ben", "Laptop")
	if !owner.conf.Person.Owner || guest.conf.Person.Owner {
		t.Fatalf("owner flags: %+v %+v", owner.conf.Person, guest.conf.Person)
	}
	var id int64
	mustCall(t, guest, "CreatePlaylist", &id, "Ben's")

	names := func(c *homeClient) string {
		var lists []backend.Playlist
		mustCall(t, c, "GetPlaylists", &lists)
		out := []string{}
		for _, p := range lists {
			out = append(out, p.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(owner); got != "From before" {
		t.Errorf("owner sees %q", got)
	}
	if got := names(guest); got != "Ben's" {
		t.Errorf("guest sees %q", got)
	}
	// Knowing the id is not enough, even for the owner.
	for method, args := range map[string][]interface{}{
		"RenamePlaylist":          {id, "Mine now"},
		"DeletePlaylist":          {id},
		"GetPlaylistTracks":       {id},
		"AddTracksToPlaylist":     {id, []int64{1}},
		"RemoveTrackFromPlaylist": {id, 1},
	} {
		if err := owner.callInto(context.Background(), method, nil, args...); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("owner %s on the guest's playlist: %v", method, err)
		}
	}
	if got := names(guest); got != "Ben's" {
		t.Errorf("guest sees %q afterwards", got)
	}
	// A second device of the same person sees the same playlists.
	if got := names(pairTest(t, h, address, guest.conf.Person.ID, "", "Phone")); got != "Ben's" {
		t.Errorf("guest's phone sees %q", got)
	}
}

func TestHomeOwnerOnlyMethods(t *testing.T) {
	h, address, _ := startTestHome(t)
	owner := pairTest(t, h, address, 0, "Ann", "PC")
	guest := pairTest(t, h, address, 0, "Ben", "Laptop")
	calls := map[string][]interface{}{"HomeInvitePerson": {"Cat"}, "HomeRemovePerson": {owner.conf.Person.ID}}
	for name := range homeOwnerMethods {
		calls[name] = nil
	}
	for name, args := range calls {
		err := guest.callInto(context.Background(), name, nil, args...)
		if err == nil || !strings.Contains(err.Error(), "only the owner") {
			t.Errorf("guest %s: %v", name, err)
		}
	}
	var overview homeOverview
	mustCall(t, guest, "HomeOverview", &overview)
	if len(overview.People) != 1 || len(overview.Devices) != 1 {
		t.Errorf("a guest sees other people: %+v", overview)
	}
	if err := guest.callInto(context.Background(), "HomeRemoveDevice", nil, 1); err == nil {
		t.Error("a guest removed the owner's device")
	}
	// Local-only methods don't exist on the server at all.
	if err := owner.callInto(context.Background(), "GetFetchHistory", nil); err == nil || !strings.Contains(err.Error(), "unknown method") {
		t.Errorf("GetFetchHistory on the server: %v", err)
	}
	if err := owner.callInto(context.Background(), "SaveSettings", nil, map[string]interface{}{"downloadPath": t.TempDir()}); err == nil {
		t.Error("the download folder was moved outside the library")
	}
}

func TestHomeRemovedDeviceIsOutAtOnce(t *testing.T) {
	h, address, _ := startTestHome(t)
	owner := pairTest(t, h, address, 0, "Ann", "PC")
	guest := pairTest(t, h, address, 0, "Ben", "Laptop")
	mustCall(t, guest, "GetPlaylists", nil)

	events := make(chan string, 16)
	guest.emit = func(name string, data ...interface{}) {
		if name == "home:status" {
			b, _ := json.Marshal(data)
			events <- string(b)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go guest.follow(ctx)
	waitForEvent(t, events, `"online":true`)

	mustCall(t, owner, "HomeRemovePerson", nil, guest.conf.Person.ID)
	waitForEvent(t, events, `"signedOut":true`)
	if err := guest.callInto(context.Background(), "GetPlaylists", nil); err != errHomeSignedOut {
		t.Errorf("after removal: %v", err)
	}
	if err := owner.callInto(context.Background(), "HomeRemovePerson", nil, owner.conf.Person.ID); err == nil {
		t.Error("the owner was removed")
	}
}

func waitForEvent(t *testing.T, events <-chan string, want string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			if strings.Contains(e, want) {
				return
			}
		case <-deadline:
			t.Fatalf("no event containing %s", want)
		}
	}
}

// An answer to one device's request must not appear on another's screen;
// news about the shared library must reach everyone.
func TestHomeEventsReachTheRightDevices(t *testing.T) {
	h, address, _ := startTestHome(t)
	a := pairTest(t, h, address, 0, "Ann", "PC")
	b := pairTest(t, h, address, 0, "Ben", "Laptop")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen := map[*homeClient]chan string{a: make(chan string, 16), b: make(chan string, 16)}
	for c, ch := range seen {
		c.emit = func(name string, _ ...interface{}) { ch <- name }
		go c.follow(ctx)
		waitForEvent(t, ch, "home:status")
	}
	mustCall(t, a, "GetPlaylists", nil) // creates a's session
	h.mu.Lock()
	var device int64
	for id, s := range h.sessions {
		if s.person.Name == "Ann" {
			device = id
		}
	}
	h.mu.Unlock()
	h.app.forDevice(1, func(name string, data ...interface{}) { h.hub.sendTo(device, name, data...) }).emitReply("metadata-stream", 1)
	h.app.emit("library:changed", 1)
	waitForEvent(t, seen[a], "metadata-stream")
	if got := <-seen[b]; got != "library:changed" {
		t.Errorf("Ben's first event is %q, want only library:changed", got)
	}
}

func TestHomePairingCodes(t *testing.T) {
	h, address, _ := startTestHome(t)
	pair := func(code string) error {
		_, err := pairHome(context.Background(), address, code, "PC")
		return err
	}
	code, err := backend.CreateHomeInvite(0, "Ann", h.fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if err := pair("0000-0000"); err == nil {
		t.Fatal("a wrong code paired")
	}
	if err := pair(" " + strings.ToLower(strings.ReplaceAll(code, "-", " "))); err != nil {
		t.Fatalf("the code typed loosely: %v", err)
	}
	if err := pair(code); err == nil {
		t.Fatal("a used code paired again")
	}

	// Ten wrong guesses spend the code.
	code, err = backend.CreateHomeInvite(0, "Ben", h.fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	nonce := strings.Repeat("ab", 32)
	for range 10 {
		if _, err := backend.RedeemHomeInvite("PC", nonce, "guess"); err != backend.ErrPairingRefused {
			t.Fatal(err)
		}
	}
	if err := pair(code); err == nil {
		t.Fatal("the code survived ten wrong guesses")
	}
	if _, err := backend.CreateHomeInvite(0, "ann", h.fingerprint); err == nil {
		t.Fatal("two people with one name")
	}
}

// A machine between the app and the server has its own certificate. It can
// pass every message along, but the proofs are tied to the certificate each
// side sees, so it gets no token and cannot answer for the server either.
func TestHomePairingSurvivesAManInTheMiddle(t *testing.T) {
	h, address, _ := startTestHome(t)
	evilDir := t.TempDir()
	evilCert, _, err := homeCertificate(evilDir)
	if err != nil {
		t.Fatal(err)
	}
	upstream := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	defer upstream.CloseIdleConnections()
	var forge bool
	relay := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if forge && r.URL.Path == "/pair" {
			writeJSON(w, backend.HomePairing{Token: "attacker-token", ServerProof: strings.Repeat("0", 64)})
			return
		}
		req, _ := http.NewRequest(r.Method, "https://"+address+r.URL.Path, r.Body)
		resp, err := upstream.Do(req)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: relay}
	go srv.Serve(tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{evilCert}}))
	defer srv.Close()

	code, err := backend.CreateHomeInvite(0, "Ann", h.fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pairHome(context.Background(), ln.Addr().String(), code, "PC"); err == nil {
		t.Fatal("paired through a relay")
	}
	forge = true
	if _, err := pairHome(context.Background(), ln.Addr().String(), code, "PC"); err == nil || !strings.Contains(err.Error(), "couldn't prove") {
		t.Fatalf("forged answer: %v", err)
	}
	people, err := backend.ListHomePeople()
	if err != nil || len(people) != 0 {
		t.Fatalf("someone got in: %v %v", people, err)
	}

	// Once paired, a server with another certificate is refused outright.
	c := pairTest(t, h, address, 0, "Ann", "PC")
	c.http.CloseIdleConnections()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	c.conf.Port, _ = strconv.Atoi(port)
	c.lastDiscovered = time.Now()
	if err := c.callInto(context.Background(), "GetPlaylists", nil); err != errHomeOffline {
		t.Fatalf("call to an impostor: %v", err)
	}
}

// A stale first address must not keep the app from a server that answers on
// another, and a server with another identity never counts.
func TestHomeFindsTheAddressThatWorks(t *testing.T) {
	h, address, _ := startTestHome(t)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := closed.Addr().String()
	closed.Close()
	silent, err := net.Listen("tcp", "127.0.0.1:0") // accepts, never answers
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	for _, list := range [][]string{{address}, {dead, address}, {silent.Addr().String(), dead, address}, {address, dead}} {
		conn, err := raceHome(context.Background(), list, h.fingerprint)
		if err != nil {
			t.Fatalf("%v: %v", list, err)
		}
		if got := conn.RemoteAddr().String(); got != address {
			t.Errorf("connected to %s", got)
		}
		conn.Close()
	}
	if conn, err := raceHome(context.Background(), []string{address, dead}, strings.Repeat("0", len(h.fingerprint))); err == nil {
		conn.Close()
		t.Error("connected to a server with another identity")
	}
}

// Music that was there first belongs to the owner, and `kazoo home-code` lets
// them back in without a connected device.
func TestHomeStatusWaitsForStartup(t *testing.T) {
	_, address, _ := startTestHome(t)
	host, port, err := splitHomeAddress(address)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveHomeConfig(homeConfig{Name: "Home", Port: port, Addresses: []string{host}, Fingerprint: "x", Token: "x"}); err != nil {
		t.Fatal(err)
	}
	a := &App{homeKnown: make(chan struct{})}
	got := make(chan HomeStatus, 1)
	go func() { got <- a.HomeStatus() }()
	select {
	case <-got:
		t.Fatal("answered before the home library was known")
	case <-time.After(50 * time.Millisecond):
	}
	a.startHome()
	t.Cleanup(func() { a.home.Load().stop() })
	if s := <-got; !s.Connected || s.Name != "Home" {
		t.Fatalf("got %+v", s)
	}
}

func TestHomeFirstMusicAndOwnerCode(t *testing.T) {
	h, address, home := startTestHome(t)
	if err := os.WriteFile(filepath.Join(home, "Music", "song.flac"), []byte("not really audio"), 0644); err != nil {
		t.Fatal(err)
	}
	h.app.addFirstMusic()
	owner := pairTest(t, h, address, 0, "Ann", "PC")
	var ids []int64
	mustCall(t, owner, "GetSavedTrackIDs", &ids)
	if len(ids) != 1 {
		t.Errorf("the owner has %d of 1 songs", len(ids))
	}
	code, name, err := homeOwnerCode("Owner", h.fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	again, err := pairHome(context.Background(), address, code, "New PC")
	if err != nil {
		t.Fatal(err)
	}
	if name != "Ann" || !again.Person.Owner || again.Person.ID != owner.conf.Person.ID {
		t.Errorf("the code for %s paired %+v", name, again.Person)
	}
}

func TestHomeServerRefusesStrangers(t *testing.T) {
	h, address, _ := startTestHome(t)
	c := pairTest(t, h, address, 0, "Ann", "PC")
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: homeTLSConfig(h.fingerprint)}}
	defer client.CloseIdleConnections()
	do := func(path, token, origin string) int {
		req, _ := http.NewRequest("POST", "https://"+address+path, strings.NewReader("[]"))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, path := range []string{"/api/GetPlaylists", "/events", "/media/1", "/cover", "/artistart", "/"} {
		for _, token := range []string{"", "nonsense"} {
			if got := do(path, token, ""); got != http.StatusUnauthorized {
				t.Errorf("%s with token %q: %d", path, token, got)
			}
		}
	}
	if got := do("/api/GetPlaylists", c.conf.Token, "https://example.com"); got != http.StatusForbidden {
		t.Errorf("a web page's request: %d", got)
	}
	if got := do("/api/GetPlaylists", c.conf.Token, ""); got != http.StatusOK {
		t.Errorf("the paired device: %d", got)
	}
	for addr, want := range map[string]bool{
		"192.168.0.10:5000": true, "10.1.2.3:5000": true, "100.100.1.1:5000": true, "127.0.0.1:5000": true,
		"[::ffff:192.168.0.10]:5000": true, "[fe80::1%eth0]:5000": true, "[fd7a:115c:a1e0::1]:5000": true,
		"8.8.8.8:5000": false, "100.128.0.1:5000": false, "[2001:db8::1]:5000": false, "garbage": false,
	} {
		if got := homePeerAllowed(addr); got != want {
			t.Errorf("homePeerAllowed(%s) = %v", addr, got)
		}
	}
}

func TestHomeUploadedPictures(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "me.png")
	if err := os.WriteFile(local, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]interface{}{"Artist", local})
	sent, err := inlineLocalImage(raw, 1)
	if err != nil || !strings.Contains(string(sent), "data:image/png;base64,") {
		t.Fatalf("picture was not sent: %.80s %v", sent, err)
	}
	for _, untouched := range []string{"https://example.com/a.png", "/srv/kazoo/a.png"} {
		raw, _ := json.Marshal([]interface{}{"Artist", untouched})
		if got, err := inlineLocalImage(raw, 1); err != nil || !bytes.Equal(got, raw) {
			t.Errorf("%s was changed: %s %v", untouched, got, err)
		}
	}

	h, address, home := startTestHome(t)
	c := pairTest(t, h, address, 0, "Ann", "PC")
	if _, err := c.call(context.Background(), "SetArtistImage", sent); err != nil {
		t.Fatal(err)
	}
	var stored string
	mustCall(t, c, "GetArtistImage", &stored, "Artist")
	if stored == "" {
		t.Error("the picture was not stored")
	}
	left, _ := filepath.Glob(filepath.Join(home, ".spindle", "home-upload-*"))
	if len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	fake := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("not a picture"))
	if err := c.callInto(context.Background(), "SetArtistImage", nil, "Artist", fake); err == nil {
		t.Error("a file that isn't a picture was accepted")
	}
}

// Settings that file downloads come from the server; looks stay per device.
// The PC's own settings must survive being connected.
func TestHomeSettingsAreSplit(t *testing.T) {
	h, address, home := startTestHome(t)
	owner := pairTest(t, h, address, 0, "Ann", "PC")
	guest := pairTest(t, h, address, 0, "Ben", "Laptop")
	var server map[string]interface{}
	mustCall(t, owner, "LoadSettings", &server)

	// The device has its own profile folder with its own config.json.
	deviceHome := t.TempDir()
	useHome := func(dir string) {
		os.Setenv("USERPROFILE", dir)
		os.Setenv("HOME", dir)
	}
	as := func(dir string, fn func()) { useHome(dir); defer useHome(home); fn() }
	own := map[string]interface{}{"downloadPath": filepath.Join(deviceHome, "Music"), "theme": "mine", "embedLyrics": false}
	as(deviceHome, func() {
		if err := backend.SaveConfigSettings(own); err != nil {
			t.Fatal(err)
		}
	})
	own, server = nil, nil

	load := func(c *homeClient) map[string]interface{} {
		// The server shares this process, so fetch its side under its profile.
		var shared map[string]interface{}
		mustCall(t, c, "LoadSettings", &shared)
		c.conf.Shared = shared
		var got map[string]interface{}
		as(deviceHome, func() {
			var err error
			got, err = mergeHomeSettings(shared)
			if err != nil {
				t.Fatal(err)
			}
		})
		return got
	}
	got := load(owner)
	if got["theme"] != "mine" || got["embedLyrics"] != true || got["downloadPath"] != filepath.Join(home, "Music") {
		t.Fatalf("merged settings: %v", got)
	}
	got["theme"], got["embedLyrics"], got["operatingSystem"] = "new look", false, "nonsense"
	if changed := changedSharedSettings(owner.conf.Shared, got); len(changed) != 1 || changed["embedLyrics"] != false {
		t.Errorf("changes for the server: %v", changed)
	}
	if err := guest.callInto(context.Background(), "SaveSettings", nil, got); err == nil {
		t.Error("a guest changed the shared settings")
	}

	// A key works for everyone through the server, but only the owner sees it.
	mustCall(t, owner, "LoadSettings", &server)
	server["lastfmApiKey"] = "the-key"
	mustCall(t, owner, "SaveSettings", nil, server)
	for c, want := range map[*homeClient]string{owner: "the-key", guest: ""} {
		var seen map[string]interface{}
		mustCall(t, c, "LoadSettings", &seen)
		if seen["lastfmApiKey"] != want {
			t.Errorf("%s sees the key as %q", c.conf.Person.Name, seen["lastfmApiKey"])
		}
	}
	if backend.GetLastfmApiKeySetting() != "the-key" {
		t.Error("the server lost its key")
	}
}

// "My library": each person's own picks, joined by what they download.
func TestHomeMyLibrary(t *testing.T) {
	h, address, home := startTestHome(t)
	music := filepath.Join(home, "Music")
	add := func(name string) string {
		t.Helper()
		path := filepath.Join(music, name)
		if err := os.WriteFile(path, []byte("not really audio"), 0644); err != nil {
			t.Fatal(err)
		}
		backend.ImportDownloadedFile(music, path)
		if len(backend.TrackIDsForPaths([]string{path})) != 1 {
			t.Fatalf("%s was not indexed", name)
		}
		return path
	}
	add("before.flac")
	owner := pairTest(t, h, address, 0, "Ann", "PC")
	guest := pairTest(t, h, address, 0, "Ben", "Laptop")
	later := add("later.flac")

	count := func(c *homeClient, mine bool) int {
		t.Helper()
		var tracks []backend.LibraryTrack
		mustCall(t, c, "GetLibraryTracks", &tracks, map[string]interface{}{"mine": mine})
		var stats backend.LibStats
		mustCall(t, c, "GetLibraryStats", &stats, mine)
		if stats.Tracks != len(tracks) {
			t.Errorf("stats say %d, the list has %d", stats.Tracks, len(tracks))
		}
		return len(tracks)
	}
	// What the owner had before sharing is theirs; the rest is up to people.
	if got := [4]int{count(owner, true), count(owner, false), count(guest, true), count(guest, false)}; got != [4]int{1, 2, 0, 2} {
		t.Fatalf("mine/everything for owner and guest: %v", got)
	}
	ids := backend.TrackIDsForPaths([]string{later})
	mustCall(t, guest, "SetTracksSaved", nil, append(ids, 999999), true)
	mustCall(t, guest, "SetTracksSaved", nil, ids, true) // again: no harm
	var saved []int64
	mustCall(t, guest, "GetSavedTrackIDs", &saved)
	if len(saved) != 1 || saved[0] != ids[0] || count(owner, true) != 1 {
		t.Fatalf("saved %v", saved)
	}
	for _, method := range []string{"GetLibraryAlbums", "GetLibraryArtistsList", "GetLibraryAlbumArtists"} {
		mustCall(t, guest, method, nil, "", "name", false, true)
	}
	for _, field := range []string{"genre", "year", "artist"} {
		mustCall(t, guest, "GetLibraryFacets", nil, field, true)
	}
	mustCall(t, guest, "SetTracksSaved", nil, ids, false)
	if count(guest, true) != 0 || count(guest, false) != 2 {
		t.Error("removing from My library went wrong")
	}

	// Both ask for the same download: one queue row, both get it.
	backend.SetQueuePaused(true)
	item := map[string]interface{}{"track_name": "X", "spotify_id": "sp1", "people": []int{77}}
	var first, second string
	mustCall(t, owner, "EnqueueDownload", &first, item)
	mustCall(t, guest, "EnqueueDownload", &second, item)
	if first == "" || first != second {
		t.Fatalf("queued twice: %q %q", first, second)
	}
	backend.SkipDownloadItem(first, later)
	path, people := backend.QueueItemResult(first)
	if path != later || len(people) != 2 || people[0] != owner.conf.Person.ID || people[1] != guest.conf.Person.ID {
		t.Fatalf("finished item: %q for %v", path, people)
	}
	if err := backend.SaveDownloadedTrack(people, path); err != nil {
		t.Fatal(err)
	}
	if count(owner, true) != 2 || count(guest, true) != 1 {
		t.Error("the download did not join both libraries")
	}
	mustCall(t, owner, "RemoveDownloadItems", nil, []string{first})
}
