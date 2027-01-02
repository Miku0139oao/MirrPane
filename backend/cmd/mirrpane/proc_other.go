//go:build !windows

package main

import "os/exec"

func configureSidecarProcess(_ *exec.Cmd) {}

func explorerCommand(dir string) *exec.Cmd { return exec.Command("explorer.exe", dir) }
