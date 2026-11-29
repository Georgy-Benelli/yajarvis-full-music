package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type led struct {
	path      string
	max, last int
}
type ring struct {
	channels []led
	owned    bool
	retry    time.Time
}

func readLED(path string) (int, error) {
	b, e := os.ReadFile(path)
	if e != nil {
		return 0, e
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

func openRing(base string) (r ring) {
	for i := 1; i <= 32; i++ {
		var group []led
		for _, color := range []string{"red", "green", "blue"} {
			dir := filepath.Join(base, fmt.Sprintf("mini2:%s:ring%d", color, i))
			m, err := readLED(filepath.Join(dir, "max_brightness"))
			if err != nil || m <= 0 {
				return r
			}
			group = append(group, led{filepath.Join(dir, "brightness"), m, 0})
		}
		r.channels = append(r.channels, group...)
	}
	return r
}

// Never claim an already lit ring. If Alice or YaJarvis writes a channel,
// stop competing. Clear only individual values this worker still owns.
func (r *ring) release() {
	if !r.owned {
		return
	}
	for i := range r.channels {
		ch := &r.channels[i]
		if v, e := readLED(ch.path); e == nil && v == ch.last && v != 0 {
			_ = os.WriteFile(ch.path, []byte("0"), 0)
		}
		ch.last = 0
	}
	r.owned = false
}
func (r *ring) draw(colors []string) {
	if time.Now().Before(r.retry) {
		return
	}
	for i := range r.channels {
		ch := &r.channels[i]
		v, e := readLED(ch.path)
		if e != nil || v != ch.last {
			r.release()
			r.retry = time.Now().Add(600 * time.Millisecond)
			return
		}
	}
	r.owned = true
	for i := range r.channels {
		ch := &r.channels[i]
		offset := 1 + 2*(i%3)
		v, _ := strconv.ParseInt(colors[i/3][offset:offset+2], 16, 16)
		target := int(v) * ch.max / 255
		if target != ch.last {
			if os.WriteFile(ch.path, []byte(strconv.Itoa(target)), 0) != nil {
				r.release()
				return
			}
			ch.last = target
		}
	}
}

func runLights(ctx context.Context, art *nativeArtwork, a *activity) {
	r := openRing("/sys/class/leds")
	if len(r.channels) == 0 {
		return
	}
	defer r.release()
	done := make(chan struct{})
	go func() { defer close(done); art.watch(ctx) }()
	defer func() { <-done; art.color.Store(nil) }()
	var mix playbackMix
	if conf, e := os.ReadFile("/etc/asound.conf"); e == nil {
		mix, _ = parsePlaybackMix(string(conf))
	}
	var spectrum spectrum
	var envelope float64
	for waitFor(ctx, 100*time.Millisecond) {
		color := art.color.Load()
		if color == nil || time.Now().UnixNano() < a.yieldUntil.Load() ||
			(art.replacement.Load() == nil && (nativeTrack().state != "active" || mix.pcm == "" || !mix.stockPlayerRunning())) {
			r.release()
			continue
		}
		animated := mix.pcm != "" && mix.sample(&spectrum, &envelope)
		r.draw(frame(*color, &spectrum, animated, len(r.channels)/3))
	}
}
