package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"no arguments":    {},
		"unknown command": {"serve"},
		"no address":      {"record", "--out", "x"},
		"no folder":       {"record", "--url", "rtsp://h/s"},
		"stray argument":  {"record", "--url", "rtsp://h/s", "--out", "x", "extra"},
		"unknown flag":    {"record", "--nope"},
	}
	for name, args := range cases {
		var stderr bytes.Buffer
		if code := run(context.Background(), args, &stderr); code != 2 {
			t.Errorf("%s: exit code %d, want 2", name, code)
		}
		if !strings.Contains(stderr.String(), "usage: wardreel record") {
			t.Errorf("%s: usage not printed", name)
		}
	}
}

func TestBadCameraNameFails(t *testing.T) {
	var stderr bytes.Buffer
	code := run(context.Background(), []string{"record", "--url", "rtsp://h/s", "--out", t.TempDir(), "--camera", "../x"}, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "camera name") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}
