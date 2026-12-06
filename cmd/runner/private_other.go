//go:build !linux

package main

// private is a no-op off Linux (local dev).
func private() error { return nil }
