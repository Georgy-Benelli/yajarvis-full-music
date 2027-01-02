package main

import (
	"slices"
	"strings"
	"yajarvis.local/full-music/worker/internal/musicmatch"
)

// Keep catalogue title queries (e.g. «Группа крови») intact. Only strip
// grammatical prefixes that explicitly request an artist's repertoire.
func catalogueQuery(raw string) (string, bool) {
	q := musicmatch.Query(raw)
	for _, prefix := range []string{"песни группы ", "песен группы ", "треки группы ", "песни исполнителя ", "треков группы ", "группы ", "группу ", "исполнителя "} {
		if name, ok := strings.CutPrefix(q, prefix); ok {
			return name, true
		}
	}
	for _, prefix := range []string{"песни ", "треки ", "песен ", "треков "} {
		if name, ok := strings.CutPrefix(q, prefix); ok {
			return name, false
		}
	}
	return raw, false
}

func artistName(query string, rows []cloudTrack) string {
	raw, _ := catalogueQuery(query)
	q := musicmatch.Query(raw)
	// Never mix transliterated names with a matching native spelling.
	for _, name := range []string{q, alternateSpelling(q)} {
		if slices.ContainsFunc(rows, func(t cloudTrack) bool { return musicmatch.SameArtist(name, t.artist()) }) {
			return name
		}
	}
	return ""
}

func artistTracks(name string, rows []cloudTrack) []cloudTrack {
	var out []cloudTrack
	seen := map[string]bool{}
	for _, t := range rows {
		if !musicmatch.SameArtist(name, t.artist()) || !t.playable() || !t.open() || unwantedTrack(name, t) {
			continue
		}
		title := strings.TrimPrefix(musicmatch.Query(t.Title), name+" ")
		if seen[title] || slices.ContainsFunc(out, func(v cloudTrack) bool { return v.ID > 0 && v.ID == t.ID }) {
			continue
		}
		seen[title] = true
		out = append(out, t)
		if len(out) == 12 {
			break
		}
	}
	return out
}

func unwantedTrack(query string, t cloudTrack) bool {
	if unwantedVersion(query, t.Title) {
		return true
	}
	// A rework may have a plain title. Do not treat free-form tag text
	// like a title (e.g. "live" in a tag often describes the artist).
	tags := " " + musicmatch.Query(t.Genre+" "+t.Tags) + " "
	if strings.TrimSpace(t.Publisher.RemixArtist) != "" {
		tags += "remix "
	}
	for _, word := range []string{"remix", "rmx", "bootleg", "mashup", "cover", "nightcore", "slowed", "sped up", "speed up", "rework"} {
		if strings.Contains(tags, " "+word+" ") && unwantedVersion(query, word) {
			return true
		}
	}
	return false
}
