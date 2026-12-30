//go:build !darwin

package main

import "log"

func seratoSearch(q string) error { log.Printf("Suche %q", q); return nil }
func askAccess()                  {}
func seratoReady() error          { return nil }
func seratoType(q string) error   { log.Printf("Tippen %q", q); return nil }
func seratoKey(k string) error    { log.Printf("Taste %s", k); return nil }
func windowOf(string) [4]float64  { return [4]float64{} }
func seratoClick(x, y float64, twice bool) error {
	log.Printf("Klick %v %v %v", x, y, twice)
	return nil
}
