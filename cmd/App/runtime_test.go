package main

import (
	"runtime/debug"
	"strings"
	"testing"
)

// The Go runtime sizes GOMAXPROCS from the container's CPU limit on its own, and
// keeps it current. Two build settings switch that off: a go directive below 1.25,
// and a godebug line. Either one shows up in DefaultGODEBUG.
func TestRuntimeFollowsTheContainerCPULimit(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("no build info: cannot tell which GODEBUG defaults this binary was built with")
	}
	for _, s := range info.Settings {
		if s.Key != "DefaultGODEBUG" {
			continue
		}
		for _, off := range []string{"containermaxprocs=0", "updatemaxprocs=0"} {
			if strings.Contains(s.Value, off) {
				t.Errorf("built with %s: GOMAXPROCS would ignore the container's CPU limit", off)
			}
		}
	}
}
