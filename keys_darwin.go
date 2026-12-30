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
	mouse   func(src uintptr, typ uint32, x, y float64, button uint32) uintptr // CGPoint = zwei float64
	setInt  func(ev uintptr, field uint32, v int64)
	windows func(opt, rel uint32) uintptr
	rect    func(dict uintptr, r *[4]float64) bool
	count   func(arr uintptr) int64
	item    func(arr uintptr, i int64) uintptr
	value   func(dict, key uintptr) uintptr
	str     func(alloc uintptr, s string, enc uint32) uintptr
	cstr    func(s uintptr, buf *byte, n int64, enc uint32) bool
	num     func(n uintptr, typ int64, out *int64) bool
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
		purego.RegisterLibFunc(&q.mouse, as, "CGEventCreateMouseEvent")
		purego.RegisterLibFunc(&q.setInt, as, "CGEventSetIntegerValueField")
		purego.RegisterLibFunc(&q.windows, as, "CGWindowListCopyWindowInfo")
		purego.RegisterLibFunc(&q.rect, as, "CGRectMakeWithDictionaryRepresentation")
		purego.RegisterLibFunc(&q.count, cf, "CFArrayGetCount")
		purego.RegisterLibFunc(&q.item, cf, "CFArrayGetValueAtIndex")
		purego.RegisterLibFunc(&q.value, cf, "CFDictionaryGetValue")
		purego.RegisterLibFunc(&q.str, cf, "CFStringCreateWithCString")
		purego.RegisterLibFunc(&q.cstr, cf, "CFStringGetCString")
		purego.RegisterLibFunc(&q.num, cf, "CFNumberGetValue")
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

// Serato ist offen und steht vorne; nie in ein anderes Programm tippen oder klicken.
func seratoReady() error {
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
	if !seratoFront() {
		return errFront
	}
	return nil
}

func seratoSearch(q string) error {
	if err := seratoReady(); err != nil {
		return err
	}
	press(keyF, flagCtrl, nil)
	time.Sleep(150 * time.Millisecond)
	press(keyA, flagCmd, nil)
	time.Sleep(60 * time.Millisecond)
	if err := seratoType(q); err != nil {
		return err
	}
	time.Sleep(700 * time.Millisecond)
	if !seratoFront() {
		return errFront
	}
	press(keyEnter, 0, nil)
	time.Sleep(300 * time.Millisecond)
	return nil
}

func seratoType(q string) error {
	for i, r := range []rune(q) {
		if i%12 == 11 && !seratoFront() {
			return errFront
		}
		press(0, 0, utf16.Encode([]rune{r}))
	}
	return nil
}

// Mehr Tasten sind absichtlich nicht möglich.
var seratoKeys = map[string]struct {
	code  uint16
	flags uint64
}{"suche": {keyF, flagCtrl}, "alles": {keyA, flagCmd}, "enter": {keyEnter, 0}, "weg": {51, 0}, "esc": {53, 0}, "tab": {48, 0},
	"hoch": {126, 0}, "runter": {125, 0}, "links": {123, 0}, "rechts": {124, 0}}

func seratoKey(name string) error {
	k, ok := seratoKeys[name]
	if !ok {
		return nil
	}
	if !seratoFront() {
		return errFront
	}
	press(k.code, k.flags, nil)
	return nil
}

// Größtes normales Fenster eines Programms: x, y, Breite, Höhe.
func windowOf(owner string) (best [4]float64) {
	if !loadQuartz() {
		return
	}
	q := &quartz
	key := func(s string) uintptr { return q.str(0, s, 0x08000100) }
	kn, kb, kl := key("kCGWindowOwnerName"), key("kCGWindowBounds"), key("kCGWindowLayer")
	defer func() { q.release(kn); q.release(kb); q.release(kl) }()
	list := q.windows(1|16, 0) // sichtbare Fenster, ohne Schreibtisch
	if list == 0 {
		return
	}
	defer q.release(list)
	for i := range q.count(list) {
		d := q.item(list, i)
		var layer int64
		if n := q.value(d, kl); n == 0 || !q.num(n, 4, &layer) || layer != 0 {
			continue
		}
		var buf [256]byte
		if n := q.value(d, kn); n == 0 || !q.cstr(n, &buf[0], 256, 0x08000100) {
			continue
		}
		name, _, _ := strings.Cut(string(buf[:]), "\x00")
		var r [4]float64
		if b := q.value(d, kb); name == owner && b != 0 && q.rect(b, &r) && r[2]*r[3] > best[2]*best[3] {
			best = r
		}
	}
	return
}

func seratoClick(x, y float64, twice bool) error {
	if !seratoFront() {
		return errFront
	}
	r := windowOf("Serato DJ Pro")
	if r[2] == 0 {
		return errFront
	}
	if x < 0 {
		x += r[2]
	}
	if y < 0 {
		y += r[3]
	}
	if x < 0 || y < 0 || x >= r[2] || y >= r[3] {
		return errFront
	}
	x, y = x+r[0], y+r[1]
	post := func(typ uint32, clicks int64) {
		ev := quartz.mouse(0, typ, x, y, 0)
		if ev == 0 {
			return
		}
		if clicks > 0 {
			quartz.setInt(ev, 1, clicks) // kCGMouseEventClickState
		}
		quartz.post(0, ev)
		quartz.release(ev)
		time.Sleep(40 * time.Millisecond)
	}
	post(5, 0) // bewegen
	post(1, 1)
	post(2, 1)
	if twice {
		post(1, 2)
		post(2, 2)
	}
	return nil
}
