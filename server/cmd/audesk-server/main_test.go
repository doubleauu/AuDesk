package main

import (
	"runtime/debug"
	"testing"
)

func TestResolveRevision(t *testing.T) {
	info := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "source-revision"}}}
	if got := resolveRevision("image-revision", info); got != "image-revision" {
		t.Errorf("linked revision = %q", got)
	}
	if got := resolveRevision("", info); got != "source-revision" {
		t.Errorf("VCS revision = %q", got)
	}
	if got := resolveRevision("", nil); got != "dev" {
		t.Errorf("default revision = %q", got)
	}
}
