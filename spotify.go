package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

/* ---------- Spotify-Playlists ----------
Serato hat keine Schnittstelle, um eine Playlist zu öffnen. Deshalb klickt und tippt das Programm in
Serato, und nur dort. Playlists und Klickpunkte stehen in Musik/DJ Fernbedienung/spotify.json. */

type step struct {
	At    []float64 `json:"at"`    // Klickpunkt im Serato-Fenster; negative Werte zählen von rechts oder unten
	Twice bool      `json:"twice"` // Doppelklick
	Text  string    `json:"text"`  // {name} steht für die Playlist
	Key   string    `json:"key"`   // eine der Tasten aus seratoKeys
	Tap   string    `json:"tap"`   // MIDI-Taste, {D} steht für das Deck
	Wait  int       `json:"wait"`  // Millisekunden
}

type spotFile struct {
	Lists []struct {
		Name string `json:"name"` // Anzeige am Handy
		Find string `json:"find"` // Suchtext in Serato, falls abweichend
	} `json:"lists"`
	Steps map[string][]step `json:"steps"`
}

func (s *server) spotConf() (f spotFile) {
	home, _ := os.UserHomeDir()
	b, err := os.ReadFile(filepath.Join(home, "Music", appName, "spotify.json"))
	if err == nil {
		if err = json.Unmarshal(b, &f); err != nil {
			log.Print("spotify.json: ", err)
		}
	}
	return
}

func (s *server) spotNames() []string {
	out := []string{}
	for _, l := range s.spotConf().Lists {
		out = append(out, l.Name)
	}
	return out
}

// Die Sperre „typing“ hält der Aufrufer.
func (s *server) runSteps(steps []step, find, side string) error {
	if err := seratoReady(); err != nil {
		return err
	}
	for _, x := range steps {
		var err error
		switch {
		case len(x.At) == 2:
			err = seratoClick(x.At[0], x.At[1], x.Twice)
		case x.Text != "":
			err = seratoType(strings.ReplaceAll(x.Text, "{name}", find))
		case x.Key != "":
			err = seratoKey(x.Key)
		case x.Tap != "":
			id := strings.ReplaceAll(x.Tap, "{D}", side)
			if _, ok := notes[id]; ok {
				if strings.HasPrefix(id, "load") {
					s.mu.Lock()
					d := s.decks[side]
					d.put, d.title, d.art, d.len, d.acc = time.Now(), "", "", 0, 0
					s.mu.Unlock()
					s.resetGain(side)
				}
				err = s.note(id)
			}
		}
		if err != nil {
			return err
		}
		time.Sleep(time.Duration(min(5000, max(0, x.Wait))) * time.Millisecond)
	}
	return nil
}

func (s *server) spotCmd(w http.ResponseWriter, r *http.Request) {
	do := r.PathValue("do")
	var in struct {
		Name string `json:"name"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4000)).Decode(&in)
	if s.midi == nil {
		http.Error(w, s.midiErr, 503)
		return
	}
	f := s.spotConf()
	s.typing.Lock()
	defer s.typing.Unlock()
	s.mu.Lock()
	if do != "open" {
		in.Name = s.spot
	}
	s.mu.Unlock()
	find := ""
	for _, l := range f.Lists {
		if l.Name == in.Name {
			if find = l.Find; find == "" {
				find = l.Name
			}
		}
	}
	if find == "" || f.Steps[do] == nil && do != "stop" {
		http.Error(w, "Playlist unbekannt", 404)
		return
	}
	if do == "stop" {
		s.mu.Lock()
		s.spot = ""
		s.mu.Unlock()
		if err := s.runSteps(f.Steps["stop"], find, "L"); err != nil {
			log.Print("Spotify: ", err)
		}
		w.WriteHeader(204)
		return
	}
	// Auf das freie Deck laden, danach das bisherige anhalten.
	s.mu.Lock()
	side, old := "L", ""
	if s.decks["L"].on {
		side, old = "R", "L"
	} else if s.decks["R"].on {
		old = "R"
	}
	both := s.decks["L"].on && s.decks["R"].on
	if s.auto != nil {
		s.auto.on = false
	}
	s.mu.Unlock()
	if both {
		s.pause("R")
		time.Sleep(200 * time.Millisecond)
	}
	if err := s.runSteps(f.Steps[do], find, side); err != nil {
		http.Error(w, err.Error(), code(err))
		return
	}
	ok := false
	for i := 0; i < 4 && !ok; i++ { // Spotify braucht zum Laden manchmal länger
		ok = s.play(side)
	}
	if !ok {
		http.Error(w, "Es ließ sich nichts starten", 422)
		return
	}
	s.mu.Lock()
	s.spot = in.Name
	s.mu.Unlock()
	if old != "" {
		time.Sleep(700 * time.Millisecond)
		s.pause(old)
	}
	w.WriteHeader(204)
}

// Nach einem Musikwunsch die Playlist in Serato wieder öffnen, damit es dort weitergeht.
func (s *server) spotBack() {
	s.mu.Lock()
	name := s.spot
	s.mu.Unlock()
	f := s.spotConf()
	if name == "" || f.Steps["back"] == nil {
		return
	}
	for _, l := range f.Lists {
		if l.Name == name {
			if l.Find == "" {
				l.Find = name
			}
			time.Sleep(900 * time.Millisecond)
			s.typing.Lock()
			if err := s.runSteps(f.Steps["back"], l.Find, "L"); err != nil {
				log.Print("Spotify: ", err)
			}
			s.typing.Unlock()
		}
	}
}
