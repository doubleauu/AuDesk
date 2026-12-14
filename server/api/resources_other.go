//go:build !linux

package api

type cpuTimes struct{}

func readResources(string, *cpuTimes) resources { return resources{} }
