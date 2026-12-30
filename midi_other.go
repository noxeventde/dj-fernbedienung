//go:build !darwin

package main

import "log"

// Nur zum Testen außerhalb des Macs: protokolliert die Signale.
type midiOut struct{}

func openMIDI(name string) (*midiOut, error) { return &midiOut{}, nil }

func (m *midiOut) send(b ...byte) error { log.Printf("MIDI % X", b); return nil }
