package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Лайки открытого профиля SoundCloud: вход в аккаунт не нужен.
const cloudAPI = "https://api-v2.soundcloud.com"

// Два файла лежат в оперативной памяти колонки одновременно, поэтому длинные миксы пропускаем.
const cloudListTrackMax = 10 * 60 * 1000

var cloudProfile = regexp.MustCompile(`^[a-z0-9_-]{2,64}$`)

type cloudItem struct {
	stream *spool
	track  cloudTrack
	file   *os.File
}

// api дополняет адрес публичным client_id; устаревший меняет и пробует ещё раз.
func (c *cloudClient) api(ctx context.Context, raw string, v any) error {
	u, e := url.Parse(raw)
	if e != nil || !cloudURL(raw) || u.Hostname() != "api-v2.soundcloud.com" {
		return errors.New("неподдерживаемый адрес SoundCloud")
	}
	for try := 0; ; try++ {
		if e = c.session(ctx); e == nil {
			q := u.Query()
			q.Set("client_id", c.webID)
			u.RawQuery = q.Encode()
			var b []byte
			if b, e = c.get(ctx, u.String(), 2<<20); e == nil {
				if json.Unmarshal(b, v) != nil {
					return errors.New("некорректный ответ SoundCloud")
				}
				return nil
			}
			if !strings.HasSuffix(e.Error(), "HTTP 401") && !strings.HasSuffix(e.Error(), "HTTP 403") {
				return e
			}
			c.webID = ""
		}
		if try > 0 || ctx.Err() != nil {
			return e
		}
	}
}

// cloudList помнит только номера треков; сеть трогает лишь загрузчик run.
type cloudList struct {
	client  *cloudClient
	profile string
	shuffle bool

	rows  []cloudTrack
	ids   []int64
	seen  map[int64]bool
	pages int
	more  string

	mix   chan struct{}
	items chan cloudItem
	err   error // читать после закрытия items
}

func newCloudList(c *cloudClient, profile string, shuffle bool) *cloudList {
	return &cloudList{client: c, profile: profile, shuffle: shuffle, mix: make(chan struct{}, 1), items: make(chan cloudItem)}
}

// remix просит перемешать всё, что ещё не играло.
func (l *cloudList) remix() {
	select {
	case l.mix <- struct{}{}:
	default:
	}
}

func (l *cloudList) next(ctx context.Context) (cloudItem, error) {
	select {
	case item, ok := <-l.items:
		if ok {
			return item, nil
		}
		if l.err != nil {
			return cloudItem{}, l.err
		}
		return cloudItem{}, io.EOF
	case <-ctx.Done():
		return cloudItem{}, ctx.Err()
	}
}

func (l *cloudList) open(ctx context.Context) error {
	var user struct {
		ID   int64
		Kind string
	}
	address := url.Values{"url": {"https://soundcloud.com/" + l.profile}}
	if e := l.client.api(ctx, cloudAPI+"/resolve?"+address.Encode(), &user); e != nil {
		return e
	}
	if user.Kind != "user" || user.ID <= 0 {
		return errors.New("профиль не найден")
	}
	limit := 50 // первая страница поменьше: музыка начинается быстрее
	if l.shuffle {
		limit = 200
	}
	l.more = fmt.Sprintf("%s/users/%d/track_likes?limit=%d", cloudAPI, user.ID, limit)
	return l.page(ctx)
}

func (l *cloudList) page(ctx context.Context) error {
	if l.seen == nil {
		l.seen = make(map[int64]bool)
	}
	if l.pages >= 50 {
		l.more = ""
		return nil
	}
	l.pages++
	var data struct {
		Collection []struct{ Track *cloudTrack }
		Next       string `json:"next_href"`
	}
	if e := l.client.api(ctx, l.more, &data); e != nil {
		return e
	}
	for _, like := range data.Collection {
		if t := like.Track; t != nil && t.ID > 0 && !l.seen[t.ID] && t.playable() && t.Duration <= cloudListTrackMax && t.open() {
			l.seen[t.ID] = true
			l.ids = append(l.ids, t.ID)
			if l.rows != nil {
				l.rows = append(l.rows, *t)
			}
		}
	}
	l.more = ""
	if u, e := url.Parse(data.Next); e == nil && data.Next != "" && len(data.Collection) > 0 {
		q := u.Query()
		q.Set("limit", "200")
		u.RawQuery = q.Encode()
		l.more = u.String()
	}
	return nil
}

func (l *cloudList) stir() {
	rand.Shuffle(len(l.ids), func(a, b int) { l.ids[a], l.ids[b] = l.ids[b], l.ids[a] })
}

// all дочитывает лайки и перемешивает их; если страница не пришла, мешает то, что есть.
func (l *cloudList) all(ctx context.Context) {
	for pages := 0; l.more != "" && pages < 20; pages++ {
		if e := l.page(ctx); e != nil {
			log.Printf("full-music: SoundCloud: список лайков неполный: %v", e)
			break
		}
	}
	l.stir()
}

func (l *cloudList) take(ctx context.Context) (int64, error) {
	for len(l.ids) == 0 {
		if l.more == "" {
			return 0, io.EOF
		}
		if e := l.page(ctx); e != nil {
			return 0, e
		}
	}
	id := l.ids[0]
	l.ids = l.ids[1:]
	return id, nil
}

func (l *cloudList) fetch(parent context.Context, id int64) (cloudItem, error) {
	ctx, cancel := context.WithTimeout(parent, 75*time.Second)
	defer cancel()
	var track cloudTrack
	if e := l.client.api(ctx, fmt.Sprintf("%s/tracks/%d", cloudAPI, id), &track); e != nil {
		return cloudItem{}, e
	}
	if !track.playable() || track.ID != id || track.Duration > cloudListTrackMax {
		return cloudItem{}, errors.New("запись больше недоступна")
	}
	return l.client.download(ctx, track)
}

// run держит наготове один следующий трек, пока звучит текущий.
func (l *cloudList) run(ctx context.Context) {
	defer close(l.items)
	if l.err = l.open(ctx); l.err != nil {
		return
	}
	if l.shuffle {
		l.stir()
	}
	for sent, failed := 0, 0; ; {
		select {
		case <-l.mix:
			l.all(ctx)
		default:
		}
		id, e := l.take(ctx)
		if e == io.EOF {
			if sent == 0 {
				l.err = errors.New("в профиле нет открытых лайков")
			}
			return
		}
		var item cloudItem
		if e == nil {
			item, e = l.fetch(ctx, id)
		}
		if ctx.Err() != nil {
			if item.file != nil {
				item.file.Close()
			}
			return
		}
		if e != nil {
			log.Printf("full-music: SoundCloud: пропускаю трек из лайков: %v", e)
			if failed++; failed >= 5 {
				l.err = e
				return
			}
			continue
		}
		failed = 0
		if sent == 0 && l.shuffle {
			l.remix() // первый трек готов, остальные страницы дочитаем под музыку
		}
		// Первый трек отдаём, даже если уже попросили перемешать.
		mix := l.mix
		if sent == 0 {
			mix = nil
		}
		select {
		case l.items <- item:
			sent++
		case <-mix:
			item.file.Close()
			l.ids = append(l.ids, id)
			l.all(ctx)
		case <-ctx.Done():
			item.file.Close()
			return
		}
	}
}

// startList запускает загрузчик и ждёт его в wait, чтобы cloudClient не делили две песни.
func startList(ctx context.Context, l *cloudList) (wait func()) {
	var loader sync.WaitGroup
	loader.Add(1)
	go func() { defer loader.Done(); l.run(ctx) }()
	return loader.Wait
}
