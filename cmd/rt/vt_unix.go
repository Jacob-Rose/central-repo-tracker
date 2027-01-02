//go:build !windows

package main

func enableVT() (restore func()) { return func() {} }
