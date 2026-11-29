package main

import (
	"bytes"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

func TestVoiceSeek(t *testing.T) {
	for phrase, seconds := range map[string]int{
		"Промотай на 20 секунд вперед": 20, "Промотай вперед на 30 секунд": 30,
		"Алиса, перемотай на 10 секунд": 10, "Отмотай назад на пять секунд": -5,
		"Промотай на две минуты вперёд, пожалуйста": 120, "Отмотай на минуту": -60,
		"Отмотай на 10 секунд": -10, "не перемотай на 10 секунд": 0,
		"промотай вперед на 10 секунд назад": 0, "включи песню промотай на 10 секунд": 0,
	} {
		if got := relativeSeek(phrase); got != time.Duration(seconds)*time.Second {
			t.Errorf("%q = %v", phrase, got)
		}
	}
}

func TestRelativeSeekPCM(t *testing.T) {
	// Each millisecond has its own sample value. Check the first actual bytes
	// fed to ALSA after each jump, including repeated requests and boundaries.
	block := int(bytesPerSecond / 1000)
	music := make([]byte, 100*block)
	for i := range music {
		music[i] = byte(i / block)
	}
	var delta atomic.Int64
	reopens, moves := 0, 0
	stream := seekPCM{source: bytes.NewReader(music), duration: 100 * time.Millisecond, pending: &delta,
		restart: func() (io.Reader, error) { reopens++; return bytes.NewReader(music), nil },
		moved:   func(time.Duration) { moves++ }}
	for _, part := range []struct {
		jump int
		want byte
	}{{0, 0}, {20, 21}, {-10, 12}, {-30, 0}, {5, 6}} {
		delta.Store(int64(time.Duration(part.jump) * time.Millisecond))
		b := make([]byte, block)
		if _, err := io.ReadFull(&stream, b); err != nil || !bytes.Equal(b, bytes.Repeat([]byte{part.want}, block)) {
			t.Fatalf("jump %d: sample %d error %v", part.jump, b[0], err)
		}
	}
	delta.Store(int64(30 * time.Second))
	if n, err := stream.Read(make([]byte, block)); n != 0 || err != io.EOF || stream.position != int64(len(music)) || reopens != 2 || moves != 5 {
		t.Fatalf("end n=%d err=%v position=%d opens=%d moves=%d", n, err, stream.position, reopens, moves)
	}
}
