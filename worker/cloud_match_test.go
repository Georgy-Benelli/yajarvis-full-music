package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type mockCatalogue func(*http.Request) (*http.Response, error)

func (f mockCatalogue) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func fixture(artist, title string) cloudTrack {
	t := cloudTrack{Title: title, Duration: 186000}
	t.User.Username = artist
	var format cloudFormat
	format.Format.Protocol = "hls"
	format.URL = "https://api-v2.soundcloud.com/test/audio"
	t.Media.Transcodings = []cloudFormat{format}
	return t
}

func TestSpokenSearch(t *testing.T) {
	const phrase = "ак 47 пацаны ничего не продают"
	track := fixture("АК-47", "Ни че не продаете")
	other := fixture("АК-47", "Ты олень тупой")
	remix := fixture("АК-47", "Ни че не продаете remix")
	snippet := track
	snippet.Policy = "SNIP"
	var calls []string
	c := cloudClient{webID: "fixture", http: &http.Client{Transport: mockCatalogue(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("q")
		var data any
		if r.URL.Path == "/test/audio" {
			data = map[string]string{"url": "https://media.sndcdn.com/f.m3u8"}
		} else {
			calls = append(calls, q)
			var rows []cloudTrack
			switch q {
			case "ак 47 прода":
				rows = []cloudTrack{other, remix, snippet, track}
			case "АК-47 Ни че не продаете":
				rows = []cloudTrack{track}
			}
			data = map[string]any{"collection": rows}
		}
		body, _ := json.Marshal(data)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}}
	got, _, hls, err := c.search(context.Background(), phrase)
	if err != nil || !hls || got.Title != track.Title || !got.playable() || !slices.Equal(calls, []string{phrase, "ак 47 прода"}) {
		t.Fatal(err, got.Title, calls)
	}
	calls = nil
	if _, _, _, err = c.search(context.Background(), "АК-47 Ни че не продаете"); err != nil || len(calls) != 1 {
		t.Fatal(err, calls)
	}
	calls = nil
	if _, _, _, err = c.search(context.Background(), "любая другая песня другая"); err == nil || len(calls) > 3 {
		t.Fatal(err, calls)
	}
}
func TestApproximateTitles(t *testing.T) {
	for _, tt := range []struct {
		phrase, artist, title string
		ok                    bool
	}{
		{"ак 47 пацаны ничего не продают", "АК-47", "Ничего не продают (кавер)", false},
		{"кино група крови", "Кино", "Группа крови", true},
		{"группу кино группа крови", "Кино", "Группа крови", true},
		{"depeche mode enjoy the silnce", "Depeche Mode", "Enjoy the Silence", true},
		{"ак 47 пацаны ничего не продают", "АК-47", "Ни чё не продаёте", true},
		{"ак 47 пацаны ничего не продают", "АК-47", "Ты олень тупой", false},
		{"ак 47 пацаны ничего не продают", "АК-47", "Ни че не продаете (remix)", false},
		{"ак 47 пацаны ничего не продают", "DJ", "Ни че не продаете", false},
		{"кино группа крови", "Кино", "Звезда по имени Солнце", false},
		{"поставь таймер на пять минут", "Пять", "Минут", false},
	} {
		if (cloudConfidence(tt.phrase, fixture(tt.artist, tt.title)) > 0) != tt.ok {
			t.Errorf("%s / %s", tt.phrase, tt.title)
		}
	}
}
