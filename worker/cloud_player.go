package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type cloudRequest struct {
	Action, Query      string
	Seconds            float64
	Provider, Absolute bool
	Volume             *float64
}
type cloudSong struct {
	cancel   context.CancelFunc
	done     chan struct{}
	delta    atomic.Int64
	ready    atomic.Bool
	paused   atomic.Bool
	position atomic.Int64
	track    publicTrack
	started  chan struct{}
	failure  error
}
type cloudPlayer struct {
	ctx      context.Context
	activity *activity
	client   *cloudClient
	mu       sync.Mutex
	song     *cloudSong
	gain     atomic.Int32
}

func (p *cloudPlayer) stop() {
	if p.song != nil {
		p.song.cancel()
		<-p.song.done
		p.song = nil
	}
}
func (p *cloudPlayer) request(r cloudRequest) providerReply {
	p.mu.Lock()
	if p.song != nil {
		select {
		case <-p.song.done:
			p.song = nil
		default:
		}
	}
	if r.Action != "play" {
		defer p.mu.Unlock()
		return p.control(r)
	}
	if strings.TrimSpace(r.Query) == "" || len(r.Query) > 512 {
		defer p.mu.Unlock()
		return providerReply{Error: "Назови песню или исполнителя.", State: p.song.state()}
	}
	p.stop()
	ctx, cancel := context.WithCancel(p.ctx)
	song := &cloudSong{cancel: cancel, done: make(chan struct{}), started: make(chan struct{})}
	p.song = song
	go func() {
		defer close(song.done)
		defer cancel()
		song.failure = p.play(ctx, song, r.Query)
		if song.failure != nil && ctx.Err() == nil {
			log.Printf("full-music: SoundCloud: %v", song.failure)
		}
	}()
	p.mu.Unlock()
	wait := 12 * time.Second
	if r.Provider {
		wait = 50 * time.Second
	}
	select {
	case <-song.started:
		if !song.state().Playing {
			return providerReply{Error: "Воспроизведение прервано."}
		}
		log.Print("full-music: SoundCloud: аудиопоток передан плееру")
		return providerReply{Message: "Включаю " + song.track.Author + " — " + song.track.Title + " из SoundCloud.", Value: song.track, State: song.state()}
	case <-song.done:
		if song.failure != nil && !errors.Is(song.failure, context.Canceled) {
			return providerReply{Error: "Не получилось включить SoundCloud: " + song.failure.Error()}
		}
		return providerReply{Error: "Запрос отменён."}
	case <-time.After(wait):
		if !r.Provider {
			return providerReply{Message: "Ещё загружаю запись из SoundCloud.", State: song.state()}
		}
		cancel()
		return providerReply{Error: "SoundCloud не успел загрузить трек."}
	}
}
func (p *cloudPlayer) play(ctx context.Context, song *cloudSong, q string) error {
	original := nativeTrack()
	generation := p.activity.interrupted.Load()
	prep, finish := context.WithTimeout(ctx, 75*time.Second)
	defer finish()
	track, raw, hls, err := p.client.search(prep, q)
	if err != nil {
		return err
	}
	f, err := p.client.audio(prep, raw, hls)
	if err != nil {
		return err
	}
	defer f.Close()
	dec, err := openRecording(ctx, f)
	if err != nil {
		return errors.New("колонка не смогла декодировать запись")
	}
	defer dec.close()
	stillCurrent := func() bool {
		t := nativeTrack()
		return ctx.Err() == nil && p.activity.interrupted.Load() == generation && (t.quiet() || t.playing(original.id))
	}
	if !stillCurrent() {
		return errors.New("источник музыки сменился")
	}
	if t := nativeTrack(); t.state == "active" {
		if err = quasarText(ctx, "пауза", func() bool { return stillCurrent() && nativeTrack().playing(t.id) }); err != nil {
			return errors.New("штатный плеер занят")
		}
		deadline := time.Now().Add(2 * time.Second)
		for !nativeTrack().quiet() && time.Now().Before(deadline) && waitFor(ctx, 100*time.Millisecond) {
		}
		if !nativeTrack().quiet() {
			return errors.New("штатный плеер не подтвердил паузу")
		}
	}
	if !stillCurrent() {
		return errors.New("источник музыки сменился")
	}
	// End any active catalogue replacement and yield to subsequent native songs.
	generation = p.activity.interrupted.Add(1)
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		for waitFor(watch, 180*time.Millisecond) {
			if nativeTrack().state == "active" || p.activity.interrupted.Load() != generation {
				song.cancel()
				return
			}
		}
	}()
	finish()
	song.track = publicTrack{ID: strconv.FormatInt(track.ID, 10), Title: track.Title, Author: track.artist(), Duration: track.Duration}
	pcm := &cloudPCM{ctx: ctx, song: song, gain: &p.gain, started: song.started}
	_, err = dec.playStream(ctx, f, 0, time.Duration(track.Duration)*time.Millisecond, &song.delta, func(time.Duration) {}, pcm)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New("воспроизведение SoundCloud завершилось с ошибкой")
	}
	return nil
}

func runCloud(ctx context.Context, a *activity) {
	const path = "soundcloud.sock"
	// The process runs in this plugin's private data directory.
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		log.Print("full-music: сокет SoundCloud недоступен")
		return
	}
	defer l.Close()
	if err = os.Chmod(path, 0600); err != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	p := cloudPlayer{ctx: ctx, activity: a, client: newCloudClient()}
	p.gain.Store(1000)
	var handlers sync.WaitGroup
	defer func() { handlers.Wait(); p.mu.Lock(); p.stop(); p.mu.Unlock() }()
	for {
		c, e := l.Accept()
		if e != nil {
			return
		}
		handlers.Add(1)
		go func() {
			defer handlers.Done()
			defer c.Close()
			c.SetDeadline(time.Now().Add(54 * time.Second))
			var r cloudRequest
			if json.NewDecoder(bufio.NewReader(io.LimitReader(c, 4096))).Decode(&r) == nil {
				json.NewEncoder(c).Encode(p.request(r))
			}
		}()
	}
}
