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
	"time"

	"yajarvis.local/full-music/worker/internal/musicmatch"
)

func unwantedVersion(query, title string) bool {
	q, t := " "+musicmatch.Query(query)+" ", " "+musicmatch.Query(title)+" "
	for _, v := range []string{"cover", "remix", "live", "karaoke", "instrumental", "slowed", "nightcore", "sped up", "speedup"} {
		if strings.Contains(t, " "+v+" ") && !strings.Contains(q, " "+v+" ") {
			return true
		}
	}
	return false
}
func trackKey(t cloudTrack) string {
	return musicmatch.Query(t.artist()) + "\n" + musicmatch.Query(t.Title)
}
func sameRecording(a, b cloudTrack) bool {
	return a.ID > 0 && a.ID == b.ID || trackKey(a) == trackKey(b)
}
func requestTracks(rows []cloudTrack, r cloudRequest) ([]cloudTrack, []cloudTrack) {
	if r.ArtistQueue && !r.ExplicitCount && r.Count <= 1 {
		var matches []cloudTrack
		for _, row := range rows {
			if musicmatch.SameArtist(musicmatch.Query(r.Query), row.artist()) {
				matches = append(matches, row)
			}
		}
		if len(matches) > 0 {
			return pickTracks(matches, 5)
		}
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
	return publicTrack{Art: art, ID: strconv.FormatInt(t.ID, 10), Title: t.Title, Author: t.artist(), Duration: t.Duration}
}

// Queue data never contains signed CDN links. Only the player goroutine fetches files.
type playlist struct {
	mu                      sync.Mutex
	current                 cloudTrack
	pending, spare, history []cloudTrack
	likes                   *cloudList
	repeat                  bool
	skip                    context.CancelFunc
}

func (q *playlist) replaceBroken() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.spare) > 0 {
		q.pending = append(q.pending, q.spare[0])
		q.spare = q.spare[1:]
	}
	return len(q.pending) > 0 || q.likes != nil
}

func (q *playlist) load(ctx context.Context, c *cloudClient) (cloudItem, error) {
	for {
		if ctx.Err() != nil {
			return cloudItem{}, ctx.Err()
		}
		q.mu.Lock()
		if len(q.pending) == 0 {
			l := q.likes
			q.mu.Unlock()
			if l != nil {
				return l.next(ctx)
			}
			return cloudItem{}, io.EOF
		}
		t := q.pending[0]
		q.pending = q.pending[1:]
		q.mu.Unlock()
		item, e := c.download(ctx, t)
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
}
func (q *playlist) begin(t cloudTrack, skip context.CancelFunc) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.current = t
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
func (q *playlist) command(r cloudRequest) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch r.Action {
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
		} else if len(q.pending) == 0 && q.likes == nil {
			return "", errors.New("в очереди больше нет треков")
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
	var next []string
	for _, t := range q.pending[:min(10, len(q.pending))] {
		next = append(next, t.artist()+" — "+t.Title)
	}
	if len(next) > 0 {
		m["next"] = next
	}
	m["queue"] = len(q.pending)
	m["can_next"] = len(next) > 0 || q.likes != nil
	m["can_prev"] = len(q.history) > 0
	m["repeat"] = q.repeat
}
func (p *cloudPlayer) enqueue(s *cloudSong, r cloudRequest, c *cloudClient) providerReply {
	if s == nil || s.queue == nil || !s.state().Active {
		return providerReply{Error: "Сначала включите SoundCloud."}
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	rows, err := c.candidates(ctx, r.Query)
	if err != nil {
		return providerReply{Error: err.Error()}
	}
	q := s.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) >= 30 {
		return providerReply{Error: "Очередь заполнена."}
	}
	if ctx.Err() != nil {
		return providerReply{Error: "Запрос отменён."}
	}
	for _, t := range rows {
		if sameRecording(q.current, t) || slices.ContainsFunc(q.pending, func(x cloudTrack) bool { return sameRecording(x, t) }) {
			continue
		}
		q.spare = slices.DeleteFunc(q.spare, func(x cloudTrack) bool { return sameRecording(x, t) })
		q.pending = append(q.pending, t)
		return providerReply{Value: metadata(t), Message: "Добавил в очередь.", State: s.state()}
	}
	return providerReply{Error: "Не нашёл новой записи."}
}
