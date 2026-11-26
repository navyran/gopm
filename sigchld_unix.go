//go:build linux || darwin

package main

// exec.Cmd.Wait is the sole reaper of each managed direct child. Never call
// Wait4(-1): doing so steals statuses from exec.Cmd and unrelated commands.
