package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Use a paced pipe instead of the speaker to exercise decoder -> player.
// This helper is only ever started as a child of the opt-in integration test.
func TestCloudSink(t *testing.T) {
	if os.Getenv("FK_SC_SINK") != "1" {
		t.Skip("private PCM sink")
	}
	buf := make([]byte, bytesPerSecond/50)
	for {
		if _, err := io.ReadFull(os.Stdin, buf); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCloudProviderStation(t *testing.T) {
	if os.Getenv("FK_SC_PLAYER_CHECK") != "1" {
		t.Skip("opt-in Mini 2 integration")
	}
	if !nativeTrack().quiet() {
		t.Skip("native player busy")
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "aplay"), []byte("#!/bin/sh\nexec \"$FK_TEST_EXE\" -test.run '^TestCloudSink$'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FK_SC_SINK", "1")
	t.Setenv("FK_TEST_EXE", exe)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p := cloudPlayer{ctx: ctx, activity: &activity{}, client: newCloudClient()}
	p.gain.Store(1000)
	defer p.stop()
	r := p.request(cloudRequest{Action: "play", Query: "Tycho Awake", Provider: true})
	if r.Error != "" || !r.State.Playing || r.State.Cur == nil {
		t.Fatal(r.Error, r.State)
	}
	t.Log("playing", r.State.Cur.Title, r.State.Pos)
	time.Sleep(500 * time.Millisecond)
	if s := p.request(cloudRequest{Action: "pause"}).State; !s.Paused || s.Pos <= r.State.Pos {
		t.Fatal(s)
	}
	time.Sleep(400 * time.Millisecond)
	pos := p.request(cloudRequest{Action: "state"}).State.Pos
	time.Sleep(250 * time.Millisecond)
	if p.request(cloudRequest{Action: "resume"}).State.Pos != pos {
		t.Fatal("pause drift")
	}
	if r := p.request(cloudRequest{Action: "seek", Seconds: 2}); r.Error != "" {
		t.Fatal(r.Error)
	}
	time.Sleep(1200 * time.Millisecond)
	if s := p.request(cloudRequest{Action: "snapshot"}).State; !s.Playing || s.Pos < pos+2 {
		t.Fatal(s)
	} else {
		t.Log("resumed and sought", s.Pos)
	}
	if p.request(cloudRequest{Action: "stop"}).State.Active {
		t.Fatal("stop failed")
	}
}
