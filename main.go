package main

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

const (
	version  = "1.7"
	appName  = "DJ Fernbedienung"
	basePort = 8765
)

//go:embed phone.html
var phoneHTML []byte

//go:embed icon.png
var iconPNG []byte

//go:embed mac.html
var macHTML []byte

// Reihenfolge und Noten nie ändern, sonst passen gespeicherte Serato-Belegungen nicht mehr.
var notes = map[string]byte{
	"jingle1": 36, "jingle2": 37, "jingle3": 38, "jingle4": 39,
	"vocalL": 40, "vocalR": 41,
	"fxL": 42, "fxR": 43,
	"loopL": 44, "loopR": 45,
	"playL": 46, "playR": 47,
	"listUp": 48, "listDown": 49, "loadL": 50, "loadR": 51,
	"pauseL": 52, "pauseR": 53,
}

// Regler (Control Change), gleiche Regel: Nummern nie ändern.
var ccs = map[string]byte{"cross": 20, "volL": 21, "volR": 22}

// Lautstärke je Deck (Serato: Gain, „Relative Binary Offset“, 64 = keine Änderung).
var gainCC = map[string]byte{"gainL": 23, "gainR": 24}

const (
	gainMax  = 20 // so viele Schritte hat der Gain-Regler von ganz leise bis ganz laut
	gainMid  = gainMax / 2
	gainOver = 4 // am Anschlag etwas weiter drehen, damit ganz leise und ganz laut sicher erreicht werden
)

func known(id string) bool {
	_, a := notes[id]
	_, b := ccs[id]
	_, c := gainCC[id]
	return a || b || c
}

type config struct {
	Token string            `json:"token"`
	Ready map[string]bool   `json:"ready"`
	Names map[string]string `json:"names"`
}

type server struct {
	mu        sync.Mutex
	cfg       config
	dir       string
	midi      *midiOut
	midiErr   string
	lastPhone time.Time
	faders    map[string]*fader
	gain      map[string]*gainPos
	lib       library
	typing    sync.Mutex
	decks     map[string]*deckState
	live      bool           // Serato meldet Play und Pause zurück
	guess     bool           // sonst: aus den Tasten am Handy geschlossen
	heard     map[string]int // letzte Rückmeldungen, zur Diagnose
	auto      *autoplay
	spot      string // laufende Spotify-Playlist
}

// Serato stellt die Lautstärke beim Laden selbst ein (Auto-Gain) und meldet sie nicht zurück.
// Deshalb wird nur verschoben: Die Mitte steht für die Einstellung von Serato, Sprünge gibt es nicht.
type gainPos struct{ cur, target int }

func (s *server) runGain() {
	for range time.Tick(20 * time.Millisecond) {
		s.mu.Lock()
		for id, g := range s.gain {
			d, v := 0, byte(64)
			if g.target > g.cur {
				d, v = 1, 65
			} else if g.target < g.cur {
				d, v = -1, 63
			}
			if d != 0 && s.midi != nil && s.midi.send(0xB0, gainCC[id], v) == nil {
				g.cur += d
			}
		}
		s.mu.Unlock()
	}
}

func (s *server) resetGain(side string) {
	s.mu.Lock()
	s.gain["gain"+side] = &gainPos{gainMid, gainMid}
	s.mu.Unlock()
}

func (s *server) setGain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Value int `json:"value"`
	}
	if _, ok := gainCC[id]; !ok {
		http.Error(w, "unbekannt", 404)
		return
	}
	if json.NewDecoder(io.LimitReader(r.Body, 200)).Decode(&in) != nil {
		http.Error(w, "ungültig", 400)
		return
	}
	if s.midi == nil {
		http.Error(w, s.midiErr, 503)
		return
	}
	v := min(gainMax, max(0, in.Value))
	s.mu.Lock()
	g := s.gain[id]
	// Vom Anschlag zurück: der echte Regler steht dort am Ende, nicht darüber hinaus.
	g.cur = min(gainMax, max(0, g.cur))
	switch v {
	case 0:
		g.target = -gainOver
	case gainMax:
		g.target = gainMax + gainOver
	default:
		g.target = v
	}
	s.mu.Unlock()
	w.WriteHeader(204)
}

// Regler fahren weich zum Ziel, damit es keine Lautstärkesprünge gibt.
type fader struct {
	cur, target, step float64
	sent              int
}

func (s *server) runFaders() {
	for range time.Tick(15 * time.Millisecond) {
		s.mu.Lock()
		for id, f := range s.faders {
			if d := f.target - f.cur; d > f.step {
				f.cur += f.step
			} else if d < -f.step {
				f.cur -= f.step
			} else {
				f.cur = f.target
			}
			if v := int(f.cur + .5); v != f.sent && s.midi != nil {
				if s.midi.send(0xB0, ccs[id], byte(v)) == nil {
					f.sent = v
				}
			}
		}
		s.mu.Unlock()
	}
}

// Regler bewegen: value 0–127, ms = gewünschte Dauer für den ganzen Weg.
func (s *server) fade(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := ccs[id]; !ok {
		http.Error(w, "unbekannt", 404)
		return
	}
	if s.midi == nil {
		http.Error(w, s.midiErr, 503)
		return
	}
	var in struct {
		Value float64 `json:"value"`
		Ms    float64 `json:"ms"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 200)).Decode(&in) != nil {
		http.Error(w, "ungültig", 400)
		return
	}
	in.Value = min(127, max(0, in.Value))
	in.Ms = min(20000, max(150, in.Ms))
	s.mu.Lock()
	f := s.faders[id]
	f.target = in.Value
	f.step = max(0.01, math.Abs(f.target-f.cur)*15/in.Ms)
	s.mu.Unlock()
	w.WriteHeader(204)
}

func dataDir() string {
	base, err := os.UserConfigDir() // macOS: ~/Library/Application Support
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, appName)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		serve()
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "fenster" { // zur Prüfung: Lage eines Fensters
		fmt.Println(windowOf(os.Args[2]))
		return
	}
	launch()
}

func localURL(path string) string { return fmt.Sprintf("http://127.0.0.1:%d%s", basePort, path) }

func runningVersion() string {
	c := http.Client{Timeout: 700 * time.Millisecond}
	r, err := c.Get(localURL("/version"))
	if err != nil {
		return ""
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(r.Body, 100))
	return string(b)
}

// Doppelklick: Hintergrunddienst starten (falls nötig) und die Übersicht öffnen.
func launch() {
	want := appName + " " + version
	if v := runningVersion(); v != want {
		if strings.HasPrefix(v, appName) {
			http.Post(localURL("/local/quit"), "application/json", nil)
			time.Sleep(700 * time.Millisecond)
		}
		exe, err := os.Executable()
		if err != nil {
			fail("Das Programm konnte nicht gestartet werden.")
		}
		os.MkdirAll(dataDir(), 0o700)
		cmd := exec.Command(exe, "serve")
		if f, err := os.Create(filepath.Join(dataDir(), "protokoll.txt")); err == nil {
			cmd.Stdout, cmd.Stderr = f, f
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			fail("Das Programm konnte nicht gestartet werden.")
		}
		ok := false
		for i := 0; i < 50 && !ok; i++ {
			time.Sleep(150 * time.Millisecond)
			ok = runningVersion() == want
		}
		if !ok {
			fail("Die Fernbedienung konnte nicht gestartet werden. Bitte den Mac neu starten und es noch einmal versuchen.")
		}
	}
	if runtime.GOOS == "darwin" {
		exec.Command("/usr/bin/open", localURL("/")).Run()
	}
}

func fail(msg string) {
	if runtime.GOOS == "darwin" {
		exec.Command("/usr/bin/osascript", "-e", `display alert "`+appName+`" message "`+msg+`"`).Run()
	}
	log.Fatal(msg)
}

func serve() {
	s := &server{decks: map[string]*deckState{"L": {}, "R": {}}, heard: map[string]int{}, dir: dataDir(), lib: library{dir: seratoDir()}, gain: map[string]*gainPos{"gainL": {gainMid, gainMid}, "gainR": {gainMid, gainMid}}, faders: map[string]*fader{
		"cross": {cur: 64, target: 64, sent: 64},
		"volL":  {cur: 127, target: 127, sent: 127}, "volR": {cur: 127, target: 127, sent: 127},
	}}
	os.MkdirAll(s.dir, 0o700)
	s.load()
	ln, err := net.Listen("tcp4", fmt.Sprintf(":%d", basePort))
	if err != nil {
		log.Fatal(err)
	}
	if s.midi, err = openMIDI(appName, s.midiIn); err != nil {
		s.midi, s.midiErr = nil, err.Error()
		log.Print(err)
	}

	go s.runFaders()
	go s.runGain()
	if s.midi != nil {
		go s.runAuto()
		go s.runLamps()
	}
	if _, err := os.Stat(filepath.Join(s.lib.dir, "database V2")); err == nil {
		go askAccess()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, appName+" "+version) })
	mux.HandleFunc("GET /{$}", local(func(w http.ResponseWriter, r *http.Request) { page(w, macHTML) }))
	icon := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(iconPNG)
	}
	mux.HandleFunc("GET /icon.png", icon)
	mux.HandleFunc("GET /apple-touch-icon.png", icon)
	mux.HandleFunc("GET /favicon.ico", icon)
	mux.HandleFunc("GET /local/state", local(s.localState))
	mux.HandleFunc("GET /local/qr.png", local(s.qr))
	mux.HandleFunc("POST /local/quit", local(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
		go func() { time.Sleep(200 * time.Millisecond); os.Exit(0) }()
	}))
	// Seite enthält nichts Geheimes; jede Aktion prüft den Schlüssel.
	mux.HandleFunc("GET /h/{token}", func(w http.ResponseWriter, r *http.Request) { page(w, s.phonePage()) })
	mux.HandleFunc("GET /api/state", s.auth(s.state))
	mux.HandleFunc("POST /api/tap/{id}", s.auth(s.tap))
	mux.HandleFunc("POST /api/fade/{id}", s.auth(s.fade))
	mux.HandleFunc("GET /api/search", s.auth(s.search))
	mux.HandleFunc("GET /api/crates", s.auth(s.listCrates))
	mux.HandleFunc("POST /api/song/{id}/{side}", s.auth(s.loadSong))
	mux.HandleFunc("POST /api/spot/{do}", s.auth(s.spotCmd))
	mux.HandleFunc("POST /api/auto/{do}", s.auth(s.autoCmd))
	mux.HandleFunc("POST /api/gain/{id}", s.auth(s.setGain))
	mux.HandleFunc("POST /api/teach/{id}", s.auth(s.teach))
	mux.HandleFunc("POST /api/config/{id}", s.auth(s.setConfig))

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 10 * time.Minute}
	log.Fatal(srv.Serve(ln))
}

// Eine Datei „seite.html“ in Musik/DJ Fernbedienung ersetzt die eingebaute Handy-Seite.
// So lässt sich die Oberfläche ändern, ohne das Programm neu zu installieren.
func pageFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Music", appName, "seite.html")
}

func (s *server) phonePage() []byte {
	if b, err := os.ReadFile(pageFile()); err == nil && strings.Contains(string(b), "DJ Fernbedienung") {
		return b
	}
	return phoneHTML
}

// Ändert sich, sobald das Handy die Seite neu laden soll.
func pageVersion() string {
	if st, err := os.Stat(pageFile()); err == nil {
		return fmt.Sprintf("%s-%d", version, st.ModTime().Unix())
	}
	return version
}

func page(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Write(b)
}

// Nur vom Mac selbst aus erreichbar; Host- und Origin-Prüfung gegen fremde Webseiten.
func local(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		ip := net.ParseIP(host)
		want := fmt.Sprintf("127.0.0.1:%d", basePort)
		origin := r.Header.Get("Origin")
		if ip == nil || !ip.IsLoopback() || r.Host != want || (origin != "" && origin != "http://"+want) {
			http.Error(w, "Bitte den QR-Code auf dem Mac scannen.", 403)
			return
		}
		h(w, r)
	}
}

func (s *server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Key")), []byte(s.cfg.Token)) != 1 {
			http.Error(w, "Schlüssel ungültig", 401)
			return
		}
		s.mu.Lock()
		s.lastPhone = time.Now()
		s.mu.Unlock()
		h(w, r)
	}
}

func (s *server) load() {
	b, err := os.ReadFile(filepath.Join(s.dir, "einstellungen.json"))
	if err == nil {
		json.Unmarshal(b, &s.cfg)
	}
	if s.cfg.Ready == nil {
		s.cfg.Ready = map[string]bool{}
	}
	if s.cfg.Names == nil {
		s.cfg.Names = map[string]string{}
	}
	if len(s.cfg.Token) < 16 {
		k := make([]byte, 8)
		rand.Read(k)
		s.cfg.Token = hex.EncodeToString(k)
		s.save()
	}
}

func (s *server) save() error {
	b, _ := json.MarshalIndent(s.cfg, "", "  ")
	p := filepath.Join(s.dir, "einstellungen.json")
	if err := os.WriteFile(p+".neu", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".neu", p)
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func (s *server) state(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, gain := map[string]int{}, map[string]int{}
	for id, x := range s.gain {
		gain[id] = min(gainMax, max(0, x.target))
	}
	for id, f := range s.faders {
		v[id] = int(f.target + .5)
	}
	out := s.autoState()
	for k, x := range map[string]any{"version": pageVersion(), "gain": gain, "midi": s.midi != nil, "values": v, "ready": s.cfg.Ready, "names": s.cfg.Names} {
		out[k] = x
	}
	reply(w, out)
}

func (s *server) tap(w http.ResponseWriter, r *http.Request) {
	n, ok := notes[r.PathValue("id")]
	if !ok {
		http.Error(w, "unbekannt", 404)
		return
	}
	if s.midi == nil {
		http.Error(w, s.midiErr, 503)
		return
	}
	if err := s.midi.send(0x90, n, 127); err != nil {
		http.Error(w, err.Error(), 503)
		return
	}
	time.Sleep(50 * time.Millisecond)
	if err := s.midi.send(0x80, n, 0); err != nil {
		http.Error(w, err.Error(), 503)
		return
	}
	s.tapped(r.PathValue("id"))
	if id := r.PathValue("id"); id == "loadL" || id == "loadR" {
		s.resetGain(id[4:])
	}
	w.WriteHeader(204)
}

// Beim Einrichten: Regler einmal ganz durchfahren, damit Serato ihn erkennt.
func (s *server) teach(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, ok := ccs[id]
	if !ok {
		s.tap(w, r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.midi == nil {
		http.Error(w, s.midiErr, 503)
		return
	}
	f := s.faders[id]
	c := int(f.cur + .5)
	var path []int
	for v := c; v > 0; v -= 8 {
		path = append(path, v)
	}
	for v := 0; v < 127; v += 8 {
		path = append(path, v)
	}
	for v := 127; v > c; v -= 8 {
		path = append(path, v)
	}
	for _, v := range append(path, c) {
		if err := s.midi.send(0xB0, n, byte(v)); err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		time.Sleep(12 * time.Millisecond)
	}
	f.sent = c
	w.WriteHeader(204)
}

func (s *server) setConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !known(id) {
		http.Error(w, "unbekannt", 404)
		return
	}
	var in struct {
		Ready *bool   `json:"ready"`
		Name  *string `json:"name"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 2000)).Decode(&in) != nil {
		http.Error(w, "ungültig", 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.Ready != nil {
		s.cfg.Ready[id] = *in.Ready
	}
	if in.Name != nil {
		n := []rune(strings.TrimSpace(*in.Name))
		if len(n) > 24 {
			n = n[:24]
		}
		s.cfg.Names[id] = string(n)
	}
	if err := s.save(); err != nil {
		http.Error(w, "Speichern fehlgeschlagen", 500)
		return
	}
	w.WriteHeader(204)
}

// WLAN-Adresse des Macs; virtuelle Netze (Parallels, VPN) werden übergangen.
func lanIP() string {
	ifs, _ := net.Interfaces()
	best := ""
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		if !strings.HasPrefix(i.Name, "en") && !strings.HasPrefix(i.Name, "eth") {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || n.IP.IsLinkLocalUnicast() {
				continue
			}
			if best == "" || i.Name == "en0" {
				best = n.IP.String()
			}
		}
	}
	return best
}

func (s *server) phoneURL() string {
	ip := lanIP()
	if ip == "" {
		return ""
	}
	return fmt.Sprintf("http://%s:%d/h/%s", ip, basePort, s.cfg.Token)
}

func (s *server) localState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, v := range s.cfg.Ready {
		if v {
			n++
		}
	}
	reply(w, map[string]any{
		"midi": s.midi != nil, "error": s.midiErr, "url": s.phoneURL(),
		"phone": time.Since(s.lastPhone) < 8*time.Second, "count": n, "live": s.live, "heard": s.heard,
	})
}

func (s *server) qr(w http.ResponseWriter, r *http.Request) {
	u := s.phoneURL()
	if u == "" {
		http.Error(w, "kein Netz", 404)
		return
	}
	b, err := qrcode.Encode(u, qrcode.Medium, 640)
	if err != nil {
		http.Error(w, "Fehler", 500)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}
