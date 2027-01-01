package main

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"yajarvis.local/full-music/worker/internal/musicmatch"
)

// Keep the original search first. A short query can recover candidates
// missing from the catalogue's exact wording; never score against that
// shortened query or a match on artist alone will look convincing.
func cloudAlternatives(q string) []string {
	w := strings.Fields(musicmatch.Query(q))
	if len(w) < 2 || len(w) > 24 {
		return nil
	}
	var alt []string
	add := func(words []string) {
		s := strings.Join(words, " ")
		if len(alt) < 2 && s != "" && s != musicmatch.Query(q) && !slices.Contains(alt, s) {
			alt = append(alt, s)
		}
	}
	if len(w) > 2 && slices.Contains([]string{"группу", "группа", "исполнителя", "певца", "певицу", "пожалуйста"}, w[0]) {
		w = w[1:]
		add(w)
	}
	last := []rune(w[len(w)-1])
	// Preserve the first two tokens for two-part names, including numbers.
	if len(last) >= 6 {
		prefix := string(last[:max(4, len(last)-2)])
		add(append(slices.Clone(w[:min(2, len(w)-1)]), prefix))
	}
	if len(w) == 2 && len(alt) == 0 && utf8.RuneCountInString(w[0]) >= 4 {
		add(w[:1])
	}
	if len(w) == 3 {
		add([]string{w[0], w[2]})
	}
	if len(w) >= 4 {
		add([]string{w[0], w[1], w[len(w)-1]})
	}
	if len(w) >= 3 {
		add(w[1:])
	}
	return alt
}

func spokenWords(s string) []string {
	s = musicmatch.Query(s)
	s = strings.NewReplacer("ни че ", "ничего ", "ни чо ", "ничего ").Replace(s + " ")
	w := strings.Fields(s)
	for i, k := range w {
		switch k {
		case "ниче", "ничо":
			w[i] = "ничего"
		case "че", "чо":
			w[i] = "что"
		}
	}
	return w
}

// Accept a changed ending or a single insertion, deletion or substitution.
// Keep short words and numbers exact.
func nearWord(a, b string) bool {
	if a == b {
		return true
	}
	if min(utf8.RuneCountInString(a), utf8.RuneCountInString(b)) < 4 ||
		strings.ContainsAny(a+b, "0123456789") {
		return false
	}
	x, y := []rune(a), []rune(b)
	if len(x) > len(y) {
		x, y = y, x
	}
	if len(y)-len(x) > 2 {
		return false
	}
	i := 0
	for i < len(x) && x[i] == y[i] {
		i++
	}
	if i >= 4 && len(x)-i <= 2 && (len(y)-i <= 2 || i >= 5 && len(y)-i <= 3) {
		return true
	}
	if len(y)-len(x) > 1 {
		return false
	}
	if len(x) == len(y) {
		i++
		return slices.Equal(x[i:], y[i:])
	}
	return slices.Equal(x[i:], y[i+1:])
}

func cloudConfidence(q string, t cloudTrack) int {
	query := spokenWords(q)
	title := spokenWords(t.Title)
	artist := spokenWords(t.artist())
	if len(query) < 2 || len(query) > 24 || len(title) == 0 || len(title)+len(artist) > 64 {
		return 0
	}
	words := append(title, artist...)
	for _, marker := range []string{"ремикс", "remix", "кавер", "cover", "karaoke", "live", "instrumental", "slowed", "nightcore", "speedup", "sped"} {
		if slices.Contains(words, marker) && !slices.Contains(query, marker) {
			return 0
		}
	}
	matched, score, strongTitle := 0, 0, false
	used := make([]bool, len(words))
	for _, v := range query {
		best, idx := 0, -1
		for i, c := range words {
			if used[i] {
				continue
			}
			if v == c {
				best, idx = 10, i
				break
			}
			if best == 0 && nearWord(v, c) {
				best, idx = 7, i
			}
		}
		if idx < 0 {
			continue
		}
		used[idx] = true
		matched++
		score += best
		if idx < len(title) && utf8.RuneCountInString(v) >= 3 && !slices.Contains(artist, words[idx]) {
			strongTitle = true
		}
	}
	if !strongTitle || matched < 2 || matched*4 < len(query)*3 {
		return 0
	}
	// Penalize long compilations and prefer the credited artist to reuploads.
	if len(title) > len(query)+5 {
		return 0
	}
	for i := range artist {
		if used[len(title)+i] {
			score += 3
		}
	}
	return score
}

func (c *cloudClient) lookup(ctx context.Context, q string) ([]cloudTrack, error) {
	params := url.Values{"q": {q}, "client_id": {c.webID}, "limit": {"12"}}
	b, e := c.get(ctx, "https://api-v2.soundcloud.com/search/tracks?"+params.Encode(), 2<<20)
	if e != nil {
		return nil, e
	}
	var data struct{ Collection []cloudTrack }
	if e = json.Unmarshal(b, &data); e != nil {
		return nil, errSearchJSON
	}
	return data.Collection, nil
}

func (c *cloudClient) candidates(ctx context.Context, q string) ([]cloudTrack, error) {
	tracks, err := c.lookup(ctx, q)
	if err != nil {
		c.webID = ""
		return nil, err
	}
	type candidate struct {
		track cloudTrack
		score int
	}
	var found []candidate
	collect := func(rows []cloudTrack, original bool) {
		for _, t := range rows {
			if !t.playable() {
				continue
			}
			score := cloudConfidence(q, t)
			if original {
				// Keep exact and artist-only requests working. A weak overlap
				// with a longer request should not suppress the retry.
				base := t.score(q)
				if score > 0 || base >= 70 || musicmatch.SameArtist(musicmatch.Query(q), t.artist()) || len(strings.Fields(musicmatch.Query(q))) == 1 {
					score = max(score, base)
				}
			}
			if score > 0 {
				found = append(found, candidate{t, score})
			}
		}
	}
	collect(tracks, true)
	if len(found) == 0 {
		// Bound additional catalogue work; network failures are not mismatches.
		retry, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for _, alt := range cloudAlternatives(q) {
			rows, err := c.lookup(retry, alt)
			if err != nil {
				return nil, err
			}
			collect(rows, false)
			if len(found) > 0 {
				break
			}
		}
	}
	slices.SortStableFunc(found, func(a, b candidate) int { return b.score - a.score })
	out := make([]cloudTrack, 0, len(found))
	for _, v := range found {
		out = append(out, v.track)
	}
	return out, nil
}
