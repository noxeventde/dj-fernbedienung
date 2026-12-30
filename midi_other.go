//go:build !darwin

package main

import (
	"log"
	"os"
	"sync"
	"time"
)

// Nur zum Testen außerhalb des Macs: protokolliert die Signale. Mit DJ_ECHO=1 antwortet es wie Serato.
var (
	mu    sync.Mutex
	lamps sync.Once
	runs  = map[string]bool{}
)

// Wie das echte Serato: Bei angehaltenem Lied blinkt das Lämpchen.
func (m *midiOut) blink() {
	for i := byte(0); ; i ^= 127 {
		time.Sleep(250 * time.Millisecond)
		for _, c := range []string{"L", "R"} {
			mu.Lock()
			on := runs[c]
			mu.Unlock()
			if !on {
				m.in([]byte{0x90, notes["play"+c], i})
			}
		}
	}
}

type midiOut struct{ in func([]byte) }

func openMIDI(name string, in func([]byte)) (*midiOut, error) { return &midiOut{in}, nil }

func (m *midiOut) send(b ...byte) error {
	log.Printf("MIDI % X", b)
	if os.Getenv("DJ_ECHO") != "" && b[0] == 0x90 {
		lamps.Do(func() { go m.blink() })
	}
	if os.Getenv("DJ_ECHO") != "" && b[0] == 0x90 {
		for _, c := range []string{"L", "R"} {
			v, ok := map[byte]byte{notes["play"+c]: 127, notes["pause"+c]: 0}[b[1]]
			if ok {
				time.AfterFunc(60*time.Millisecond, func() {
					mu.Lock()
					runs[c] = v > 0
					mu.Unlock()
					m.in([]byte{0x90, notes["play"+c], v})
				})
			}
		}
	}
	return nil
}
