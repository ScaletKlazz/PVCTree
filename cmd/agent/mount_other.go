//go:build !linux

package main

func mountReadOnly(string) bool { return false }
