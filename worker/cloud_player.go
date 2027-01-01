package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type cloudRequest struct {
	ArtistQueue, ExplicitCount bool
	Serial                     uint64
	TimeoutMs                  int64
	Action, Query, Profile     string
	Count                      int
	Shuffle, Shared            bool
	On                         *bool
	Seconds                    float64
	Provider, Absolute         bool
	Volume                     *float64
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
	paused   atomic.Bool
	position atomic.Int64
	track    publicTrack
	started  chan struct{}
	failure  error
}
type cloudPlayer struct {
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
	if r.Action != "play" && r.Action != "likes" && r.Action != "enqueue" {
		defer p.mu.Unlock()
		return p.control(r)
	}
	if r.Action == "likes" {
		if !cloudProfile.MatchString(r.Profile) {
			p.mu.Unlock()
			return providerReply{Error: "Впиши свой профиль SoundCloud в настройках или назови исполнителя."}
		}
	} else if strings.TrimSpace(r.Query) == "" || len(r.Query) > 512 {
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
	if r.Action == "likes" {
		lc := *c
		q.likes = newCloudList(&lc, r.Profile, r.Shuffle)
		loading, stopLoading := context.WithCancel(ctx)
		wait := startList(loading, q.likes)
		defer func() { stopLoading(); wait() }()
	} else {
		rows, e := c.candidates(ctx, r.Query)
		if e != nil {
			return e
		}
		q.pending, q.spare = requestTracks(rows, r)
		if len(q.pending) == 0 {
			return errors.New("подходящая полная запись не найдена")
		}
		if r.Shuffle {
			rand.Shuffle(len(q.pending), func(i, j int) { q.pending[i], q.pending[j] = q.pending[j], q.pending[i] })
		}
		p.mu.Lock()
		if p.pending == s {
			p.client.webID = c.webID
		}
		p.mu.Unlock()
	}
	active := false
	broken := 0
	for ctx.Err() == nil {
		prep, cancel := context.WithTimeout(ctx, 60*time.Second)
		item, e := q.load(prep, c)
		cancel()
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
		one, skip := context.WithCancel(ctx)
		dec, e := openRecording(one, item.file)
		if e != nil {
			skip()
			item.file.Close()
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
				item.file.Close()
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
		pcm := &cloudPCM{ctx: one, song: s, gain: &p.gain, started: s.started}
		_, e = dec.playStream(one, item.file, 0, time.Duration(item.track.Duration)*time.Millisecond, &s.delta, func(time.Duration) {}, pcm)
		item.file.Close()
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
