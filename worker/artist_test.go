package main

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

func artistFixture(id int, name, title string) cloudTrack {
	row := testRow(id)
	row.User.Username = name
	row.Title = title
	return row
}

func TestArtistSkips(t *testing.T) {
	rows := []cloudTrack{
		artistFixture(1, "MACAN", "Кино"),
		artistFixture(2, "Кино", "Спокойная ночь"),
		artistFixture(3, "DJ", "Кино - Последний герой"),
		artistFixture(4, "Кино", "КИНО - Спокойная ночь"),
		artistFixture(5, "Кино", "Последний герой (rmx)"),
		artistFixture(6, "Kino", "Other record"),
		artistFixture(7, "Кино", "Группа крови"),
		artistFixture(8, "Кино", "Звезда"),
		artistFixture(9, "Кино", "Кончится лето"),
	}
	for _, count := range []int{1, 2, 5} {
		calls := 0
		c := mockAPI(t, func(r *http.Request) any {
			calls++
			if r.URL.Query().Get("q") != "кино" {
				t.Fatal("bad query", r.URL.Query().Get("q"))
			}
			return map[string]any{"collection": rows}
		})
		var p cloudPlayer
		var q playlist
		if err := p.prepare(context.Background(), c, &q, cloudRequest{Query: "группы «Кино»", Count: count, ExplicitCount: true, Action: "play"}); err != nil {
			t.Fatal(err)
		}
		if len(q.pending) != min(4, count) {
			t.Fatal(len(q.pending))
		}
		for i, id := range []int64{2, 7, 8, 9} {
			if len(q.pending) == 0 || q.pending[0].ID != id {
				t.Fatal(i, "unexpected queue")
			}
			cur := q.pending[0]
			q.pending = q.pending[1:]
			skipped := false
			q.begin(cur, func() { skipped = true })
			_, err := q.command(cloudRequest{Action: "next"})
			if i == 3 {
				if err == nil || skipped {
					t.Fatal("exhausted queue changed playback")
				}
				break
			}
			if err != nil || !skipped {
				t.Fatal(i, err)
			}
			q.finish(false)
		}
		if calls != 1 {
			t.Fatal("skip triggered another search")
		}
	}
}

func TestArtistFallback(t *testing.T) {
	a := artistFixture(1, "Artist", "One")
	b := artistFixture(2, "Artist", "Two")
	c := artistFixture(3, "Artist", "Three")
	d := artistFixture(4, "Artist", "Four")
	b.Tags = "dance remix"
	c.Publisher.RemixArtist = "DJ"
	wrong := artistFixture(5, "Other", "Artist")
	var q playlist
	q.pending, q.spare = requestTracks([]cloudTrack{a, b, c, wrong, d}, cloudRequest{Query: "Artist", Count: 1})
	q.pending = nil
	if !q.replaceBroken() || q.pending[0].ID != 4 {
		t.Fatal("unwanted replacement")
	}
	q.pending = nil
	if q.replaceBroken() {
		t.Fatal("extra replacement")
	}
	if unwantedTrack("Artist Two ремикс", b) || unwantedTrack("Artist Three remix", c) {
		t.Fatal("explicit remix blocked")
	}
	for _, title := range []string{"Song (Rework)", "Song (Speed Up)", "Song Bootleg", "Song (мэшап)", "Song (кавер)"} {
		if !unwantedVersion("Song", title) {
			t.Fatal(title)
		}
	}
}

func TestArtistNotTitle(t *testing.T) {
	rows := []cloudTrack{artistFixture(1, "MACAN", "Кино"), artistFixture(2, "Кино", "Звезда (Remix)")}
	c := mockAPI(t, func(*http.Request) any { return map[string]any{"collection": rows} })
	for query, id := range map[string]int64{"Кино": 0, "группы Кино": 0, "MACAN Кино": 1, "Кино Звезда ремикс": 2, "группы Другая": 0} {
		matches, e := c.candidates(context.Background(), query)
		if e != nil || id == 0 && len(matches) != 0 || id != 0 && (len(matches) == 0 || matches[0].ID != id) {
			t.Errorf("%s unexpected result: %d %v", query, len(matches), e)
		}
	}
}

// Manual metadata-only smoke test. Never resolves or plays audio.
func TestArtistCatalogue(t *testing.T) {
	if os.Getenv("SC_ARTIST_METADATA") != "1" {
		t.Skip("requires live catalogue")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()
	var p cloudPlayer
	var q playlist
	if err := p.prepare(ctx, newCloudClient(), &q, cloudRequest{Action: "play", Query: "группы Кино", Count: 5, ExplicitCount: true}); err != nil {
		t.Fatal(err)
	}
	for _, row := range q.pending {
		t.Logf("%.50q %.80q", row.artist(), row.Title)
		if row.artist() != "Кино" || unwantedTrack("Кино", row) {
			t.Fatal("unexpected artist or version")
		}
	}
	if len(q.pending) < 3 {
		t.Fatal("not enough tracks to check two skips")
	}
}
