package installtmpl

import (
	"strings"
	"testing"
)

func TestInitScriptHasShebangAndService(t *testing.T) {
	s := InitScript()
	if len(s) == 0 {
		t.Fatal("InitScript() is empty")
	}
	for _, want := range []string{"#!/bin/sh", "wg-monitor"} {
		if !contains(s, want) {
			t.Fatalf("init script missing %q", want)
		}
	}
	if s[len(s)-1] == '\n' {
		t.Fatal("InitScript() must have trailing newline trimmed")
	}
}

func TestInitScriptStopDefinedBeforeRcFunc(t *testing.T) {
	s := InitScript()
	stopIdx := strings.Index(s, "stop()")
	rcIdx := strings.Index(s, ". /opt/etc/init.d/rc.func")
	if stopIdx < 0 || rcIdx < 0 {
		t.Fatalf("missing stop() or rc.func")
	}
	if stopIdx > rcIdx {
		t.Fatalf("stop() defined after rc.func (%d > %d): rc.func runs action immediately and skips override", stopIdx, rcIdx)
	}
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
