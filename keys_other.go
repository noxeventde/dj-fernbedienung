//go:build !darwin

package main

import "log"

func seratoSearch(q string) error { log.Printf("Suche %q", q); return nil }
func askAccess()                  {}
