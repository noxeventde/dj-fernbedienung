package main

import (
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/ebitengine/purego"
)

// Serato hat keine Schnittstelle zum Laden eines bestimmten Lieds. Deshalb wird
// der Titel in das Suchfeld von Serato getippt. macOS verlangt dafür „Bedienungshilfen“.
const (
	seratoID = "com.serato.seratodj"
	keyF     = 3
	keyA     = 0
	keyEnter = 36
	flagCtrl = 0x40000
	flagCmd  = 0x100000
)

var quartz struct {
	once    sync.Once
	ok      bool
	trusted func() bool
	allowed func() bool
	request func() bool
	create  func(src uintptr, key uint16, down bool) uintptr
	flags   func(ev uintptr, f uint64)
	text    func(ev uintptr, n uint64, s *uint16)
	post    func(tap uint32, ev uintptr)
	release func(uintptr)
}

func loadQuartz() bool {
	q := &quartz
	q.once.Do(func() {
		defer func() { recover() }()
		as, err := purego.Dlopen("/System/Library/Frameworks/ApplicationServices.framework/ApplicationServices", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		purego.RegisterLibFunc(&q.trusted, as, "AXIsProcessTrusted")
		purego.RegisterLibFunc(&q.allowed, as, "CGPreflightPostEventAccess")
		purego.RegisterLibFunc(&q.request, as, "CGRequestPostEventAccess")
		purego.RegisterLibFunc(&q.create, as, "CGEventCreateKeyboardEvent")
		purego.RegisterLibFunc(&q.flags, as, "CGEventSetFlags")
		purego.RegisterLibFunc(&q.text, as, "CGEventKeyboardSetUnicodeString")
		purego.RegisterLibFunc(&q.post, as, "CGEventPost")
		purego.RegisterLibFunc(&q.release, cf, "CFRelease")
		q.ok = true
	})
	return q.ok
}

func access() bool { return loadQuartz() && (quartz.trusted() || quartz.allowed()) }

// Fragt einmal beim Start nach der Erlaubnis.
func askAccess() {
	if loadQuartz() && !access() {
		quartz.request()
	}
}

func press(key uint16, flags uint64, text []uint16) {
	for _, down := range []bool{true, false} {
		ev := quartz.create(0, key, down)
		if ev == 0 {
			return
		}
		quartz.flags(ev, flags)
		if len(text) > 0 {
			quartz.text(ev, uint64(len(text)), &text[0])
		}
		quartz.post(0, ev)
		quartz.release(ev)
		time.Sleep(4 * time.Millisecond)
	}
}

func seratoFront() bool {
	asn, err := exec.Command("/usr/bin/lsappinfo", "front").Output()
	if err != nil {
		return false
	}
	out, _ := exec.Command("/usr/bin/lsappinfo", "info", "-only", "bundleid", strings.TrimSpace(string(asn))).Output()
	return strings.Contains(strings.ToLower(string(out)), seratoID)
}

func seratoSearch(q string) error {
	if !access() {
		askAccess()
		return errAccess
	}
	if out, _ := exec.Command("/usr/bin/lsappinfo", "find", "bundleid="+seratoID).Output(); len(strings.TrimSpace(string(out))) == 0 {
		return errSerato
	}
	if !seratoFront() {
		exec.Command("/usr/bin/open", "-b", seratoID).Run()
		for i := 0; i < 25 && !seratoFront(); i++ {
			time.Sleep(80 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Nie in ein anderes Programm tippen.
	if !seratoFront() {
		return errFront
	}
	press(keyF, flagCtrl, nil)
	time.Sleep(150 * time.Millisecond)
	press(keyA, flagCmd, nil)
	time.Sleep(60 * time.Millisecond)
	for i, r := range []rune(q) {
		if i%12 == 11 && !seratoFront() {
			return errFront
		}
		press(0, 0, utf16.Encode([]rune{r}))
	}
	time.Sleep(700 * time.Millisecond)
	if !seratoFront() {
		return errFront
	}
	press(keyEnter, 0, nil)
	time.Sleep(300 * time.Millisecond)
	return nil
}
