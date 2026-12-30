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
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type cloudRequest struct {
	Action, Query, Profile string
	Seconds                int64
	Shuffle                bool
}
type cloudSong struct {
	cancel context.CancelFunc
	done   chan struct{}
	delta  atomic.Int64
	ready  atomic.Bool
	list   *cloudList // nil, когда играет одна песня
	skip   atomic.Pointer[context.CancelFunc]
}
type cloudPlayer struct {
	ctx      context.Context
	activity *activity
	client   *cloudClient
	mu       sync.Mutex
	song     *cloudSong
}

func (p *cloudPlayer) stop() {
	if p.song != nil {
		p.song.cancel()
		<-p.song.done
		p.song = nil
	}
}
func (p *cloudPlayer) request(r cloudRequest) string {
	p.mu.Lock()
	if p.song != nil {
		select {
		case <-p.song.done:
			p.song = nil
		default:
		}
	}
	if r.Action != "play" && r.Action != "likes" {
		defer p.mu.Unlock()
		if p.song == nil {
			return "SoundCloud сейчас не играет."
		}
		if r.Action == "phrase" {
			if isMusicStop(r.Query) {
				r.Action = "stop"
			} else if delta := relativeSeek(r.Query); delta != 0 {
				r.Action = "seek"
				r.Seconds = int64(delta / time.Second)
			}
		}
		switch r.Action {
		case "stop":
			p.stop()
			return "Остановил SoundCloud."
		case "seek":
			if !p.song.ready.Load() {
				return "Запись ещё загружается."
			}
			if r.Seconds == 0 || r.Seconds < -1200 || r.Seconds > 1200 {
				return "Укажи число секунд от 1 до 1200."
			}
			p.song.delta.Add(int64(time.Duration(r.Seconds) * time.Second))
			return "Перематываю."
		case "next", "shuffle":
			if p.song.list == nil {
				return "Сейчас играет одна песня, а не список."
			}
			if r.Action == "shuffle" {
				p.song.list.remix()
				return "Перемешал. Этот трек доиграет, дальше пойдут вразброс."
			}
			if !p.song.ready.Load() {
				return "Запись ещё загружается."
			}
			if skip := p.song.skip.Load(); skip != nil {
				(*skip)()
			}
			return "Следующий."
		default:
			return "Неизвестная команда SoundCloud."
		}
	}
	if r.Action == "likes" && !cloudProfile.MatchString(r.Profile) {
		p.mu.Unlock()
		return "Впиши свой профиль SoundCloud в настройках музыкального плагина."
	}
	if r.Action == "play" && (strings.TrimSpace(r.Query) == "" || len(r.Query) > 512) {
		p.mu.Unlock()
		return "Назови песню или исполнителя."
	}
	p.stop()
	ctx, cancel := context.WithCancel(p.ctx)
	song := &cloudSong{cancel: cancel, done: make(chan struct{})}
	if r.Action == "likes" {
		song.list = newCloudList(p.client, r.Profile, r.Shuffle)
	}
	p.song = song
	reply := make(chan string, 1)
	go func() {
		defer close(song.done)
		next, say := p.single(r.Query), func(t cloudTrack) string {
			return "Включаю " + t.artist() + " — " + t.Title + " из SoundCloud."
		}
		if song.list != nil {
			defer startList(ctx, song.list)()
			next, say = song.list.next, func(t cloudTrack) string {
				how := "Включаю твои треки"
				if r.Shuffle {
					how += " вперемешку"
				}
				return how + ". Первый: " + t.artist() + " — " + t.Title + "."
			}
		}
		defer cancel()
		err := p.play(ctx, song, next, say, reply)
		if err != nil && ctx.Err() == nil {
			log.Printf("full-music: SoundCloud: %v", err)
			select {
			case reply <- "Не получилось включить SoundCloud: " + err.Error():
			default:
			}
		}
	}()
	p.mu.Unlock()
	select {
	case result := <-reply:
		return result
	case <-ctx.Done():
		select {
		case result := <-reply:
			return result
		default:
			return "Запрос отменён."
		}
	case <-time.After(12 * time.Second):
		return "Ещё загружаю запись из SoundCloud."
	}
}

type nextItem func(context.Context) (cloudItem, error)

// single ищет одну песню, после неё очередь пуста.
func (p *cloudPlayer) single(q string) nextItem {
	done := false
	return func(ctx context.Context) (cloudItem, error) {
		if done {
			return cloudItem{}, io.EOF
		}
		done = true
		prep, finish := context.WithTimeout(ctx, 75*time.Second)
		defer finish()
		track, raw, hls, err := p.client.search(prep, q)
		if err != nil {
			return cloudItem{}, err
		}
		f, err := p.client.audio(prep, raw, hls)
		return cloudItem{track, f}, err
	}
}

func (p *cloudPlayer) play(ctx context.Context, song *cloudSong, next nextItem, say func(cloudTrack) string, reply chan<- string) error {
	original := nativeTrack()
	generation := p.activity.interrupted.Load()
	item, err := next(ctx)
	if err != nil {
		return err
	}
	defer func() { item.file.Close() }()
	dec, err := openRecording(ctx, item.file)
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
	// Наблюдатель живёт до конца списка: «стоп» между треками тоже останавливает всё.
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
	one, skip := context.WithCancel(ctx)
	defer func() { skip() }()
	song.skip.Store(&skip)
	song.ready.Store(true)
	reply <- say(item.track)
	for broken := 0; ; {
		log.Printf("full-music: SoundCloud: %s — %s", item.track.artist(), item.track.Title)
		began := time.Now()
		if dec != nil {
			_, err = dec.play(one, item.file, 0, time.Duration(item.track.Duration)*time.Millisecond, &song.delta, func(time.Duration) {})
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil && one.Err() == nil {
			err = errors.New("воспроизведение SoundCloud завершилось с ошибкой")
			if time.Since(began) > 5*time.Second {
				broken = 0
			} else if broken++; broken >= 3 {
				return err
			}
		} else {
			err, broken = nil, 0
		}
		item.file.Close()
		following, e := next(ctx)
		if e == io.EOF {
			return err
		}
		if e != nil {
			return e
		}
		if err != nil {
			log.Printf("full-music: %v", err)
		}
		skip()
		item = following
		var onward context.CancelFunc
		one, onward = context.WithCancel(ctx)
		skip = onward
		song.delta.Store(0)
		song.skip.Store(&onward)
		// Не открылась или пропущена на полуслове: dec пуст, цикл перейдёт к следующей.
		if dec, err = openRecording(one, item.file); err != nil {
			dec = nil
		}
	}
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
			c.SetDeadline(time.Now().Add(14 * time.Second))
			var r cloudRequest
			if json.NewDecoder(bufio.NewReader(io.LimitReader(c, 4096))).Decode(&r) == nil {
				json.NewEncoder(c).Encode(p.request(r))
			}
		}()
	}
}
