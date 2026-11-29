package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

func playbackIntent(text string) string {
	text = strings.Trim(strings.ToLower(strings.TrimSpace(text)), ".,!?")
	text = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(text, "алиса,"), "алиса "))
	switch text {
	case "стоп", "пауза", "на паузу", "останови музыку", "выключи музыку", "поставь на паузу":
		return "stop"
	case "дальше", "следующий трек", "следующая песня", "следующую песню":
		return "next"
	case "громче", "тише":
		return "volume"
	}
	return ""
}

type fullPlayer struct {
	state      func() musicTrack
	command    func(context.Context, string, func() bool) error
	art        *nativeArtwork
	interrupts *atomic.Uint64
}

// Remember when a track began even if the first catalogue request is still in flight.
type trackSelection struct {
	id       string
	observed time.Time
	checked  bool
}

func (s *trackSelection) ready(t musicTrack, index *trackIndex, now time.Time) bool {
	if t.state == "unknown" {
		return false
	}
	if t.state != "active" || t.id == "" {
		*s = trackSelection{}
		return false
	}
	if t.id != s.id {
		*s = trackSelection{id: t.id, observed: now}
	}
	if s.checked || index == nil {
		return false
	}
	s.checked = true
	_, found := (*index)[t.id]
	return found
}

func runFullMusic(ctx context.Context, art *nativeArtwork, interrupts *atomic.Uint64) {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var store indexStore
	done := make(chan struct{})
	go func() { defer close(done); store.refresh(ctx, client) }()
	defer func() { <-done }()
	p := fullPlayer{nativeTrack, quasarText, art, interrupts}
	// Enabling replacement in the middle of a song applies to the next selection.
	selection := trackSelection{id: p.state().id, checked: true}
	for waitFor(ctx, 250*time.Millisecond) {
		t := p.state()
		if !selection.ready(t, store.current.Load(), time.Now()) {
			continue
		}
		if err := p.replace(ctx, client, &store, t, selection.observed); err != nil && ctx.Err() == nil {
			log.Printf("FkCensorData: track %s: %v", t.id, err)
		}
	}
}
func (p fullPlayer) replace(ctx context.Context, c *http.Client, store *indexStore, t musicTrack, observed time.Time) error {
	// Preparation never interrupts the original. If the owner skipped or paused
	// during a download or decode, leave the new playback alone.
	generation := p.interrupts.Load()
	index, err := store.update(ctx, c)
	if err != nil {
		return nil
	}
	rec, ok := (*index)[t.id]
	if !ok || !p.state().playing(t.id) {
		return nil
	}
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	watch, stopWatch := context.WithCancel(lifetime)
	defer stopWatch()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		for waitFor(watch, 250*time.Millisecond) {
			current := p.state()
			if p.interrupts.Load() != generation || (current.state != "unknown" && !current.playing(t.id)) {
				cancel()
				return
			}
		}
	}()
	f, err := downloadRecording(lifetime, c, rec)
	if err != nil {
		if lifetime.Err() != nil {
			return nil
		}
		return fmt.Errorf("audio unavailable")
	}
	defer f.Close()
	limit := time.AfterFunc(3*time.Minute, cancel)
	defer limit.Stop()
	duration, err := recordingDuration(f)
	slow := errors.Is(err, errUnsupported)
	if err != nil && !slow {
		return err
	}
	d, err := openRecording(lifetime, f)
	if err != nil {
		return fmt.Errorf("cannot decode replacement: %w", err)
	}
	defer d.close()
	if slow {
		duration, err = d.duration()
		if err != nil {
			return err
		}
		d, err = openRecording(lifetime, f)
		if err != nil {
			return err
		}
		defer d.close()
	}
	if duration < time.Second || duration > 20*time.Minute {
		return fmt.Errorf("unsupported recording length")
	}
	if rec.durationMS > 0 {
		delta := duration - time.Duration(rec.durationMS)*time.Millisecond
		if delta < -5*time.Second || delta > 5*time.Second {
			return fmt.Errorf("catalog duration mismatch")
		}
	}
	stopWatch()
	<-watchDone
	limit.Stop()
	if lifetime.Err() != nil {
		return nil
	}
	if latest := p.state(); latest.id == t.id && latest.cover != "" {
		t.cover = latest.cover
	}
	valid := func() bool {
		latest := store.current.Load()
		return latest != nil && (*latest)[t.id] == rec && p.interrupts.Load() == generation
	}
	if !valid() || !p.state().playing(t.id) {
		return nil
	}
	requested := time.Now()
	beforePause := func() bool { requested = time.Now(); return valid() }
	return p.takeOver(ctx, t, beforePause, func(session context.Context) error {
		offset, source := handoffPosition(t.id, observed, requested)
		if offset >= duration {
			return fmt.Errorf("native position exceeds recording duration")
		}
		log.Printf("FkCensorData: track %s: handoff after %d ms, offset %d ms (%s), cover=%t", t.id, time.Since(observed).Milliseconds(), offset.Milliseconds(), source, t.cover != "")
		limited, end := context.WithTimeout(session, duration-offset+20*time.Second)
		defer end()
		stopDecode := context.AfterFunc(limited, cancel)
		defer stopDecode()
		n, err := d.play(limited, offset, duration)
		if err == nil {
			log.Printf("FkCensorData: track %s: replacement finished (%d output bytes)", t.id, n)
		}
		return err
	})
}

func (p fullPlayer) takeOver(ctx context.Context, t musicTrack, valid func() bool, play func(context.Context) error) error {
	generation := p.interrupts.Load()
	var submitted time.Time
	selected := func() bool {
		if !valid() || !p.state().playing(t.id) {
			return false
		}
		submitted = time.Now()
		return true
	}
	if err := p.command(ctx, "пауза", selected); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	// Some firmware clears the snapshot on pause. In that case require a fresh
	// media-player pause event for this exact track before accepting an empty ID.
	anonymousConfirmed := false
	isPaused := func(s musicTrack) bool {
		return s.quiet() && (s.id == t.id || (s.id == "" && anonymousConfirmed))
	}
	stable := 0
	for stable < 2 {
		if p.interrupts.Load() != generation {
			return nil
		}
		s := p.state()
		if s.quiet() && s.id == "" && !anonymousConfirmed && !submitted.IsZero() {
			_, anonymousConfirmed = loggedPausePosition(t.id, submitted)
		}
		switch {
		case isPaused(s):
			stable++
		case s.playing(t.id) || s.state == "unknown" || (s.quiet() && s.id == ""):
			stable = 0
		default:
			return nil
		}
		if stable >= 2 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("native pause not confirmed")
		}
		if !waitFor(ctx, 200*time.Millisecond) {
			return ctx.Err()
		}
	}
	quiet := func() bool { return ctx.Err() == nil && p.interrupts.Load() == generation && isPaused(p.state()) }
	if !quiet() {
		return nil
	}
	session, cancel := context.WithCancel(ctx)
	result := make(chan error, 1)
	p.art.replacement.Store(&t)
	go func() { result <- play(session) }()
	watch, stopWatch := context.WithCancel(session)
	watchDone := make(chan struct{})
	var lastShortNext time.Time
	started := time.Now()
	go func() {
		defer close(watchDone)
		lastShortNext = p.forwardShortNext(watch, ctx, started, quiet)
	}()
	defer func() {
		stopWatch()
		<-watchDone
	}()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	defer cancel()
	defer p.art.replacement.Store(nil)
	for {
		select {
		case <-ctx.Done():
			cancel()
			<-result
			return ctx.Err()
		case <-tick.C:
			if !quiet() {
				cancel()
				<-result
				return nil
			}
		case err := <-result:
			p.art.replacement.Store(nil)
			stopWatch()
			<-watchDone
			if !quiet() || time.Since(lastShortNext) < shortNextSettle {
				return nil
			}
			if err != nil {
				if resumeErr := p.command(ctx, "продолжи", quiet); resumeErr != nil {
					return fmt.Errorf("output failed; native resume: %w", resumeErr)
				}
				return fmt.Errorf("output failed; requested native resume")
			}
			return p.command(ctx, "дальше", quiet)
		}
	}
}
