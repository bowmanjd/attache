//go:build !linux

package agent

func setChildOOMScoreAdj(pid int, score int) {}
