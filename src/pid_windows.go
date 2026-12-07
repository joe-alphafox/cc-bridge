//go:build windows

package main

// pidAlive cannot cheaply check processes on Windows; leftovers are kept.
func pidAlive(pid int) bool { return true }
