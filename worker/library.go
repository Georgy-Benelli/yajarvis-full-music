package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxQueue = 500

type cloudSet struct {
	ID                   int64
	Kind, Title, Sharing string
	Art                  string `json:"artwork_url"`
	User                 struct{ Username string }
	Tracks               []cloudTrack
	Count                int `json:"track_count"`
}

func (s cloudSet) public() bool {
	return s.ID > 0 && s.Sharing != "private" && (s.Kind == "playlist" || s.Kind == "")
}
func (s cloudSet) card() map[string]any {
	return map[string]any{"ID": fmt.Sprint(s.ID), "Title": s.Title, "Author": s.User.Username, "Art": metadata(cloudTrack{Artwork: s.Art}).Art, "Count": s.Count, "kind": "playlist"}
}
func number(id string) (int64, error) {
	n, e := strconv.ParseInt(id, 10, 64)
	if e != nil || n <= 0 || fmt.Sprint(n) != id {
		return 0, errors.New("неверный идентификатор SoundCloud")
	}
	return n, nil
}
func (c *cloudClient) byID(ctx context.Context, id int64) (cloudTrack, error) {
	var t cloudTrack
	if err := c.api(ctx, fmt.Sprintf("%s/tracks/%d", cloudAPI, id), &t); err != nil {
		return t, err
	}
	if id <= 0 || t.ID != id || !t.playable() || !t.open() {
		return t, errors.New("трек больше недоступен")
	}
	return t, nil
}
func (c *cloudClient) sets(ctx context.Context, query string) ([]cloudSet, error) {
	var data struct{ Collection []cloudSet }
	err := c.api(ctx, cloudAPI+"/search/playlists?limit=20&q="+url.QueryEscape(query), &data)
	return slices.DeleteFunc(data.Collection, func(s cloudSet) bool { return !s.public() }), err
}
func setLink(raw string) (string, error) {
	u, e := url.Parse(raw)
	if e != nil || !cloudURL(raw) || u.Host != "soundcloud.com" || u.RawPath != "" {
		return "", errors.New("нужна публичная ссылка soundcloud.com/автор/sets/плейлист")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 3 || parts[1] != "sets" || !cloudProfile.MatchString(parts[0]) || len(parts[2]) == 0 || strings.ContainsAny(parts[2], ".\\") {
		return "", errors.New("неверный адрес плейлиста")
	}
	return "https://soundcloud.com/" + strings.Join(parts, "/"), nil
}
func (c *cloudClient) playlist(ctx context.Context, id, query string) ([]cloudTrack, error) {
	if strings.Contains(id, "://") {
		query, id = id, ""
	}
	if id == "" {
		if strings.Contains(query, "://") {
			clean, e := setLink(query)
			if e != nil {
				return nil, e
			}
			var s cloudSet
			if e = c.api(ctx, cloudAPI+"/resolve?url="+url.QueryEscape(clean), &s); e != nil {
				return nil, e
			}
			if !s.public() || s.Kind != "playlist" {
				return nil, errors.New("нет открытого плейлиста")
			}
			id = fmt.Sprint(s.ID)
		} else {
			if strings.TrimSpace(query) == "" {
				return nil, errors.New("назови плейлист")
			}
			sets, e := c.sets(ctx, query)
			if e != nil {
				return nil, e
			}
			if len(sets) == 0 {
				return nil, errors.New("плейлист не найден")
			}
			id = fmt.Sprint(sets[0].ID)
			for _, s := range sets {
				if strings.EqualFold(query, s.Title) {
					id = fmt.Sprint(s.ID)
					break
				}
			}
		}
	}
	n, e := number(id)
	if e != nil {
		return nil, e
	}
	var s cloudSet
	if e = c.api(ctx, cloudAPI+"/playlists/"+id, &s); e != nil {
		return nil, e
	}
	if s.ID != n || !s.public() {
		return nil, errors.New("закрытый плейлист")
	}
	if len(s.Tracks) > maxQueue {
		return nil, fmt.Errorf("плейлист длиннее %d треков", maxQueue)
	}
	return slices.DeleteFunc(s.Tracks, func(t cloudTrack) bool {
		return t.ID < 1 || t.Sharing == "private" || t.Access == "blocked" || t.Policy == "SNIP"
	}), nil
}

// SoundCloud may return only IDs for the tail. Hydrate only the visible page.
func (c *cloudClient) hydrate(ctx context.Context, rows []cloudTrack) {
	for i := 0; i < len(rows); i += 40 {
		batch := rows[i:min(i+40, len(rows))]
		var ids []string
		for _, t := range batch {
			if t.Title == "" {
				ids = append(ids, fmt.Sprint(t.ID))
			}
		}
		if len(ids) == 0 {
			continue
		}
		var data []cloudTrack
		if c.api(ctx, cloudAPI+"/tracks?ids="+strings.Join(ids, ","), &data) != nil {
			return
		}
		for _, t := range data {
			if t.playable() && t.ID > 0 {
				for j, v := range batch {
					if v.ID == t.ID {
						batch[j] = t
					}
				}
			}
		}
	}
}
func (c *cloudClient) selection(ctx context.Context, r cloudRequest, a personal) ([]cloudTrack, error) {
	var rows []cloudTrack
	var err error
	switch r.Mode {
	case "id":
		id, e := number(r.ID)
		if e != nil {
			return nil, e
		}
		t, e := c.byID(ctx, id)
		return []cloudTrack{t}, e
	case "playlist":
		switch r.ID {
		case "recent":
			rows = trackRefs(a.history())
		case "saved":
			rows = trackRefs(a.Saved)
		case "favorites":
			rows = trackRefs(a.Favorites)
		case "liked":
			if !cloudProfile.MatchString(r.Profile) {
				return nil, errors.New("укажите публичный профиль SoundCloud")
			}
			l := newCloudList(c, r.Profile, false)
			l.rows = []cloudTrack{}
			err = l.open(ctx)
			rows = l.rows
		case "wave":
			r.Mode = "wave"
		default:
			rows, err = c.playlist(ctx, r.ID, r.Query)
		}
	}
	if r.Mode == "wave" {
		var likes []cloudTrack
		if cloudProfile.MatchString(r.Profile) {
			l := newCloudList(c, r.Profile, false)
			l.rows = []cloudTrack{}
			if e := l.open(ctx); e == nil {
				likes = l.rows
			} else if len(a.Recent)+len(a.Favorites) == 0 {
				return nil, e
			}
		}
		seeds := waveSeeds(a, likes)
		if len(seeds) == 0 {
			return nil, errors.New("сначала послушайте трек или укажите профиль с открытыми лайками")
		}
		return c.recommendations(ctx, seeds, a, nil)
	}
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("в подборке пока нет треков")
	}
	return rows, nil
}
func (p *cloudPlayer) browse(c *cloudClient, r cloudRequest) providerReply {
	ctx, cancel := context.WithTimeout(p.ctx, 12*time.Second)
	defer cancel()
	a := p.store.view(r.Tag)
	result := map[string]any{"source": "full-music", "source_name": "SoundCloud"}
	fail := func(err error) providerReply { return providerReply{Error: err.Error()} }
	switch r.Action {
	case "library":
		list := []map[string]any{}
		add := func(id, title string, n int) {
			list = append(list, map[string]any{"ID": id, "Title": title, "Count": n, "Author": "SoundCloud"})
		}
		if len(a.Saved) > 0 {
			add("saved", "Продолжить очередь", len(a.Saved))
		}
		add("recent", "Недавние за сутки", len(a.history()))
		add("favorites", "Избранное на колонке", len(a.Favorites))
		if len(a.Recent)+len(a.Favorites) > 0 || r.Profile != "" {
			add("wave", "Моя волна · SoundCloud", 0)
		}
		if r.Profile != "" {
			add("liked", "Лайки · "+r.Profile, 0)
		}
		result["playlists"] = list
	case "search":
		if strings.TrimSpace(r.Query) == "" || len(r.Query) > 512 {
			return fail(errors.New("введите запрос"))
		}
		if r.Mode == "playlist" || strings.HasPrefix(strings.ToLower(r.Query), "плейлист ") {
			sets, e := c.sets(ctx, strings.TrimSpace(strings.TrimPrefix(strings.ToLower(r.Query), "плейлист ")))
			if e != nil {
				return fail(e)
			}
			cards := []map[string]any{}
			for _, s := range sets {
				cards = append(cards, s.card())
			}
			result["items"] = cards
		} else {
			var rows []cloudTrack
			var e error
			if strings.Contains(r.Query, "://") {
				rows, e = c.playlist(ctx, "", r.Query)
				if e == nil {
					rows = rows[:min(40, len(rows))]
					c.hydrate(ctx, rows)
				}
			} else {
				rows, e = c.lookup(ctx, r.Query)
				rows = slices.DeleteFunc(rows, func(t cloudTrack) bool { return t.ID <= 0 || !t.playable() || !t.open() })
				if e == nil && len(rows) == 0 && latin(r.Query) != r.Query {
					rows, e = c.candidates(ctx, r.Query)
				}
			}
			if e != nil {
				return fail(e)
			}
			result["items"] = publicRows(rows)
		}
	case "playlist_items":
		r.Mode = "playlist"
		rows, e := c.selection(ctx, r, a)
		if e != nil {
			if r.ID != "recent" && r.ID != "favorites" {
				return fail(e)
			}
		}
		n := len(rows)
		from := min(max(0, r.Offset), n)
		limit := r.Limit
		if limit <= 0 {
			limit = maxQueue
		}
		rows = rows[from:min(n, from+min(maxQueue, limit))]
		c.hydrate(ctx, rows)
		result["tracks"] = publicRows(rows)
		result["total"] = n
		result["has_more"] = from+len(rows) < n
	}
	return providerReply{Value: result}
}
func (p *cloudPlayer) prepare(ctx context.Context, c *cloudClient, q *playlist, r cloudRequest) error {
	a := p.store.view(r.Tag)
	if r.Action == "likes" {
		l := newCloudList(c, r.Profile, false)
		l.rows = []cloudTrack{}
		if err := l.open(ctx); err != nil {
			return err
		}
		q.pending = l.rows
		l.rows = []cloudTrack{}
		if l.more != "" {
			l.shuffle = r.Shuffle
			q.pages = l
		}
	} else if r.Mode != "" {
		rows, e := c.selection(ctx, r, a)
		if e != nil {
			return e
		}
		q.pending = rows
		if r.Mode == "wave" || r.ID == "wave" {
			q.radio = true
			q.wave = true
		}
		if r.ID == "saved" && r.Index == 0 && !r.Shuffle {
			q.resume = a.Position
			q.radio = a.Radio
			q.wave = a.Wave
		}
	} else {
		rows, e := c.candidates(ctx, r.Query)
		if e != nil {
			return e
		}
		q.pending, q.spare = requestTracks(rows, r)
		q.artist = artistName(r.Query, rows)
	}
	if len(q.pending) == 0 {
		return errors.New("подходящая полная запись не найдена")
	}
	if r.Index < 0 || r.Index >= len(q.pending) {
		return errors.New("номер за пределами очереди")
	}
	q.pending = q.pending[r.Index:]
	if r.Shuffle {
		rand.Shuffle(len(q.pending), func(i, j int) { q.pending[i], q.pending[j] = q.pending[j], q.pending[i] })
	}
	if r.Mode == "playlist" {
		c.hydrate(ctx, q.pending[:min(20, len(q.pending))])
	}
	return nil
}
