//go:build !darwin

package main

import (
	"log"
	"os"
	"time"
)

// Nur zum Testen außerhalb des Macs: protokolliert die Signale. Mit DJ_ECHO=1 antwortet es wie Serato.
type midiOut struct{ in func([]byte) }

func openMIDI(name string, in func([]byte)) (*midiOut, error) { return &midiOut{in}, nil }

func (m *midiOut) send(b ...byte) error {
	log.Printf("MIDI % X", b)
	if os.Getenv("DJ_ECHO") != "" && b[0] == 0x90 {
		for _, c := range []string{"L", "R"} {
			v, ok := map[byte]byte{notes["play"+c]: 127, notes["pause"+c]: 0}[b[1]]
			if ok {
				time.AfterFunc(60*time.Millisecond, func() { m.in([]byte{0x90, notes["play"+c], v}) })
			}
		}
	}
	return nil
}
