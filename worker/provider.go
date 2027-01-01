package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync/atomic"
	"time"
)

// Only public display metadata crosses the worker boundary. Never include
// media URLs, authorization fields or the raw search response.
type publicTrack struct {
	Art      string `json:"Art,omitempty"`
	ID       string
	Title    string
	Author   string
	Duration int64
}
type playerState struct {
	Active  bool         `json:"active"`
	Playing bool         `json:"playing"`
	Paused  bool         `json:"paused"`
	Cur     *publicTrack `json:"cur"`
	Pos     float64      `json:"pos"`
	Status  string       `json:"status"`
}
type providerReply struct {
	Value   any         `json:"value,omitempty"`
	State   playerState `json:"state"`
	Error   string      `json:"error,omitempty"`
	Message string      `json:"message,omitempty"`
}

func (s *cloudSong) state() playerState {
	if s == nil {
		return playerState{}
	}
	select {
	case <-s.done:
		return playerState{}
	default:
	}
	if !s.ready.Load() {
		return playerState{Active: true, Status: "Загрузка SoundCloud"}
	}
	s.display.RLock()
	defer s.display.RUnlock()
	track := s.track
	paused := s.paused.Load()
	label := "Играет "
	if paused {
		label = "Пауза — "
	}
	return playerState{Active: true, Playing: !paused, Paused: paused, Cur: &track, Pos: float64(s.position.Load()) / 1000, Status: label + s.track.Title}
}
func (s playerState) snapshot() map[string]any {
	var duration float64
	if s.Cur != nil {
		duration = float64(s.Cur.Duration) / 1000
	}
	return map[string]any{"source": "full-music", "source_name": "SoundCloud", "ready": true,
		"active": s.Active, "playing": s.Playing, "paused": s.Paused, "loading": s.Active && s.Cur == nil,
		"pos": s.Pos, "dur": duration, "track": s.Cur, "status": s.Status, "next": []string{}, "queue": 0,
		"can_next": false, "can_like": false, "repeat": false}
}
func (p *cloudPlayer) control(r cloudRequest) providerReply {
	s := p.song
	if s == nil {
		s = p.pending
	}
	state := s.state()
	fail := func(msg string) providerReply { return providerReply{State: state, Error: msg} }
	switch r.Action {
	case "state":
		return providerReply{State: state}
	case "snapshot":
		snap := state.snapshot()
		if ms := p.lastStart.Load(); ms > 0 {
			snap["last_start_ms"] = ms
		}
		if err := p.lastFailure.Load(); err != nil {
			snap["last_error"] = *err
		}
		if s != nil && s == p.song && s.queue != nil {
			s.queue.describe(snap)
		}
		return providerReply{State: state, Value: snap}
	case "account":
		return providerReply{State: state, Value: map[string]any{"ready": true, "source_name": "SoundCloud", "public": true}}
	case "volume":
		if r.Volume == nil || math.IsNaN(*r.Volume) || *r.Volume < 0 || *r.Volume > 1 {
			return fail("Некорректная громкость.")
		}
		p.gain.Store(int32(*r.Volume * 1000))
		return providerReply{State: state, Value: true}
	case "stop":
		if r.Shared && !state.Active {
			return fail("SoundCloud сейчас не играет.")
		}
		p.stop()
		return providerReply{Message: "Остановил SoundCloud.", Value: true}
	}
	if !state.Active {
		return fail("SoundCloud сейчас не играет.")
	}
	if r.Action == "next" || r.Action == "prev" || r.Action == "shuffle" || r.Action == "repeat" {
		if s.queue == nil {
			return fail("Сейчас играет одна песня.")
		}
		if s != p.song {
			return fail("Запись ещё загружается.")
		}
		msg, e := s.queue.command(r)
		if e != nil {
			return fail(e.Error())
		}
		return providerReply{Message: msg, State: state, Value: true}
	}
	if !s.ready.Load() {
		return fail("Запись ещё загружается.")
	}
	if r.Action == "phrase" {
		if isMusicStop(r.Query) {
			return p.control(cloudRequest{Action: "stop"})
		}
		if d := relativeSeek(r.Query); d != 0 {
			r.Action = "seek"
			r.Seconds = d.Seconds()
		}
	}
	var message string
	switch r.Action {
	case "pause":
		s.paused.Store(true)
		message = "Пауза."
	case "resume":
		s.paused.Store(false)
		message = "Продолжаю."
	case "seek":
		if math.IsNaN(r.Seconds) || math.Abs(r.Seconds) > 1200 || (r.Absolute && r.Seconds < 0) {
			return fail("Некорректная позиция.")
		}
		if r.Absolute {
			s.delta.Store(int64(time.Duration(r.Seconds*1000-float64(s.position.Load())) * time.Millisecond))
		} else if r.Seconds != 0 {
			s.delta.Add(int64(r.Seconds * float64(time.Second)))
		} else {
			return fail("Укажи время перемотки.")
		}
		message = "Перематываю."
	default:
		return fail("Неизвестная команда SoundCloud.")
	}
	return providerReply{Value: true, State: s.state(), Message: message}
}

// Each Read after the first means the previous buffer was accepted by
// aplay's stdin. Do not report playback merely on opening the decoder.
type cloudPCM struct {
	ctx     context.Context
	src     *seekPCM
	song    *cloudSong
	gain    *atomic.Int32
	started chan<- struct{}
	sent    int64
}

func (r *cloudPCM) Read(buf []byte) (int, error) {
	if r.ctx.Err() != nil {
		return 0, r.ctx.Err()
	}
	r.song.position.Store(byteTime(r.src.position).Milliseconds())
	if r.sent >= bytesPerSecond/3 && r.song.ready.CompareAndSwap(false, true) {
		r.song.first.Do(func() { close(r.started) })
	}
	for r.song.paused.Load() {
		if !waitFor(r.ctx, 40*time.Millisecond) {
			return 0, r.ctx.Err()
		}
	}
	n, err := r.src.Read(buf)
	if n%2 != 0 {
		if n == len(buf) {
			return 0, errors.New("unaligned audio buffer")
		}
		if _, e := io.ReadFull(r.src, buf[n:n+1]); e != nil {
			return 0, e
		}
		n++
	}
	gain := r.gain.Load()
	if gain != 1000 {
		for i := 0; i < n; i += 2 {
			v := int32(int16(binary.LittleEndian.Uint16(buf[i:])))
			binary.LittleEndian.PutUint16(buf[i:], uint16(v*gain/1000))
		}
	}
	r.sent += int64(n)
	return n, err
}
