package main

import (
	"encoding/json"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Was auf einem Deck passiert. Serato meldet über MIDI, ob es läuft; das stimmt auch bei Bedienung am Pult.
type deckState struct {
	on    bool
	lit   time.Time     // Lämpchen ist an seit; Serato lässt es bei angehaltenem Lied blinken
	put   time.Time     // zuletzt von hier aus geladen
	since time.Time     // läuft seit
	acc   time.Duration // davor schon gespielt
	len   time.Duration // 0 = unbekannt
	title string
	art   string
}

func (d *deckState) played() time.Duration {
	if d.on {
		return d.acc + time.Since(d.since)
	}
	return d.acc
}

// Serato lässt ein Deck nach dem Liedende leer weiterlaufen und meldet das nicht.
func (d *deckState) over() bool { return d.on && d.len > 0 && d.played() >= d.len }

func (d *deckState) set(on bool) {
	if on && !d.on {
		d.since = time.Now()
	} else if !on && d.on {
		d.acc += time.Since(d.since)
	}
	d.on = on
}

func other(side string) string {
	if side == "L" {
		return "R"
	}
	return "L"
}

func (s song) duration() time.Duration {
	n := 0
	for _, p := range strings.Split(s.Len, ":") {
		v, err := strconv.Atoi(p)
		if err != nil {
			return 0
		}
		n = n*60 + v
	}
	return time.Duration(n) * time.Second
}

// Rückmeldungen von Serato (dieselben Noten wie die Tasten, 127 = läuft, 0 = steht).
func (s *server) midiIn(b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 0; i+2 < len(b); {
		st := b[i]
		if st >= 0xF0 || st < 0x80 {
			return
		}
		if k := st & 0xF0; k == 0xC0 || k == 0xD0 {
			i += 2
			continue
		}
		n, v := b[i+1], b[i+2]
		i += 3
		s.heard[strconv.Itoa(int(st))+"/"+strconv.Itoa(int(n))] = int(v)
		if k := st & 0xF0; k == 0x90 || k == 0x80 {
			for _, c := range []string{"L", "R"} {
				if n == notes["play"+c] {
					s.live = true
					d := s.decks[c]
					if k == 0x80 || v == 0 {
						d.lit = time.Time{}
						d.set(false)
					} else if d.lit.IsZero() {
						d.lit = time.Now()
					}
				}
				// Am Pult oder von Serato selbst geladen: Titel und Länge sind dann unbekannt.
				if n == notes["load"+c] && k == 0x90 && v > 0 && time.Since(s.decks[c].put) > 4*time.Second {
					d := s.decks[c]
					d.title, d.art, d.len, d.acc, d.since = "", "", 0, 0, time.Now()
				}
			}
		}
	}
}

// Dauerlicht heißt „läuft“, Blinken (alle 0,25 s) heißt „angehalten“.
func (s *server) runLamps() {
	for range time.Tick(50 * time.Millisecond) {
		s.mu.Lock()
		for _, d := range s.decks {
			if !d.on && !d.lit.IsZero() && time.Since(d.lit) > 400*time.Millisecond {
				d.set(true)
				d.since = d.lit
			}
		}
		s.mu.Unlock()
	}
}

func (s *server) note(id string) error {
	n := notes[id]
	if err := s.midi.send(0x90, n, 127); err != nil {
		return err
	}
	time.Sleep(50 * time.Millisecond)
	return s.midi.send(0x80, n, 0)
}

// Ohne Rückmeldung von Serato zählt, was am Handy gedrückt wurde.
func (s *server) tapped(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live {
		return
	}
	switch id {
	case "playL", "playR", "pauseL", "pauseR":
		c := id[len(id)-1:]
		if s.cfg.Ready["pause"+c] {
			s.guess = true
			s.decks[c].set(strings.HasPrefix(id, "play"))
		}
	}
}

// Lied in Serato suchen und laden. Die Sperre „typing“ hält der Aufrufer nicht.
func (s *server) put(sg song, side string) error {
	s.typing.Lock()
	defer s.typing.Unlock()
	s.mu.Lock()
	busy, over := s.live && s.decks[side].on, s.decks[side].over()
	s.mu.Unlock()
	if over { // Lied ist vorbei, Deck läuft leer: anhalten, sonst sperrt Serato das Laden
		s.pause(side)
		time.Sleep(200 * time.Millisecond)
		busy = false
	}
	if busy {
		return errBusy
	}
	if err := seratoSearch(sg.query()); err != nil {
		return err
	}
	s.mu.Lock()
	d := s.decks[side]
	d.put = time.Now()
	s.mu.Unlock()
	if s.note("load"+side) != nil {
		return errMIDI
	}
	s.resetGain(side)
	s.mu.Lock()
	d.acc, d.since, d.len, d.title, d.art = 0, time.Now(), sg.duration(), sg.Title, sg.Artist
	if !s.live {
		d.on = false
	}
	s.mu.Unlock()
	return nil
}

/* ---------- Autoplay ----------
Spielt einen Ordner abwechselnd auf beiden Decks. Das nächste Lied startet, sobald das laufende endet. */

type autoplay struct {
	on    bool
	name  string
	queue []song
	pos   int
	mix   bool
	cur   string // Deck, das gerade führt
	begun bool   // es lief schon etwas
	ready bool   // auf dem anderen Deck liegt das nächste Lied
	next  song
	skip  bool
	held  bool
	err   int
	wait  time.Time // nach einem Fehler erst später noch einmal versuchen
	fails int
	lap   time.Duration
}

func (a *autoplay) take() song {
	if a.pos >= len(a.queue) {
		a.pos = 0
		if a.mix {
			shuffle(a.queue)
		}
	}
	sg := a.queue[a.pos]
	a.pos++
	return sg
}

func shuffle(q []song) { rand.Shuffle(len(q), func(i, j int) { q[i], q[j] = q[j], q[i] }) }

func (s *server) runAuto() {
	for range time.Tick(200 * time.Millisecond) {
		s.autoStep()
	}
}

func (s *server) play(side string) bool {
	for range 2 {
		if s.note("play"+side) != nil {
			return false
		}
		s.tapped("play" + side)
		for range 15 {
			s.mu.Lock()
			on := s.decks[side].on
			s.mu.Unlock()
			if on {
				return true
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return false
}

func (s *server) pause(side string) {
	s.note("pause" + side)
	s.tapped("pause" + side)
}

func (s *server) autoStep() {
	s.mu.Lock()
	a := s.auto
	if a == nil || !a.on {
		s.mu.Unlock()
		return
	}
	// Kurz vor dem Ende anhalten, damit das eigene Autoplay von Serato nicht dazwischenkommt.
	for _, c := range []string{"L", "R"} {
		if d := s.decks[c]; d.on && d.len > 0 && d.played() >= d.len-400*time.Millisecond {
			s.mu.Unlock()
			s.pause(c)
			s.mu.Lock()
			if !s.live {
				d.set(false)
			}
		}
	}
	// Welches Deck führt? Von Hand gestartete Lieder übernehmen.
	l, r := s.decks["L"], s.decks["R"]
	was := a.cur
	switch {
	case l.on && r.on:
		if a.cur = "L"; r.since.After(l.since) {
			a.cur = "R"
		}
	case l.on:
		a.cur = "L"
	case r.on:
		a.cur = "R"
	}
	if l.on || r.on {
		a.begun = true
	}
	if a.cur != was && was != "" {
		a.ready = false
	}
	if time.Now().Before(a.wait) {
		s.mu.Unlock()
		return
	}
	if a.cur == "" {
		a.cur = "R" // nichts läuft: erstes Lied kommt auf das linke Deck
	}
	cur, o := s.decks[a.cur], other(a.cur)
	free := !s.decks[o].on
	if !a.ready {
		if !free || (cur.on && cur.played() < 3*time.Second && !a.skip) {
			s.mu.Unlock()
			return
		}
		sg := a.take()
		a.next = sg
		s.mu.Unlock()
		err := s.put(sg, o)
		s.mu.Lock()
		if err != nil {
			log.Print("Autoplay: ", err)
			a.pos--
			a.err, a.wait = code(err), time.Now().Add(4*time.Second)
			if a.fails++; !a.begun && a.fails > 1 {
				a.on = false
			}
		} else if a.on && s.auto == a {
			a.ready, a.err, a.fails = true, 0, 0
		}
		s.mu.Unlock()
		time.Sleep(700 * time.Millisecond) // Serato braucht einen Moment zum Laden
		return
	}
	left := cur.len - cur.played()
	ended := !cur.on && (cur.len == 0 || left < 4*time.Second || !a.begun)
	a.held = !cur.on && !ended
	due := ended || (cur.on && cur.len > 0 && left <= a.lap) || a.skip
	if !due || !free {
		s.mu.Unlock()
		return
	}
	skip, old := a.skip && cur.on, a.cur
	a.skip, a.held = false, false
	s.mu.Unlock()
	if !s.play(o) {
		s.mu.Lock()
		a.ready = false
		if a.fails++; a.fails > 3 {
			a.on, a.err = false, 503
		}
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	a.cur, a.ready = o, false
	s.mu.Unlock()
	if skip {
		time.Sleep(1500 * time.Millisecond)
		s.pause(old)
	}
}

func (s *server) autoCmd(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("do") {
	case "start":
		var in struct {
			Crate string  `json:"crate"`
			Mix   bool    `json:"mix"`
			Lap   float64 `json:"lap"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 4000)).Decode(&in) != nil {
			http.Error(w, "ungültig", 400)
			return
		}
		if s.midi == nil {
			http.Error(w, s.midiErr, 503)
			return
		}
		s.lib.mu.Lock()
		var q []song
		if s.lib.refresh() == nil {
			q = s.lib.crateSongs(in.Crate)
		}
		s.lib.mu.Unlock()
		if len(q) == 0 {
			http.Error(w, "Der Ordner ist leer", 404)
			return
		}
		if in.Mix {
			shuffle(q)
		}
		if in.Lap <= 0 || in.Lap > 20 {
			in.Lap = 1
		}
		n := strings.Split(in.Crate, "%%")
		s.mu.Lock()
		s.auto = &autoplay{on: true, name: n[len(n)-1], queue: q, mix: in.Mix, lap: time.Duration(in.Lap * float64(time.Second))}
		s.mu.Unlock()
	case "open": // Lied, das in Serato gerade markiert ist, laden und starten; danach macht Serato weiter
		if s.midi == nil {
			http.Error(w, s.midiErr, 503)
			return
		}
		s.mu.Lock()
		busy, side := false, "L"
		for _, c := range []string{"L", "R"} {
			busy = busy || s.decks[c].on && !s.decks[c].over()
		}
		if s.decks["L"].on {
			side = "R"
		}
		s.mu.Unlock()
		if busy {
			http.Error(w, "Es läuft gerade Musik", 425)
			return
		}
		s.typing.Lock()
		defer s.typing.Unlock()
		s.mu.Lock()
		if s.auto != nil {
			s.auto.on = false
		}
		d := s.decks[side]
		d.put, d.title, d.art, d.len, d.acc = time.Now(), "", "", 0, 0
		s.mu.Unlock()
		s.note("load" + side)
		s.resetGain(side)
		time.Sleep(1200 * time.Millisecond)
		ok := false
		for i := 0; i < 4 && !ok; i++ { // Spotify braucht manchmal länger
			ok = s.play(side)
		}
		if !ok {
			http.Error(w, "Es ließ sich nichts starten", 422)
			return
		}
	case "stop":
		s.mu.Lock()
		if s.auto != nil {
			s.auto.on, s.auto.err = false, 0
		}
		s.mu.Unlock()
	case "next":
		s.mu.Lock()
		if s.auto != nil {
			s.auto.skip = true
		}
		s.mu.Unlock()
	default:
		http.Error(w, "unbekannt", 404)
		return
	}
	w.WriteHeader(204)
}

// Ein am Handy geladenes Lied wird im Autoplay das nächste; das verdrängte kommt danach.
func (s *server) wish(sg song, side string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.auto
	if a == nil || !a.on || a.cur == "" || side == a.cur {
		return
	}
	if a.ready && a.pos > 0 {
		a.pos--
	}
	a.ready, a.next = true, sg
}

// Für das Handy; s.mu hält der Aufrufer.
func (s *server) autoState() map[string]any {
	d := map[string]any{}
	for c, x := range s.decks {
		d[c] = map[string]any{"on": x.on && !x.over(), "over": x.over(), "title": x.title}
	}
	out := map[string]any{"decks": d, "known": s.live || s.guess, "live": s.live}
	if a := s.auto; a != nil {
		m := map[string]any{"on": a.on, "name": a.name, "count": len(a.queue), "held": a.held, "err": a.err, "skip": a.skip}
		if a.ready {
			m["next"] = a.next
		}
		out["auto"] = m
	}
	return out
}
