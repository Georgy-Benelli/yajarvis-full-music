package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Persist public display data only. Media tokens are obtained at playback.
type played struct {
	Track   publicTrack
	At      int64
	Skipped bool
}
type personal struct {
	Recent           []played
	Saved, Favorites []publicTrack
	Position         int64
	Radio, Wave      bool
	Updated          int64
}
type libraryStore struct {
	mu      sync.Mutex
	path    string
	entries map[string]personal
}

func openLibrary(path string) *libraryStore {
	s := &libraryStore{path: path}
	if info, e := os.Stat(path); e == nil && info.Size() <= 2<<20 {
		if b, e := os.ReadFile(path); e == nil && json.Unmarshal(b, &s.entries) != nil {
			s.entries = nil
		}
	}
	if s.entries == nil {
		s.entries = map[string]personal{}
	}
	return s
}
func libraryKey(tag string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(tag)))[:24] }
func (s *libraryStore) view(tag string) personal {
	if s == nil {
		return personal{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.entries[libraryKey(tag)]
	a.Saved = slices.Clone(a.Saved)
	a.Recent = slices.Clone(a.Recent)
	a.Favorites = slices.Clone(a.Favorites)
	return a
}
func (s *libraryStore) update(tag string, edit func(*personal)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := libraryKey(tag)
	a := s.entries[key]
	edit(&a)
	a.Updated = time.Now().UnixMilli()
	s.entries[key] = a
	if s.path == "" {
		return
	}
	var b []byte
	for {
		b, _ = json.Marshal(s.entries)
		if len(s.entries) <= 8 && len(b) <= 1<<20 {
			break
		}
		oldest := ""
		for k, v := range s.entries {
			if k != key && (oldest == "" || v.Updated < s.entries[oldest].Updated) {
				oldest = k
			}
		}
		if oldest == "" {
			log.Print("full-music: превышен размер истории")
			return
		}
		delete(s.entries, oldest)
	}
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, b, 0600) != nil || os.Rename(tmp, s.path) != nil {
		log.Print("full-music: не удалось сохранить очередь")
		os.Remove(tmp)
	}
}
func (a *personal) mark(t publicTrack, skip bool) {
	now := time.Now().Unix()
	a.Recent = slices.DeleteFunc(a.Recent, func(v played) bool { return v.Track.ID == t.ID || now-v.At >= 86400 })
	a.Recent = append([]played{{t, now, skip}}, a.Recent[:min(len(a.Recent), 255)]...)
}
func (a personal) history() []publicTrack {
	var out []publicTrack
	for _, v := range a.Recent {
		if time.Now().Unix()-v.At < 86400 {
			out = append(out, v.Track)
		}
	}
	return out
}
func trackRefs(items []publicTrack) []cloudTrack {
	var rows []cloudTrack
	for _, v := range items {
		id, e := strconv.ParseInt(v.ID, 10, 64)
		if e != nil || id < 1 {
			continue
		}
		t := cloudTrack{ID: id, Title: v.Title, Artwork: v.Art, Duration: int64(v.Duration * 1000)}
		t.User.Username = v.Author
		rows = append(rows, t)
	}
	return rows
}
func publicRows(items []cloudTrack) []publicTrack {
	out := make([]publicTrack, 0, len(items))
	for _, t := range items {
		v := metadata(t)
		if v.Title == "" {
			v.Title = "SoundCloud · " + v.ID
		}
		out = append(out, v)
	}
	return out
}

// Caller holds q.mu. Only the active player writes a checkpoint.
func (q *playlist) save(first bool) {
	if q.store == nil || q.current.ID <= 0 {
		return
	}
	cur := metadata(q.current)
	rows := append([]publicTrack{cur}, publicRows(q.pending)...)
	q.store.update(q.tag, func(a *personal) {
		if first {
			a.mark(cur, false)
		}
		a.Saved = rows
		a.Radio = q.radio
		a.Wave = q.wave
		a.Position = q.pos.Load()
	})
}
func (q *playlist) checkpoint(first bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.save(first)
}
func (q *playlist) skipFeedback() {
	if q.current.ID != 0 && q.pos != nil && q.pos.Load() < 30000 {
		q.store.update(q.tag, func(a *personal) { a.mark(metadata(q.current), true) })
	}
}
func (c *cloudClient) recommendations(ctx context.Context, seeds []int64, a personal, exclude []cloudTrack) ([]cloudTrack, error) {
	ids := map[int64]bool{}
	seen := map[string]bool{}
	for _, t := range append(trackRefs(a.history()), exclude...) {
		ids[t.ID] = true
		seen[trackKey(t)] = true
	}
	disliked := map[string]bool{}
	for _, v := range a.Recent {
		if v.Skipped && time.Now().Unix()-v.At < 86400 {
			disliked[v.Track.Author] = true
		}
	}
	var out []cloudTrack
	var last error
	for _, seed := range seeds[:min(4, len(seeds))] {
		if seed <= 0 {
			continue
		}
		var data struct{ Collection []cloudTrack }
		if err := c.api(ctx, fmt.Sprintf("%s/tracks/%d/related?limit=40", cloudAPI, seed), &data); err != nil {
			last = err
			continue
		}
		ids[seed] = true
		var extra []cloudTrack
		for _, t := range data.Collection {
			if t.ID <= 0 || ids[t.ID] || seen[trackKey(t)] || !t.playable() || !t.open() || unwantedTrack("", t) {
				continue
			}
			ids[t.ID] = true
			seen[trackKey(t)] = true
			if disliked[t.artist()] {
				extra = append(extra, t)
			} else {
				out = append(out, t)
			}
		}
		if len(out) == 0 {
			out = extra
		}
		if len(out) > 0 {
			return out[:min(6, len(out))], nil
		}
	}
	if last != nil {
		return nil, last
	}
	return nil, errors.New("нет новых похожих треков за последние сутки")
}
func waveSeeds(a personal, likes []cloudTrack) []int64 {
	var seeds []int64
	for _, t := range append(trackRefs(a.Favorites), likes...) {
		seeds = append(seeds, t.ID)
	}
	for _, v := range a.Recent {
		if !v.Skipped && time.Now().Unix()-v.At < 86400 {
			if id, e := strconv.ParseInt(v.Track.ID, 10, 64); e == nil {
				seeds = append(seeds, id)
			}
		}
	}
	rand.Shuffle(len(seeds), func(i, j int) { seeds[i], seeds[j] = seeds[j], seeds[i] })
	return seeds
}
func (q *playlist) refill(ctx context.Context, c *cloudClient) error {
	q.mu.Lock()
	seed, wave, tag := q.seed, q.wave, q.tag
	prev := slices.Clone(q.history)
	q.mu.Unlock()
	a := q.store.view(tag)
	ids := []int64{seed}
	if wave {
		ids = append(waveSeeds(a, nil), seed)
	} else {
		ids = append(ids, waveSeeds(a, nil)...)
	}
	rows, err := c.recommendations(ctx, ids, a, prev)
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.radio || len(q.pending) > 0 {
		return nil
	}
	if err != nil {
		return err
	}
	q.pending = rows
	return nil
}
