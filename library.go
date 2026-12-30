package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
)

// Liest die Serato-Bibliothek nur. Geschrieben wird dort nie etwas.
type song struct {
	ID     int    `json:"id"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Album  string `json:"album"`
	Len    string `json:"len"`
	key    string // Titel + Interpret, normalisiert
	all    string // zusätzlich Album und Dateiname
}

type library struct {
	mu     sync.Mutex
	dir    string
	mod    time.Time
	songs  []song
	byPath map[string]int
}

func seratoDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Music", "_Serato_")
}

// Serato-Format: 4 Zeichen Name, 4 Byte Länge (Big Endian), Inhalt.
func chunks(b []byte, f func(tag string, v []byte)) {
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b[4:]))
		if n < 0 || n > len(b)-8 {
			return
		}
		f(string(b[:4]), b[8:8+n])
		b = b[8+n:]
	}
}

func text16(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.BigEndian.Uint16(b[2*i:])
	}
	return strings.TrimSpace(strings.TrimRight(string(utf16.Decode(u)), "\x00"))
}

var plain = strings.NewReplacer("ä", "a", "ö", "o", "ü", "u", "ß", "ss", "é", "e", "è", "e", "ê", "e", "ë", "e", "á", "a", "à", "a", "â", "a", "å", "a", "ã", "a",
	"í", "i", "ì", "i", "î", "i", "ï", "i", "ó", "o", "ò", "o", "ô", "o", "õ", "o", "ø", "o", "ú", "u", "ù", "u", "û", "u", "ñ", "n", "ç", "c", "'", "", "’", "", "`", "", "´", "")

// Kleinschreibung, ohne Akzente und Satzzeichen, einfache Leerzeichen.
func norm(s string) string {
	s = plain.Replace(strings.ToLower(s))
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.Is(unicode.Mn, r)
	}), " ")
}

func (l *library) refresh() error {
	p := filepath.Join(l.dir, "database V2")
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if st.ModTime().Equal(l.mod) && l.songs != nil {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	songs, byPath := []song{}, map[string]int{}
	chunks(b, func(tag string, v []byte) {
		if tag != "otrk" {
			return
		}
		var s song
		var path string
		chunks(v, func(t string, x []byte) {
			switch t {
			case "pfil":
				path = text16(x)
			case "tsng":
				s.Title = text16(x)
			case "tart":
				s.Artist = text16(x)
			case "talb":
				s.Album = text16(x)
			case "tlen":
				s.Len = strings.TrimPrefix(strings.SplitN(text16(x), ".", 2)[0], "0")
			}
		})
		if path == "" {
			return
		}
		file := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		if s.Title == "" {
			s.Title = file
		}
		s.ID = len(songs)
		s.key = norm(s.Title + " " + s.Artist)
		s.all = s.key + " " + norm(s.Album+" "+file)
		byPath[path] = s.ID
		songs = append(songs, s)
	})
	if len(songs) == 0 {
		return errors.New("keine Lieder gefunden")
	}
	l.songs, l.byPath, l.mod = songs, byPath, st.ModTime()
	return nil
}

const maxHits = 60

// Alle Wörter müssen vorkommen. Treffer in Titel und Interpret stehen vor Treffern in Album und Dateiname.
func (l *library) find(q string) (hits []song, more bool) {
	words := strings.Fields(norm(q))
	if len(words) == 0 {
		return []song{}, false
	}
	type hit struct{ i, rank int }
	var hs []hit
next:
	for i := range l.songs {
		s, rank := &l.songs[i], 0
		for _, w := range words {
			if !strings.Contains(s.all, w) {
				continue next
			}
			if k := strings.Index(" "+s.key, " "+w); k < 0 {
				rank += 4 // nur mitten im Wort, im Album oder im Dateinamen
			}
		}
		if !strings.HasPrefix(s.key, words[0]) {
			rank++
		}
		hs = append(hs, hit{i, rank})
	}
	sort.SliceStable(hs, func(a, b int) bool {
		if hs[a].rank != hs[b].rank {
			return hs[a].rank < hs[b].rank
		}
		return l.songs[hs[a].i].key < l.songs[hs[b].i].key
	})
	hits = []song{}
	seen := map[string]bool{}
	for _, h := range hs {
		s := l.songs[h.i]
		k := s.key + "|" + norm(s.Album) // dieselbe Aufnahme liegt oft in mehreren Ordnern
		if seen[k] {
			continue
		}
		if len(hits) == maxHits {
			return hits, true
		}
		seen[k] = true
		hits = append(hits, s)
	}
	return hits, false
}

type crate struct {
	Name string `json:"name"`
	File string `json:"file"`
}

func (l *library) crates() []crate {
	fs, _ := filepath.Glob(filepath.Join(l.dir, "Subcrates", "*.crate"))
	out := []crate{}
	for _, f := range fs {
		n := strings.TrimSuffix(filepath.Base(f), ".crate")
		out = append(out, crate{Name: strings.ReplaceAll(n, "%%", " › "), File: n})
	}
	sort.Slice(out, func(a, b int) bool { return strings.ToLower(out[a].Name) < strings.ToLower(out[b].Name) })
	return out
}

func (l *library) crateSongs(name string) []song {
	out := []song{}
	if name == "" || name != filepath.Base(name) {
		return out
	}
	b, err := os.ReadFile(filepath.Join(l.dir, "Subcrates", name+".crate"))
	if err != nil {
		return out
	}
	chunks(b, func(tag string, v []byte) {
		if tag != "otrk" {
			return
		}
		chunks(v, func(t string, x []byte) {
			if i, ok := l.byPath[text16(x)]; ok && t == "ptrk" {
				out = append(out, l.songs[i])
			}
		})
	})
	return out
}

// Suchtext für Serato: so genau, dass möglichst nur dieses Lied übrig bleibt.
func (s song) query() string {
	return strings.ToLower(strings.Join(strings.Fields(s.Title+" "+s.Artist+" "+s.Album), " "))
}

func (s *server) search(w http.ResponseWriter, r *http.Request) {
	l := &s.lib
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refresh() != nil {
		http.Error(w, "Keine Serato-Bibliothek gefunden", 404)
		return
	}
	if c := r.URL.Query().Get("crate"); c != "" {
		reply(w, map[string]any{"songs": l.crateSongs(c), "more": false})
		return
	}
	hits, more := l.find(r.URL.Query().Get("q"))
	reply(w, map[string]any{"songs": hits, "more": more})
}

func (s *server) listCrates(w http.ResponseWriter, r *http.Request) {
	s.lib.mu.Lock()
	defer s.lib.mu.Unlock()
	if s.lib.refresh() != nil {
		http.Error(w, "Keine Serato-Bibliothek gefunden", 404)
		return
	}
	reply(w, map[string]any{"crates": s.lib.crates(), "count": len(s.lib.songs)})
}

var (
	errAccess = errors.New("Bedienungshilfen fehlen")
	errSerato = errors.New("Serato ist nicht geöffnet")
	errFront  = errors.New("Serato ist nicht im Vordergrund")
)

// Lied in Serato suchen und auf ein Deck laden. Der Titel wird mitgeschickt,
// damit nach einer Änderung der Bibliothek nie das falsche Lied geladen wird.
func (s *server) loadSong(w http.ResponseWriter, r *http.Request) {
	side := r.PathValue("side")
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || (side != "L" && side != "R") {
		http.Error(w, "unbekannt", 404)
		return
	}
	var in struct {
		Title string `json:"title"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4000)).Decode(&in)
	s.lib.mu.Lock()
	ok := s.lib.refresh() == nil && id >= 0 && id < len(s.lib.songs) && s.lib.songs[id].Title == in.Title
	var sg song
	if ok {
		sg = s.lib.songs[id]
	}
	s.lib.mu.Unlock()
	if !ok {
		http.Error(w, "Liste ist veraltet", 410)
		return
	}
	if s.midi == nil {
		http.Error(w, s.midiErr, 503)
		return
	}
	s.typing.Lock()
	defer s.typing.Unlock()
	switch err := seratoSearch(sg.query()); err {
	case nil:
	case errAccess:
		http.Error(w, err.Error(), 428)
		return
	case errSerato:
		http.Error(w, err.Error(), 409)
		return
	default:
		http.Error(w, err.Error(), 423)
		return
	}
	n := notes["load"+side]
	if s.midi.send(0x90, n, 127) != nil {
		http.Error(w, "MIDI", 503)
		return
	}
	time.Sleep(50 * time.Millisecond)
	s.midi.send(0x80, n, 0)
	s.mu.Lock()
	delete(s.gain, "gain"+side)
	s.mu.Unlock()
	w.WriteHeader(204)
}
