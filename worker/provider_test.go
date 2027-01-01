package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"
)

func TestProviderPlayback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &cloudSong{track: publicTrack{ID: "1", Title: "Song", Duration: 2000}, started: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	p := cloudPlayer{song: s, ctx: ctx}
	source := &seekPCM{source: bytes.NewReader(bytes.Repeat([]byte{0, 4}, int(bytesPerSecond))), pending: &s.delta, duration: 2 * time.Second, moved: func(time.Duration) {}}
	stream := &cloudPCM{ctx: ctx, src: source, song: s, gain: &p.gain, started: s.started}
	volume := 0.5
	p.request(cloudRequest{Action: "volume", Volume: &volume})
	buf := make([]byte, 32000)
	if s.state().Playing || !s.state().Active {
		t.Fatal("loading must not mean playing")
	}
	for i := 0; i < 3; i++ {
		if n, err := stream.Read(buf); err != nil || n != len(buf) {
			t.Fatal(n, err)
		}
		if binary.LittleEndian.Uint16(buf) != 512 {
			t.Fatal("volume")
		}
		if s.state().Playing != (i == 2) {
			t.Fatal("early or missing playback confirmation")
		}
	}
	if st := p.request(cloudRequest{Action: "pause"}).State; !st.Paused || st.Playing {
		t.Fatal(st)
	}
	if st := p.request(cloudRequest{Action: "resume"}).State; st.Paused || !st.Playing {
		t.Fatal(st)
	}
	if st := p.request(cloudRequest{Action: "snapshot"}).State; st.Cur.Title != "Song" || st.Pos <= 0 {
		t.Fatal(st)
	}
	p.request(cloudRequest{Action: "seek", Absolute: true, Seconds: 1})
	if s.delta.Load() <= 0 {
		t.Fatal("seek")
	}
	p.request(cloudRequest{Action: "pause"})
	go func() { defer close(s.done); stream.Read(buf) }()
	if st := p.request(cloudRequest{Action: "stop"}).State; st.Active {
		t.Fatal(st)
	}
}
func TestProviderNoFalsePlay(t *testing.T) {
	p := cloudPlayer{}
	for _, op := range []string{"pause", "resume", "seek", "play"} {
		r := p.request(cloudRequest{Action: op})
		if r.Error == "" || r.State.Active || r.State.Playing {
			t.Fatal(op, r)
		}
	}
}
