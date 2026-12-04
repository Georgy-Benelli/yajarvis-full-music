package main

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestCloudPublicStation(t *testing.T) {
	if os.Getenv("FK_SC_CHECK") != "1" {
		t.Skip("opt-in live check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	c := newCloudClient()
	track, raw, hls, e := c.search(ctx, "Tycho Awake")
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("public track %q by %q, hls=%v", track.Title, track.artist(), hls)
	if hls {
		manifest, err := c.get(ctx, raw, 512<<10)
		if err != nil {
			t.Fatal(err)
		}
		parts, err := cloudSegments(raw, manifest)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("HLS fragments %d", len(parts))
	}
	f, e := c.audio(ctx, raw, hls)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	d, e := openRecording(ctx, f)
	if e != nil {
		t.Fatal(e)
	}
	d.close()
}

func TestCloudBoundaries(t *testing.T) {
	const base = "https://audio.sndcdn.com/song/list.m3u8"
	for _, s := range []string{"http://soundcloud.com/x", "https://soundcloud.com.evil.invalid/x", "https://user@cdn.sndcdn.com/x", "https://cdn.sndcdn.com:123/x"} {
		if cloudURL(s) {
			t.Fatal("unexpected host")
		}
	}
	for _, line := range []string{"#EXT-X-KEY:METHOD=AES-128,URI=\"key\"", "#EXT-X-BYTERANGE:32@0", "https://example.org/a"} {
		if _, e := cloudSegments(base, []byte("#EXTM3U\n"+line+"\na\n#EXT-X-ENDLIST")); e == nil {
			t.Fatal("unexpected segment")
		}
	}
	out, e := cloudSegments(base, []byte("#EXTM3U\n#EXT-X-MAP:URI=\"init\"\na\nb\n#EXT-X-ENDLIST"))
	if e != nil || len(out) != 3 || out[0] != "https://audio.sndcdn.com/song/init" {
		t.Fatal(out, e)
	}
	for _, track := range []cloudTrack{{Title: "title", Duration: 1000, Access: "preview"}, {Title: "title", Duration: 1000, Sharing: "private"}, {Title: "title", Duration: 1000, Policy: "BLOCK"}} {
		if track.playable() {
			t.Fatal("restricted track")
		}
	}
}
