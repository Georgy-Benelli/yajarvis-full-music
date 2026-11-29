package main

import (
	"bytes"

	"encoding/binary"

	"testing"
	"time"
)

func TestFastMP3Duration(t *testing.T) {
	frame := make([]byte, 417)
	copy(frame, []byte{0xff, 0xfb, 0x90, 0})
	data := bytes.Repeat(frame, 120)
	copy(data[36:], "Info")
	binary.BigEndian.PutUint32(data[40:], 1)
	binary.BigEndian.PutUint32(data[44:], 119)
	tagged := append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, 1, 0}, data...)
	d, err := mp3Duration(tagged)
	if err != nil || d != 120*1152*time.Second/44100 {
		t.Fatalf("duration=%v err=%v", d, err)
	}
	for _, broken := range [][]byte{data[:len(data)-1], data[:len(data)-417*2], []byte("not an MP3")} {
		if _, err := mp3Duration(broken); err == nil {
			t.Fatal("accepted incomplete or invalid MP3")
		}
	}
}
func TestPausePosition(t *testing.T) {
	now := time.Date(2026, 11, 28, 18, 10, 10, 0, time.UTC)
	b := []byte("[p] [2026-11-28 18:10:08.924] [media] [info] [g.cpp:3] [audio stream=25319594 mark=example] pause (position 15849 updated 1.03s ago)\n")
	id, v := latestPause(b, now.Add(-2*time.Second), now)
	if id != "25319594" || v != 16879*time.Millisecond {
		t.Fatalf("%v %s", v, id)
	}
	newer := bytes.ReplaceAll(b, []byte("25319594"), []byte("43"))
	if id, _ := latestPause(append(b, newer...), now.Add(-time.Minute), now); id != "43" {
		t.Fatal("used a superseded pause event")
	}
	if id, _ := latestPause(b, now.Add(-time.Second), now); id != "" {
		t.Fatal("old pause reused")
	}
}
func TestDarkCoverRemainsVisible(t *testing.T) {
	colors := frame([3]float64{.087, .149, .167}, new(spectrum), false, 3)
	if colors[0] != "#3b6672" && colors[0] != "#3b6673" {
		t.Fatalf("unexpected dark cover colour: %s", colors[0])
	}
}

func TestMini2PauseAcknowledgement(t *testing.T) {
	now := time.Date(2026, 11, 29, 1, 1, 21, 0, time.UTC)
	const prefix = "[1955:4256] [2026-11-29 01:01:20.354] [media] [info] [gstreamer_audio_player2.cpp:346] [audio stream=48591728 mark=test] pause (position "
	for _, tc := range []struct {
		payload string
		want    time.Duration
	}{
		{"1009 updated 998ms ago)", 2007 * time.Millisecond},
		{"1009 updated 0.998s ago)", 2007 * time.Millisecond},
		{"1009 updated 4s ago)", -1},
		{"unknown)", -1},
	} {
		id, pos := latestPause([]byte(prefix+tc.payload), now.Add(-time.Second), now)
		if id != "48591728" || pos != tc.want {
			t.Fatalf("payload %q: stream=%q pos=%v", tc.payload, id, pos)
		}
	}
}
