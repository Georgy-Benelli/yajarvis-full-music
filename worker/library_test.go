package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mockAPI(t *testing.T, fn func(*http.Request) any) *cloudClient {
	t.Helper()
	return &cloudClient{webID: "fixture", http: &http.Client{Transport: mockCatalogue(func(r *http.Request) (*http.Response, error) {
		b, e := json.Marshal(fn(r))
		if e != nil {
			t.Error(e)
		}
		return response(200, string(b)), nil
	})}}
}
func TestWebQueueContract(t *testing.T) {
	q := playlist{pending: []cloudTrack{testRow(11), testRow(22), testRow(33)}}
	var fired bool
	q.begin(testRow(9), func() { fired = true })
	r := cloudRequest{Action: "queue_move", Index: 0, To: 2, Expected: "11", Target: "33"}
	if _, err := q.command(r); err != nil || q.pending[2].ID != 11 {
		t.Fatal(err)
	}
	if _, err := q.command(r); err == nil {
		t.Fatal("stale edit")
	}
	if _, err := q.command(cloudRequest{Action: "unqueue", Expected: "22"}); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	q.describe(m)
	next := m["next"].([]publicTrack)
	if m["can_reorder"] != true || len(next) != 2 || next[0].ID != "33" || next[0].Duration != 1.5 {
		t.Fatal(m)
	}
	if _, err := q.command(cloudRequest{Action: "queue_play", Index: 1, Expected: "11"}); err != nil || !fired || q.pending[0].ID != 11 {
		t.Fatal(err)
	}
}
func TestLocalRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := openLibrary(path)
	var pos atomic.Int64
	pos.Store(40000)
	q := playlist{store: s, pos: &pos, tag: "first", pending: []cloudTrack{testRow(2)}, radio: true}
	row := testRow(1)
	row.Authorization = "test-secret"
	row.Artwork = "https://i1.sndcdn.com/art.jpg"
	q.begin(row, func() {})
	q.checkpoint(true)
	b, _ := os.ReadFile(path)
	if bytes.Contains(b, []byte("test-secret")) || bytes.Contains(b, []byte("/media/")) {
		t.Fatal("credentials in save")
	}
	s = openLibrary(path)
	a := s.view("first")
	if len(a.Saved) != 2 || len(a.history()) != 1 || a.Saved[0].Art != row.Artwork || len(s.view("second").Saved) != 0 {
		t.Fatal("identity or recovery")
	}
	saved := playlist{}
	p := cloudPlayer{store: s}
	if e := p.prepare(context.Background(), nil, &saved, cloudRequest{Tag: "first", Mode: "playlist", ID: "saved"}); e != nil || saved.resume != 40000 || !saved.radio || saved.pending[1].ID != 2 || p.song != nil {
		t.Fatal(e)
	}
}
func TestWebCatalogue(t *testing.T) {
	ctx := context.Background()
	c := mockAPI(t, func(r *http.Request) any {
		switch r.URL.Path {
		case "/tracks/17":
			return testRow(17)
		case "/resolve":
			if strings.Contains(r.URL.Query().Get("url"), "?") {
				t.Error("link query leaked")
			}
			return cloudSet{ID: 42, Kind: "playlist"}
		case "/search/playlists":
			return map[string]any{"collection": []cloudSet{{ID: 11, Title: "Other"}, {ID: 42, Title: "Set"}}}
		case "/playlists/42":
			return cloudSet{ID: 42, Tracks: []cloudTrack{testRow(7), {ID: 17}}}
		case "/tracks":
			return []cloudTrack{testRow(17)}
		case "/search/tracks":
			return map[string]any{"collection": []cloudTrack{testRow(7), testRow(17)}}
		default:
			t.Error(r.URL.Path)
			return nil
		}
	})
	p := cloudPlayer{ctx: ctx, client: c}
	for _, q := range []string{"Set", "https://soundcloud.com/test/sets/hello?tracking=foo"} {
		rows, e := c.playlist(ctx, "", q)
		if e != nil || len(rows) != 2 {
			t.Fatal(e)
		}
		c.hydrate(ctx, rows)
		if rows[1].Title != testRow(17).Title {
			t.Fatal("hydrate")
		}
	}
	for _, raw := range []string{"https://localhost/a/sets/b", "https://soundcloud.com.evil/a/sets/b", "https://soundcloud.com/user/sets/test/private", "https://soundcloud.com/user/sets/.."} {
		if _, e := setLink(raw); e == nil {
			t.Fatal(raw)
		}
	}
	a := p.request(cloudRequest{Action: "search", Query: "Record"})
	if a.Error != "" || len(a.Value.(map[string]any)["items"].([]publicTrack)) != 2 {
		t.Fatal(a)
	}
	sel, e := c.selection(ctx, cloudRequest{Mode: "id", ID: "17"}, personal{})
	if e != nil || sel[0].ID != 17 {
		t.Fatal(e)
	}
	if _, e = c.selection(ctx, cloudRequest{Mode: "id", ID: "17?url=x"}, personal{}); e == nil {
		t.Fatal("invalid id")
	}
}
func TestDiscoveryWindow(t *testing.T) {
	var a personal
	a.mark(metadata(testRow(1)), false)
	a.mark(metadata(testRow(2)), true)
	a.Recent = append(a.Recent, played{metadata(testRow(3)), time.Now().Unix() - 86401, false})
	rows := []cloudTrack{testRow(1), testRow(2), testRow(3), testRow(3), testRow(8)}
	c := mockAPI(t, func(r *http.Request) any { return map[string]any{"collection": rows} })
	picks, e := c.recommendations(context.Background(), []int64{8}, a, nil)
	if e != nil || len(picks) != 1 || picks[0].ID != 3 {
		t.Fatal(picks, e)
	}
	if seeds := waveSeeds(a, nil); len(seeds) != 1 || seeds[0] != 1 {
		t.Fatal(seeds)
	}
}
func TestPronunciation(t *testing.T) {
	for _, q := range []string{"линкин парк", "металлика", "кино"} {
		c := mockAPI(t, func(r *http.Request) any {
			if name := r.URL.Query().Get("q"); name == alternateSpelling(q) {
				row := testRow(1)
				row.User.Username = name
				return map[string]any{"collection": []cloudTrack{row}}
			}
			return map[string]any{"collection": []cloudTrack{}}
		})
		rows, e := c.candidates(context.Background(), q)
		if e != nil || len(rows) != 1 {
			t.Fatal(q, e)
		}
	}
}
func TestStreamStartsBeforeEOF(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	c := cloudClient{webID: "fixture", http: &http.Client{Transport: mockCatalogue(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, "/media/") {
			return response(200, `{"url":"https://cdn.sndcdn.com/test"}`), nil
		}
		return &http.Response{StatusCode: 200, ContentLength: -1, Body: pr}, nil
	})}}
	go func() { pw.Write([]byte("first")) }()
	i, e := c.streamTrack(ctx, ctx, testRow(3))
	if e != nil {
		t.Fatal(e)
	}
	defer i.close()
	rd, wr, _ := os.Pipe()
	defer rd.Close()
	go i.stream.pump(ctx, wr)
	rd.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 5)
	_, e = io.ReadFull(rd, buf)
	if e != nil || string(buf) != "first" {
		pw.Close()
		t.Fatal(e)
	}
	pw.Write([]byte("second"))
	pw.Close()
	rest, e := io.ReadAll(rd)
	if e != nil || string(rest) != "second" {
		t.Fatal(e)
	}
}
func TestStationPipeSilence(t *testing.T) {
	if !canStream() {
		t.Skip("requires station decoder")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	// Synthetic WAV silence. No network, microphone or audio output.
	f, _, e := audioTemp()
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	b := make([]byte, 44+192000)
	copy(b, "RIFF")
	copy(b[8:], "WAVEfmt ")
	copy(b[36:], "data")
	for i, v := range map[int]uint32{4: 192036, 16: 16, 20: 0x20001, 24: 48000, 28: 192000, 32: 0x100004, 40: 192000} {
		binary.LittleEndian.PutUint32(b[i:], v)
	}
	s := &spool{file: f, ready: make(chan struct{}), done: make(chan struct{})}
	if _, err := s.Write(b); err != nil {
		t.Fatal(err)
	}
	close(s.done)
	d, e := s.decoder(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer d.close()
	if d.stopPump == nil {
		t.Fatal("only file fallback works")
	}
	n, e := io.Copy(io.Discard, d.pcm)
	if e != nil || n != 192000 {
		t.Fatal(n, e)
	}
	if e = d.eof(); e != nil {
		t.Fatal(e)
	}
}

func TestQueuePlayWaitsForTrack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := make(chan struct{})
	q := &playlist{pending: []cloudTrack{testRow(22), testRow(33)}}
	q.begin(testRow(11), func() { close(sent) })
	s := &cloudSong{ctx: ctx, queue: q, track: metadata(testRow(11)), done: make(chan struct{})}
	s.ready.Store(true)
	p := cloudPlayer{ctx: ctx, song: s}
	complete := make(chan providerReply, 1)
	go func() { complete <- p.request(cloudRequest{Action: "queue_play", Index: 1, Expected: "33"}) }()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("not triggered")
	}
	if !p.request(cloudRequest{Action: "state"}).State.Active {
		t.Fatal("player lost")
	}
	s.display.Lock()
	s.track = metadata(testRow(33))
	s.display.Unlock()
	s.sequence.Add(1)
	select {
	case out := <-complete:
		if out.State.Cur == nil || out.State.Cur.ID != "33" || out.Error != "" {
			t.Fatal(out)
		}
	case <-time.After(time.Second):
		t.Fatal("no reply")
	}
}
