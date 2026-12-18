//go:build !unix

package main

func processGroup() int   { return 0 }
func stdinTarget() string { return "" }
