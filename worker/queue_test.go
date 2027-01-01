package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testRow(i int) cloudTrack {
	t := fixture("Example", fmt.Sprintf("Record %d", i))
	t.ID = int64(i)
	t.Duration = 1500
	t.Media.Transcodings[0].Format.Protocol = "progressive"
	t.Media.Transcodings[0].URL = fmt.Sprintf("https://api-v2.soundcloud.com/media/%d", i)
	return t
}
func TestQueuePicksAndMetadata(t *testing.T) {
	a := testRow(1)
	b := testRow(2)
	b.Title = "RECORD-1"
	b.User.Username = "Example"
	bad := testRow(3)
	bad.Policy = "SNIP"
	long := testRow(4)
	long.Duration = 1200001
	rows := []cloudTrack{a, b, bad, long, a}
	for i := 5; i < 30; i++ {
		rows = append(rows, testRow(i))
	}
	for _, n := range []int{-1, 0, 1, 7, 10, 99} {
		pick, extra := pickTracks(rows, n)
		if len(pick) != min(max(n, 1), 10) || len(extra) != 2 || pick[0].ID != 1 || n > 1 && pick[1].ID != 5 {
			t.Fatal(n, pick, extra)
		}
	}
	for _, title := range []string{"Song (Remix)", "Song (live)", "Song караоке", "Song (кавер)"} {
		if !unwantedVersion("Song", title) || unwantedVersion(title, title) {
			t.Fatal(title)
		}
	}
	a.Artwork = "https://i1.sndcdn.com/test.jpg"
	if metadata(a).Art != a.Artwork {
		t.Fatal("missing cover")
	}
	for _, bad := range []string{"https://i1.sndcdn.com/a?token=hidden", "https://example.net/art", "file:///tmp/x"} {
		a.Artwork = bad
		if metadata(a).Art != "" {
			t.Fatal("untrusted cover")
		}
	}
}
func TestStopDuringLookup(t *testing.T) {
	entered := make(chan struct{})
	c := &cloudClient{webID: "fixture", http: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}}
	p := cloudPlayer{ctx: context.Background(), activity: &activity{}, client: c}
	result := make(chan providerReply, 1)
	go func() { result <- p.request(cloudRequest{Action: "play", Query: "Example", Provider: true}) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no search")
	}
	if !p.request(cloudRequest{Action: "state"}).State.Active {
		t.Fatal("missing loading state")
	}
	p.request(cloudRequest{Action: "stop"})
	select {
	case v := <-result:
		if v.Error == "" {
			t.Fatal("false success")
		}
	case <-time.After(time.Second):
		t.Fatal("stop blocked")
	}
}
func TestFormatFallbackAndSegmentOrder(t *testing.T) {
	var first atomic.Int32
	second := make(chan struct{})
	row := testRow(1)
	h := row.Media.Transcodings[0]
	h.Format.Protocol = "hls"
	h.URL = "https://api-v2.soundcloud.com/hls"
	row.Media.Transcodings = append(row.Media.Transcodings, h)
	c := &cloudClient{webID: "test", http: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/media/1":
			return response(200, `{"url":"https://cdn.sndcdn.com/bad"}`), nil
		case "/bad":
			first.Add(1)
			return response(503, ""), nil
		case "/hls":
			return response(200, `{"url":"https://cdn.sndcdn.com/list"}`), nil
		case "/list":
			return response(200, "#EXTM3U\none\ntwo\n#EXT-X-ENDLIST"), nil
		case "/one":
			select {
			case <-second:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		case "/two":
			close(second)
		default:
			return response(404, ""), nil
		}
		return response(200, r.URL.Path), nil
	})}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	item, e := c.download(ctx, row)
	if e != nil {
		t.Fatal(e)
	}
	defer item.file.Close()
	b := make([]byte, 8)
	_, e = item.file.ReadAt(b, 0)
	if e != nil || string(b) != "/one/two" || first.Load() != 2 {
		t.Fatal(e, string(b), first.Load())
	}
}
func TestNoAliceOnlyWhenConfirmed(t *testing.T) {
	unknown := func() musicTrack { return musicTrack{state: "unknown"} }
	if soundCloudNative(false, unknown).quiet() || !soundCloudNative(true, unknown).quiet() {
		t.Fatal("native state guard")
	}
	p := cloudPlayer{native: unknown, activity: &activity{}}
	song := &cloudSong{ctx: context.Background()}
	if p.promote(song, 0, musicTrack{}) == nil {
		t.Fatal("unknown state accepted")
	}
	p.native = func() musicTrack { return musicTrack{state: "active", id: "other"} }
	if p.promote(song, 0, musicTrack{state: "active", id: "old"}) == nil {
		t.Fatal("source changed")
	}
}

func TestQueueSkipAndRepeat(t *testing.T) {
	q := playlist{pending: []cloudTrack{testRow(2)}}
	q.begin(testRow(1), func() {})
	on := true
	q.command(cloudRequest{Action: "repeat", On: &on})
	q.finish(true)
	if len(q.pending) != 2 || q.pending[0].ID != 1 {
		t.Fatal("repeat")
	}
	q.pending = q.pending[1:]
	q.begin(testRow(1), func() {})
	q.finish(false)
	if len(q.pending) != 1 || len(q.history) != 1 {
		t.Fatal("skip during repeat")
	}
	q.pending = nil
	q.begin(testRow(2), func() {})
	if _, e := q.command(cloudRequest{Action: "prev"}); e != nil {
		t.Fatal(e)
	}
	if q.pending[0].ID != 1 || q.pending[1].ID != 2 {
		t.Fatal("previous")
	}
}

// Synthetic PCM only. No external API or physical sound device.
func TestSyntheticPlaybackSequence(t *testing.T) {
	if _, e := os.Stat(quasarDir + "/maind"); !os.IsNotExist(e) {
		t.Skip("no physical devices")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if _, err := os.Stat("/bin/dd"); err != nil {
		t.Skip("requires /bin/dd")
	}
	if err := os.Symlink("/bin/dd", filepath.Join(dir, "dd")); err != nil {
		t.Fatal(err)
	}
	script := func(name, body string) {
		t.Helper()
		if e := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); e != nil {
			t.Fatal(e)
		}
	}
	script("mpg123", "exec dd if=/dev/zero bs=9600 count=30 2>/dev/null")
	var network atomic.Int32
	c := &cloudClient{webID: "fixture", http: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/search/tracks":
			rows := []cloudTrack{testRow(1), testRow(2), testRow(3), testRow(4)}
			if strings.Contains(r.URL.Query().Get("q"), "missing") {
				rows = nil
			}
			b, _ := json.Marshal(map[string]any{"collection": rows})
			return response(200, string(b)), nil
		case "/media/1", "/media/2", "/media/3", "/media/4":
			network.Add(1)
			return response(200, fmt.Sprintf("{\"url\":\"https://cdn.sndcdn.com%s\"}", strings.ReplaceAll(r.URL.Path, "media", "files"))), nil
		case "/files/2":
			return response(503, ""), nil
		case "/files/1", "/files/3", "/files/4":
			return response(200, "placeholder"), nil
		}
		return response(404, ""), nil
	})}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := cloudPlayer{ctx: ctx, activity: &activity{}, client: c, native: func() musicTrack { return musicTrack{state: "empty"} }}
	defer p.request(cloudRequest{Action: "stop"})
	req := cloudRequest{Action: "play", Query: "Example", Count: 2, Provider: true}
	if start := p.request(req); start.Error == "" || start.State.Playing {
		t.Fatal("missing audio device reported success")
	}
	script("aplay", "/bin/cat >/dev/null; exec /bin/sleep 0.35")
	r := p.request(req)
	if !r.State.Playing || r.State.Cur.ID != "1" {
		t.Fatal("start", r)
	}
	if bad := p.request(cloudRequest{Action: "play", Query: "missing"}); bad.Error == "" {
		t.Fatal(bad)
	}
	if !p.request(cloudRequest{Action: "state"}).State.Active {
		t.Fatal("failed search interrupted playback")
	}
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		st := p.request(cloudRequest{Action: "state"}).State
		if st.Cur != nil && st.Cur.ID == "3" {
			if network.Load() < 4 {
				t.Fatal("no fallback")
			}
			p.request(cloudRequest{Action: "stop"})
			if p.request(cloudRequest{Action: "state"}).State.Active {
				t.Fatal("still active")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no automatic transition")
}

func TestOldRequestAfterStop(t *testing.T) {
	p := cloudPlayer{}
	if r := p.request(cloudRequest{Action: "stop", Serial: 2}); r.Error != "" {
		t.Fatal(r)
	}
	if r := p.request(cloudRequest{Action: "play", Query: "late", Serial: 1}); r.Error == "" || p.pending != nil {
		t.Fatal(r)
	}
}

func TestArtistQueueOptIn(t *testing.T) {
	var rows []cloudTrack
	for i := 1; i < 9; i++ {
		rows = append(rows, testRow(i))
	}
	wrong := testRow(11)
	wrong.User.Username = "Different"
	rows = append([]cloudTrack{wrong}, rows...)
	req := cloudRequest{Query: "Example", ArtistQueue: true, Count: 1}
	picked, _ := requestTracks(rows, req)
	if len(picked) != 5 || picked[0].ID != 1 {
		t.Fatal(picked)
	}
	req.ExplicitCount = true
	if picked, _ = requestTracks(rows, req); len(picked) != 1 {
		t.Fatal(picked)
	}
	req.ArtistQueue = false
	req.ExplicitCount = false
	if picked, _ = requestTracks(rows, req); len(picked) != 1 {
		t.Fatal(picked)
	}
}
