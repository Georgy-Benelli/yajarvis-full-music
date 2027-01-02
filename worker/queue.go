package main

import (
	"context"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"yajarvis.local/full-music/worker/internal/musicmatch"
)

func unwantedVersion(query, title string) bool {
	q, t := " "+musicmatch.Query(query)+" ", " "+musicmatch.Query(title)+" "
	for _, group := range [][]string{
		{"cover", "каверы", "каверов", "covers"}, {"remix", "rmx", "ремиксы", "ремиксов", "remixes", "ремиксах", "bootleg", "rework"},
		{"mashup", "mash up", "мешап", "мэшап"}, {"slowed", "замедленная"}, {"speed up", "sped up", "speedup", "ускоренная"},
		{"live", "лайв"}, {"karaoke"}, {"instrumental", "минус"}, {"nightcore"}, {"bass boosted", "bassboosted"}, {"club edit", "dj edit", "extended mix"},
	} {
		has := func(text string) bool {
			return slices.ContainsFunc(group, func(w string) bool { return strings.Contains(text, " "+w+" ") })
		}
		if has(t) && !has(q) {
			return true
		}
	}
	return false
}
func trackKey(t cloudTrack) string {
	return musicmatch.Query(t.artist()) + "\n" + musicmatch.Query(t.Title)
}
func sameRecording(a, b cloudTrack) bool {
	return a.ID > 0 && a.ID == b.ID || a.Title != "" && b.Title != "" && trackKey(a) == trackKey(b)
}
func requestTracks(rows []cloudTrack, r cloudRequest) ([]cloudTrack, []cloudTrack) {
	if name := artistName(r.Query, rows); name != "" {
		tracks := artistTracks(name, rows)
		n := r.Count
		if r.ArtistQueue && !r.ExplicitCount && n <= 1 {
			n = 5
		}
		n = min(len(tracks), max(1, min(10, n)))
		return tracks[:n:n], tracks[n:]
	}
	if _, strict := catalogueQuery(r.Query); strict {
		return nil, nil
	}
	return pickTracks(rows, r.Count)
}

func pickTracks(rows []cloudTrack, n int) (chosen, spare []cloudTrack) {
	n = max(1, min(10, n))
	var picked []cloudTrack
	for _, t := range rows {
		if !t.playable() || !t.open() || slices.ContainsFunc(picked, func(x cloudTrack) bool { return sameRecording(x, t) }) {
			continue
		}
		picked = append(picked, t)
		if len(picked) >= n+2 {
			break
		}
	}
	k := min(len(picked), n)
	return picked[:k:k], picked[k:]
}
func metadata(t cloudTrack) publicTrack {
	art := ""
	if u, err := url.Parse(t.Artwork); err == nil && cloudURL(t.Artwork) && strings.HasSuffix(u.Hostname(), ".sndcdn.com") && u.RawQuery == "" && u.Fragment == "" && len(t.Artwork) <= 1024 {
		art = t.Artwork
	}
	return publicTrack{Art: art, ID: strconv.FormatInt(t.ID, 10), Title: t.Title, Author: t.artist(), Duration: float64(t.Duration) / 1000}
}

// Queue data never contains signed CDN links. Only the player goroutine fetches files.
type playlist struct {
	pages                   *cloudList
	store                   *libraryStore
	tag                     string
	radio, wave             bool
	seed, resume            int64
	pos                     *atomic.Int64
	mu                      sync.Mutex
	current                 cloudTrack
	pending, spare, history []cloudTrack
	likes                   *cloudList
	repeat                  bool
	artist                  string
	replacements            int
	skip                    context.CancelFunc
}

func (q *playlist) replaceBroken() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.spare) > 0 && q.replacements < 2 {
		q.replacements++
		q.pending = append(q.pending, q.spare[0])
		q.spare = q.spare[1:]
	}
	return len(q.pending) > 0 || q.likes != nil || q.pages != nil
}

func (q *playlist) load(ctx context.Context, c *cloudClient, lifetime ...context.Context) (cloudItem, error) {
	for attempt := 0; attempt < 12; attempt++ {
		if ctx.Err() != nil {
			return cloudItem{}, ctx.Err()
		}
		q.mu.Lock()
		if len(q.pending) == 0 {
			l, pages, radio := q.likes, q.pages, q.radio
			q.mu.Unlock()
			if pages != nil {
				err := pages.page(ctx)
				q.mu.Lock()
				if pages.shuffle {
					rand.Shuffle(len(pages.rows), func(i, j int) { pages.rows[i], pages.rows[j] = pages.rows[j], pages.rows[i] })
				}
				q.pending = append(q.pending, pages.rows...)
				pages.rows = []cloudTrack{}
				if pages.more == "" || err != nil {
					q.pages = nil
				}
				q.mu.Unlock()
				if err != nil {
					return cloudItem{}, err
				}
				continue
			}
			if radio {
				if err := q.refill(ctx, c); err != nil {
					return cloudItem{}, err
				}
				continue
			}
			if l != nil {
				return l.next(ctx)
			}
			return cloudItem{}, io.EOF
		}
		t := q.pending[0]
		q.pending = q.pending[1:]
		q.mu.Unlock()
		var item cloudItem
		var e error
		if !t.open() {
			t, e = c.byID(ctx, t.ID)
		}
		if e == nil {
			if len(lifetime) > 0 && canStream() {
				item, e = c.streamTrack(ctx, lifetime[0], t)
			} else {
				item, e = c.download(ctx, t)
			}
		}
		if e == nil {
			return item, nil
		}
		if ctx.Err() != nil {
			return cloudItem{}, ctx.Err()
		}
		log.Printf("full-music: SoundCloud: пропускаю запись: %v", e)
		if !q.replaceBroken() {
			return cloudItem{}, e
		}
	}
	return cloudItem{}, errors.New("нет доступных треков в очереди")
}
func (q *playlist) begin(t cloudTrack, skip context.CancelFunc) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.current = t
	q.seed = t.ID
	q.skip = skip
}
func (q *playlist) finish(natural bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.skip = nil
	if q.repeat && natural {
		q.pending = append([]cloudTrack{q.current}, q.pending...)
	} else if q.current.Title != "" {
		q.history = append(q.history, q.current)
		if len(q.history) > 10 {
			q.history = slices.Clone(q.history[len(q.history)-10:])
		}
	}
	q.current = cloudTrack{}
}

// The reserve never extends autoplay. Only a deliberate skip can
// continue past the last artist track, and only for that same artist.
// Caller holds q.mu.
func (q *playlist) artistNext() bool {
	return len(q.spare) > 0 && musicmatch.SameArtist(q.artist, q.current.artist()) && musicmatch.SameArtist(q.artist, q.spare[0].artist())
}
func (q *playlist) command(r cloudRequest) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch r.Action {
	case "radio", "related":
		q.radio = r.On == nil || *r.On
		if q.radio {
			return "После очереди включу похожие треки.", nil
		}
		q.wave = false
		return "Радио выключено.", nil
	case "queue_move", "unqueue", "queue_play":
		valid := func(i int, id string) bool {
			return i >= 0 && i < len(q.pending) && strconv.FormatInt(q.pending[i].ID, 10) == id
		}
		if !valid(r.Index, r.Expected) || r.Action == "queue_move" && !valid(r.To, r.Target) {
			return "", errors.New("очередь изменилась, обновите список")
		}
		if r.Action == "queue_play" && q.skip == nil {
			return "", errors.New("запись ещё загружается")
		}
		row := q.pending[r.Index]
		q.pending = slices.Delete(q.pending, r.Index, r.Index+1)
		switch r.Action {
		case "queue_move":
			q.pending = slices.Insert(q.pending, r.To, row)
		case "queue_play":
			q.pending = slices.Insert(q.pending, 0, row)
			q.skipFeedback()
			q.skip()
			q.skip = nil
		}
		return "Очередь обновлена.", nil
	case "repeat":
		q.repeat = r.On == nil || *r.On
		if q.repeat {
			return "Повтор трека включён.", nil
		}
		return "Повтор выключен.", nil
	case "shuffle":
		if r.On != nil && !*r.On {
			return "", errors.New("исходный порядок после перемешивания не сохранён")
		}
		if q.likes != nil {
			q.likes.remix()
		} else if len(q.pending) < 2 {
			return "", errors.New("для перемешивания нужно хотя бы два следующих трека")
		}
		if q.pages != nil {
			q.pages.shuffle = true
		}
		rand.Shuffle(len(q.pending), func(i, j int) { q.pending[i], q.pending[j] = q.pending[j], q.pending[i] })
		return "Перемешал оставшиеся треки.", nil
	case "next", "prev":
		if q.skip == nil {
			return "", errors.New("запись ещё загружается")
		}
		if r.Action == "prev" {
			i := len(q.history) - 1
			if i < 0 {
				return "", errors.New("нет предыдущего трека")
			}
			q.pending = append([]cloudTrack{q.history[i], q.current}, q.pending...)
			q.history = q.history[:i]
			q.current = cloudTrack{}
		} else if len(q.pending) == 0 && q.likes == nil && q.pages == nil && !q.radio {
			if !q.artistNext() {
				return "", errors.New("в очереди больше нет треков")
			}
			q.pending = append(q.pending, q.spare[0])
			q.spare = q.spare[1:]
		}
		if r.Action == "next" {
			q.skipFeedback()
		}
		q.skip()
		q.skip = nil
		return "Переключаю трек.", nil
	}
	return "", errors.New("неизвестная команда")
}
func (q *playlist) describe(m map[string]any) {
	q.mu.Lock()
	defer q.mu.Unlock()
	next := publicRows(q.pending[:min(100, len(q.pending))])
	m["next"] = next
	m["queue"] = len(q.pending)
	m["can_reorder"] = true
	m["can_radio"] = true
	m["radio"] = q.radio
	m["can_next"] = len(next) > 0 || q.likes != nil || q.pages != nil || q.radio || q.artistNext()
	m["can_prev"] = len(q.history) > 0
	m["repeat"] = q.repeat
}
func (p *cloudPlayer) enqueue(s *cloudSong, r cloudRequest, c *cloudClient) providerReply {
	if s == nil || s.queue == nil || !s.state().Active {
		return providerReply{Error: "Сначала включите SoundCloud."}
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	var rows []cloudTrack
	var err error
	if r.Mode != "" {
		rows, err = c.selection(ctx, r, p.store.view(r.Tag))
	} else {
		rows, err = c.candidates(ctx, r.Query)
	}
	if err != nil {
		return providerReply{Error: err.Error()}
	}
	q := s.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) >= maxQueue {
		return providerReply{Error: "Очередь заполнена."}
	}
	if ctx.Err() != nil {
		return providerReply{Error: "Запрос отменён."}
	}
	var added []cloudTrack
	for _, t := range rows {
		if len(q.pending)+len(added) >= maxQueue {
			return providerReply{Error: "Очередь заполнена."}
		}
		if sameRecording(q.current, t) || slices.ContainsFunc(q.pending, func(x cloudTrack) bool { return sameRecording(x, t) }) {
			continue
		}
		q.spare = slices.DeleteFunc(q.spare, func(x cloudTrack) bool { return sameRecording(x, t) })
		added = append(added, t)
		if r.Mode != "playlist" {
			break
		}
	}
	if len(added) == 0 {
		return providerReply{Error: "Не нашёл новой записи."}
	}
	q.pending = append(q.pending, added...)
	q.save(false)
	return providerReply{Value: metadata(added[0]), Message: "Добавил в очередь.", State: s.state()}
}
