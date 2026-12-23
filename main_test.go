package main

import (
	"os"
	"testing"
)

func TestMainExitCode(t *testing.T) {
	args := os.Args
	defer func() { os.Args, exit = args, os.Exit }()
	for arg, want := range map[string]int{"-h": 0, "-nope": 2} {
		got := -1
		exit = func(code int) { got = code }
		os.Args = []string{"as16", arg}
		main()
		if got != want {
			t.Errorf("%s: exit code %d, want %d", arg, got, want)
		}
	}
}
