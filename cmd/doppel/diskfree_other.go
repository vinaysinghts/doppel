//go:build !linux && !darwin

package main

func diskFree(string) int64 { return -1 }
