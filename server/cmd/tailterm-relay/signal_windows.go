//go:build windows

package main

import "os"

func registerReloadSignal(chan<- os.Signal) {}

func isReloadSignal(os.Signal) bool { return false }
