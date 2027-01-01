package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeCloud: 7 лайков на трёх страницах; трек 3 — отрывок, 5 удалён, 6 зашифрован.
type fakeCloud struct{ stale bool }

func (f *fakeCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := func(code int, s string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{}, Request: r, ContentLength: int64(len(s)), Body: io.NopCloser(bytes.NewBufferString(s))}, nil
	}
	track := func(id int) string {
		policy, protocol := "ALLOW", "progressive"
		if id == 3 {
			policy = "SNIP"
		}
		if id == 6 {
			protocol = "cbc-encrypted-hls"
		}
		return fmt.Sprintf(`{"id":%d,"title":"t%d","duration":200000,"policy":"%s","user":{"username":"u"},"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/%d","format":{"protocol":"%s","mime_type":"audio/mpeg"}}]}}`, id, id, policy, id, protocol)
	}
	path := r.URL.Host + r.URL.Path
	if r.URL.Host == "api-v2.soundcloud.com" {
		if id := r.URL.Query().Get("client_id"); len(id) != 32 {
			return answer(401, "")
		}
		if f.stale {
			f.stale = false
			return answer(401, "")
		}
	}
	switch {
	case path == "soundcloud.com/":
		return answer(200, `<script crossorigin src="https://a-v2.sndcdn.com/app.js"></script>`)
	case path == "a-v2.sndcdn.com/app.js":
		return answer(200, `x={client_id:"`+strings.Repeat("a", 32)+`"}`)
	case strings.HasSuffix(path, "/resolve"):
		if r.URL.Query().Get("url") != "https://soundcloud.com/some-one" {
			return answer(404, "")
		}
		return answer(200, `{"id":77,"kind":"user"}`)
	case strings.HasSuffix(path, "/users/77/track_likes"):
		from, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var list []string
		for id := from + 1; id <= from+3 && id <= 7; id++ {
			list = append(list, `{"track":`+track(id)+`}`)
		}
		next := "null"
		if len(list) > 0 {
			next = fmt.Sprintf(`"https://api-v2.soundcloud.com/users/77/track_likes?offset=%d&limit=50"`, from+3)
		}
		return answer(200, `{"collection":[`+strings.Join(list, ",")+`],"next_href":`+next+`}`)
	case strings.Contains(path, "/tracks/"):
		id, _ := strconv.Atoi(path[strings.LastIndex(path, "/")+1:])
		if id == 5 {
			return answer(404, "")
		}
		return answer(200, track(id))
	case strings.Contains(path, "/media/"):
		return answer(200, `{"url":"https://cdn.sndcdn.com/song`+path[strings.LastIndex(path, "/")+1:]+`"}`)
	case strings.HasPrefix(path, "cdn.sndcdn.com/"):
		return answer(200, "audio"+path)
	}
	return answer(500, "")
}

func playedList(t *testing.T, profile string, shuffle, stale bool, each func(int, *cloudList)) ([]int64, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l := newCloudList(&cloudClient{http: &http.Client{Transport: &fakeCloud{stale: stale}}}, profile, shuffle)
	defer startList(ctx, l)()
	defer cancel()
	var got []int64
	for {
		item, e := l.next(ctx)
		if e == io.EOF {
			return got, nil
		}
		if e != nil {
			return got, e
		}
		if info, e := item.file.Stat(); e != nil || info.Size() == 0 {
			t.Fatal("пустая запись", e)
		}
		item.file.Close()
		got = append(got, item.track.ID)
		if each != nil {
			each(len(got), l)
		}
	}
}

func TestLikesInOrder(t *testing.T) {
	for _, stale := range []bool{false, true} {
		got, e := playedList(t, "some-one", false, stale, nil)
		if e != nil || !slices.Equal(got, []int64{1, 2, 4, 7}) {
			t.Fatal(stale, got, e)
		}
	}
}

func TestLikesShuffled(t *testing.T) {
	orders := map[string]bool{}
	for range 30 {
		got, e := playedList(t, "some-one", true, false, nil)
		orders[fmt.Sprint(got)] = true
		if slices.Sort(got); e != nil || !slices.Equal(got, []int64{1, 2, 4, 7}) {
			t.Fatal("потерян или повторён трек", got, e)
		}
	}
	if len(orders) < 4 {
		t.Fatal("порядок почти не меняется", orders)
	}
}

func TestRemixWhilePlaying(t *testing.T) {
	last := map[int64]bool{}
	for range 30 {
		got, e := playedList(t, "some-one", false, false, func(n int, l *cloudList) {
			if n == 1 {
				l.remix()
				time.Sleep(5 * time.Millisecond)
			}
		})
		if got[0] != 1 {
			t.Fatal("первый трек должен идти по порядку", got)
		}
		last[got[len(got)-1]] = true
		if slices.Sort(got); e != nil || !slices.Equal(got, []int64{1, 2, 4, 7}) {
			t.Fatal("потерян или повторён трек", got, e)
		}
	}
	if len(last) < 2 {
		t.Fatal("остаток не перемешан", last)
	}
}

func TestLikesProfile(t *testing.T) {
	if _, e := playedList(t, "nobody", false, false, nil); e == nil {
		t.Fatal("несуществующий профиль принят")
	}
	for _, s := range []string{"", "Большой", "a/b", "https://soundcloud.com/x", "a?b"} {
		if cloudProfile.MatchString(s) {
			t.Fatal(s)
		}
	}
	p := cloudPlayer{ctx: context.Background(), activity: &activity{}, client: newCloudClient()}
	for r, want := range map[cloudRequest]string{
		{Action: "likes"}:   "Впиши свой профиль",
		{Action: "next"}:    "SoundCloud сейчас не играет.",
		{Action: "shuffle"}: "SoundCloud сейчас не играет.",
	} {
		if got := p.request(r).Error; !strings.HasPrefix(got, want) {
			t.Fatal(r, got)
		}
	}
	p.song = &cloudSong{cancel: func() {}, done: make(chan struct{})}
	if got := p.request(cloudRequest{Action: "next"}).Error; !strings.HasPrefix(got, "Сейчас играет одна песня") {
		t.Fatal(got)
	}
}
