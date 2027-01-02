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
	ArtistQueue, ExplicitCount      bool
	ID, Tag, Mode, Expected, Target string
	Index, To, Offset, Limit        int
	Radio                           bool
	Serial                          uint64
	TimeoutMs                       int64
	Action, Query, Profile          string
	Count                           int
	Shuffle, Shared                 bool
	On                              *bool
	Seconds                         float64
	Provider, Absolute              bool
	Volume                          *float64
}
type cloudSong struct {
	ctx     context.Context
	queue   *playlist
	display sync.RWMutex
	first   sync.Once

	cancel   context.CancelFunc
	done     chan struct{}
	delta    atomic.Int64
	ready    atomic.Bool
	sequence atomic.Uint64
	paused   atomic.Bool
	position atomic.Int64
	track    publicTrack
	started  chan struct{}
	failure  error
}
type cloudPlayer struct {
	store       *libraryStore
	lastStart   atomic.Int64
	lastFailure atomic.Pointer[string]
	serial      uint64
	pending     *cloudSong
	native      func() musicTrack // optional test source

	ctx      context.Context
	activity *activity
	client   *cloudClient
	mu       sync.Mutex
	song     *cloudSong
	gain     atomic.Int32
}

func soundCloudNative(noAlice bool, read func() musicTrack) musicTrack {
	if noAlice {
		return musicTrack{state: "empty"}
	}
	return read()
}
func (p *cloudPlayer) nativeState() musicTrack {
	if p.native != nil {
		return p.native()
	}
	_, err := os.Stat("/data/opt/jarvisd/no-alice")
	return soundCloudNative(err == nil, nativeTrack)
}

// The active session never acquires p.mu after promotion. An in-flight
// replacement is cancelled without waiting for it to acquire that same lock.
func (p *cloudPlayer) stop() {
	if p.pending != nil {
		p.pending.cancel()
		p.pending = nil
	}
	if p.song != nil {
		if p.song.queue != nil && p.song.ready.Load() {
			p.song.queue.checkpoint(false)
		}
		p.song.cancel()
		<-p.song.done
		p.song = nil
	}
}
func (p *cloudPlayer) request(r cloudRequest) providerReply {
	p.mu.Lock()
	if r.Serial > 0 {
		if r.Serial <= p.serial {
			p.mu.Unlock()
			return providerReply{Error: "Запрос отменён."}
		}
		p.serial = r.Serial
	}
	if p.song != nil {
		select {
		case <-p.song.done:
			p.song = nil
		default:
		}
	}
	if p.pending != nil {
		select {
		case <-p.pending.done:
			p.pending = nil
		default:
		}
	}
	if r.Action == "queue_play" && p.song != nil && p.song.queue != nil {
		s := p.song
		seq := s.sequence.Load()
		msg, e := s.queue.command(r)
		if e == nil {
			s.paused.Store(false)
		}
		p.mu.Unlock()
		if e != nil {
			return providerReply{State: s.state(), Error: e.Error()}
		}
		until := time.NewTimer(45 * time.Second)
		defer until.Stop()
		ticker := time.NewTicker(60 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if s.sequence.Load() != seq {
					state := s.state()
					if state.Playing && state.Cur != nil && state.Cur.ID == r.Expected {
						return providerReply{Value: *state.Cur, Message: msg, State: state}
					}
					return providerReply{State: state, Error: "Выбранный трек недоступен."}
				}
			case <-s.done:
				return providerReply{Error: "Переключение прервано."}
			case <-until.C:
				return providerReply{State: s.state(), Error: "Время переключения истекло."}
			}
		}
	}
	if r.Action == "search" || r.Action == "playlist_items" || r.Action == "library" {
		c := *p.client
		p.mu.Unlock()
		out := p.browse(&c, r)
		out.State = p.request(cloudRequest{Action: "state"}).State
		if c.webID != "" {
			p.mu.Lock()
			p.client.webID = c.webID
			p.mu.Unlock()
		}
		return out
	}
	if r.Action != "play" && r.Action != "likes" && r.Action != "enqueue" {
		defer p.mu.Unlock()
		return p.control(r)
	}
	if r.Action == "likes" {
		if !cloudProfile.MatchString(r.Profile) {
			p.mu.Unlock()
			return providerReply{Error: "Впиши свой профиль SoundCloud в настройках или назови исполнителя."}
		}
	} else if (r.Mode == "" && strings.TrimSpace(r.Query) == "") || len(r.Query) > 512 {
		defer p.mu.Unlock()
		return providerReply{Error: "Назови песню или исполнителя.", State: p.song.state()}
	}
	c := *p.client
	if r.Action == "enqueue" {
		s := p.song
		p.mu.Unlock()
		return p.enqueue(s, r, &c)
	}
	if p.pending != nil {
		p.pending.cancel()
	}
	ctx, cancel := context.WithCancel(p.ctx)
	song := &cloudSong{ctx: ctx, cancel: cancel, done: make(chan struct{}), started: make(chan struct{}), queue: &playlist{}}
	song.queue.tag = r.Tag
	song.queue.store = p.store
	song.queue.pos = &song.position
	song.queue.radio = r.Radio
	p.pending = song
	began := time.Now()
	generation := p.activity.interrupted.Load()
	p.mu.Unlock()
	go func() {
		defer close(song.done)
		defer cancel()
		song.failure = p.play(song, &c, r, generation)
		if ctx.Err() != nil {
			song.failure = ctx.Err()
		}
		if song.failure != nil && !errors.Is(song.failure, context.Canceled) {
			msg := song.failure.Error()
			p.lastFailure.Store(&msg)
			log.Printf("full-music: SoundCloud: %v", song.failure)
		}
	}()
	wait := 12 * time.Second
	if r.Provider {
		wait = 50 * time.Second
	}
	if r.TimeoutMs > 0 {
		wait = min(wait, time.Duration(min(r.TimeoutMs, 50000))*time.Millisecond)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-song.started:
		st := song.state()
		if !st.Playing || st.Cur == nil || ctx.Err() != nil {
			return providerReply{Error: "Воспроизведение прервано."}
		}
		elapsed := time.Since(began).Milliseconds()
		p.lastStart.Store(elapsed)
		p.lastFailure.Store(nil)
		log.Printf("full-music: SoundCloud: PCM принят за %d мс", elapsed)
		msg := "Включаю " + st.Cur.Author + " — " + st.Cur.Title + " из SoundCloud."
		song.queue.mu.Lock()
		count := 1 + len(song.queue.pending)
		song.queue.mu.Unlock()
		if count > 1 {
			msg += " Всего в очереди " + strconv.Itoa(count) + "."
		}
		return providerReply{Value: *st.Cur, Message: msg, State: st}
	case <-song.done:
		if song.failure != nil && !errors.Is(song.failure, context.Canceled) {
			return providerReply{Error: "Не получилось включить SoundCloud: " + song.failure.Error(), State: p.request(cloudRequest{Action: "state"}).State}
		}
		return providerReply{Error: "Запрос отменён."}
	case <-timer.C:
		cancel()
		return providerReply{Error: "SoundCloud не успел загрузить трек. Запрос отменён."}
	}
}
func (p *cloudPlayer) promote(s *cloudSong, generation uint64, original musicTrack) error {
	ctx := s.ctx
	current := func() bool {
		t := p.nativeState()
		return ctx.Err() == nil && p.activity.interrupted.Load() == generation && (t.quiet() || t.playing(original.id))
	}
	if !current() {
		return errors.New("источник музыки сменился")
	}
	if t := p.nativeState(); t.state == "active" {
		if err := quasarText(ctx, "пауза", func() bool { return current() && p.nativeState().playing(t.id) }); err != nil {
			return errors.New("штатный плеер занят")
		}
		deadline := time.Now().Add(2 * time.Second)
		for !p.nativeState().quiet() && time.Now().Before(deadline) && waitFor(ctx, 100*time.Millisecond) {
		}
		if !p.nativeState().quiet() {
			return errors.New("штатный плеер не подтвердил паузу")
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending != s || ctx.Err() != nil {
		return context.Canceled
	}
	if !current() || !p.activity.interrupted.CompareAndSwap(generation, generation+1) {
		return errors.New("источник музыки сменился")
	}
	p.pending = nil
	p.stop()
	p.song = s
	go func() {
		for waitFor(ctx, 180*time.Millisecond) {
			if p.nativeState().state == "active" || p.activity.interrupted.Load() != generation+1 {
				s.cancel()
				return
			}
		}
	}()
	return nil
}
func (p *cloudPlayer) play(s *cloudSong, c *cloudClient, r cloudRequest, generation uint64) error {
	ctx, q := s.ctx, s.queue
	original := p.nativeState()
	if err := p.prepare(ctx, c, q, r); err != nil {
		return err
	}
	p.mu.Lock()
	if p.pending == s {
		p.client.webID = c.webID
	}
	p.mu.Unlock()
	active := false
	broken := 0
	for ctx.Err() == nil {
		prep, cancel := context.WithTimeout(ctx, 60*time.Second)
		item, e := q.load(prep, c, ctx)
		cancel()
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
		one, skip := context.WithCancel(ctx)
		dec, e := item.open(one)
		if e != nil {
			skip()
			item.close()
			if broken >= 2 || !q.replaceBroken() {
				return errors.New("колонка не смогла декодировать запись")
			}
			broken++
			continue
		}
		if !active {
			if e = p.promote(s, generation, original); e != nil {
				skip()
				dec.close()
				item.close()
				return e
			}
			active = true
		}
		s.display.Lock()
		s.track = metadata(item.track)
		s.position.Store(0)
		s.delta.Store(0)
		s.display.Unlock()
		q.begin(item.track, skip)
		offset := time.Duration(q.resume) * time.Millisecond
		q.resume = 0
		if offset < 0 || offset >= time.Duration(item.track.Duration-1000)*time.Millisecond {
			offset = 0
		}
		pcm := &cloudPCM{source: &item, ctx: one, song: s, gain: &p.gain, started: s.started}
		_, e = dec.playStream(one, item.file, offset, time.Duration(item.track.Duration)*time.Millisecond, &s.delta, func(time.Duration) {}, pcm)
		dec.close()
		item.close()
		s.ready.Store(false)
		jumped := one.Err() != nil
		skip()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		q.finish(e == nil && !jumped)
		if e != nil && !jumped {
			broken++
			if broken >= 3 || s.position.Load() == 0 {
				return errors.New("ошибка аудиовыхода SoundCloud")
			}
		} else {
			broken = 0
		}
	}
	return ctx.Err()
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
	p := cloudPlayer{ctx: ctx, activity: a, client: newCloudClient(), store: openLibrary("library-v1.json")}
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
