//go:build windows
// +build windows

package main

// rootOnlyPath only matters where runCmd looks beyond PATH (macOS).
func rootOnlyPath(string) bool { return false }
