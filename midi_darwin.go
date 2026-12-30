package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Virtuelle MIDI-Quelle über CoreMIDI, ohne cgo.
type midiOut struct {
	mu       sync.Mutex
	src      uint32
	received func(src uint32, list unsafe.Pointer) int32
	now      func() uint64
}

func openMIDI(name string, in func([]byte)) (m *midiOut, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("CoreMIDI: %v", r)
		}
	}()
	cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	cm, err := purego.Dlopen("/System/Library/Frameworks/CoreMIDI.framework/CoreMIDI", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	sys, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}

	var cfString func(alloc uintptr, s string, enc uint32) uintptr
	var clientCreate func(name, notify, ref uintptr, out *uint32) int32
	var sourceCreate func(client uint32, name uintptr, out *uint32) int32
	var setInt func(obj uint32, prop uintptr, v int32) int32
	var setStr func(obj uint32, prop, v uintptr) int32
	m = &midiOut{}
	purego.RegisterLibFunc(&cfString, cf, "CFStringCreateWithCString")
	purego.RegisterLibFunc(&clientCreate, cm, "MIDIClientCreate")
	purego.RegisterLibFunc(&sourceCreate, cm, "MIDISourceCreate")
	var destCreate func(client uint32, name, proc, ref uintptr, out *uint32) int32
	purego.RegisterLibFunc(&destCreate, cm, "MIDIDestinationCreate")
	purego.RegisterLibFunc(&setInt, cm, "MIDIObjectSetIntegerProperty")
	purego.RegisterLibFunc(&setStr, cm, "MIDIObjectSetStringProperty")
	purego.RegisterLibFunc(&m.received, cm, "MIDIReceived")
	purego.RegisterLibFunc(&m.now, sys, "mach_absolute_time")

	str := func(s string) uintptr { return cfString(0, s, 0x08000100) }
	n := str(name)
	var client uint32
	if st := clientCreate(n, 0, 0, &client); st != 0 {
		return nil, fmt.Errorf("MIDIClientCreate: Fehler %d", st)
	}
	if st := sourceCreate(client, n, &m.src); st != 0 {
		return nil, fmt.Errorf("MIDISourceCreate: Fehler %d", st)
	}
	// Feste Kennung, damit Serato das Gerät nach einem Neustart wiedererkennt.
	setInt(m.src, str("uniqueID"), 0x444A4642)
	setStr(m.src, str("manufacturer"), str("Allround Music"))
	setStr(m.src, str("model"), n)

	// Gegenrichtung: Serato meldet hierüber, welches Deck läuft (gedacht für die Lämpchen am Pult).
	msgs := make(chan []byte, 256)
	go func() {
		for b := range msgs {
			in(b)
		}
	}()
	proc := purego.NewCallback(func(list, ref, src unsafe.Pointer) uintptr {
		readPackets(list, msgs)
		return 0
	})
	var dst uint32
	if st := destCreate(client, n, proc, 0, &dst); st != 0 {
		log.Printf("MIDIDestinationCreate: Fehler %d", st)
		return m, nil
	}
	setInt(dst, str("uniqueID"), 0x444A4643)
	setStr(dst, str("manufacturer"), str("Allround Music"))
	setStr(dst, str("model"), n)
	return m, nil
}

func (m *midiOut) send(b ...byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// MIDIPacketList (4-Byte-Packung): Anzahl@0, Zeit@4, Länge@12, Daten@14
	var words [40]uint64 // 8-Byte-ausgerichtet, groß genug für ein ganzes MIDIPacket
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), 320)
	binary.LittleEndian.PutUint32(buf[0:], 1)
	binary.LittleEndian.PutUint64(buf[4:], m.now())
	binary.LittleEndian.PutUint16(buf[12:], uint16(len(b)))
	copy(buf[14:], b)
	st := m.received(m.src, unsafe.Pointer(&words[0]))
	runtime.KeepAlive(&words)
	if st != 0 {
		return fmt.Errorf("MIDIReceived: Fehler %d", st)
	}
	return nil
}

// MIDIPacketList: Anzahl@0, dann je Paket Zeit (8), Länge (2), Daten. Auf Apple-Chips auf 4 Byte ausgerichtet.
func readPackets(list unsafe.Pointer, out chan<- []byte) {
	if list == nil {
		return
	}
	p := unsafe.Add(list, 4)
	for range *(*uint32)(list) {
		n := int(*(*byte)(unsafe.Add(p, 8))) | int(*(*byte)(unsafe.Add(p, 9)))<<8
		b := append([]byte(nil), unsafe.Slice((*byte)(unsafe.Add(p, 10)), n)...)
		select {
		case out <- b:
		default:
		}
		p = unsafe.Add(p, 10+n)
		if runtime.GOARCH == "arm64" {
			p = unsafe.Add(p, -uintptr(p)&3)
		}
	}
}
