package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRingYieldsToOtherWriter(t *testing.T) {
	base := t.TempDir()
	for _, c := range []string{"red", "green", "blue"} {
		d := filepath.Join(base, "mini2:"+c+":ring1")
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
		for name, v := range map[string]string{"max_brightness": "255", "brightness": "0"} {
			if err := os.WriteFile(filepath.Join(d, name), []byte(v), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	r := openRing(base)
	if len(r.channels) != 3 {
		t.Fatal("RGB ring missing")
	}
	r.draw([]string{"#123456"})
	if !r.owned {
		t.Fatal("ring not acquired")
	}
	if err := os.WriteFile(r.channels[1].path, []byte("17"), 0600); err != nil {
		t.Fatal(err)
	}
	r.draw([]string{"#eeeeee"})
	for i, want := range []int{0, 17, 0} {
		if got, err := readLED(r.channels[i].path); err != nil || got != want {
			t.Fatalf("channel %d: %d, %v", i, got, err)
		}
	}
	if r.owned {
		t.Fatal("ownership retained")
	}
}
