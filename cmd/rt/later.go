package main

import "fmt"

func cmdService(args []string) error { return fmt.Errorf("rt service arrives in Phase 6") }

func cmdHooks(args []string) error { return fmt.Errorf("rt hooks arrives in Phase 4.5") }

func runHook(args []string) {}
