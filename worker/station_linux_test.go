package main

import (
	"context"
	"net/http"
	"os"
	"sort"
	"testing"
	"time"
)

// Opt-in test on a station. Decode into a pipe without sending commands or
// writing to the mixer, microphone, indicator or current playback.
func TestStationAssets(t *testing.T) {
	if os.Getenv("FULL_MUSIC_STATION_TEST") != "1" {
		t.Skip("requires Mini 2 and public catalogue")
	}
	r := openRing("/sys/class/leds")
	if len(r.channels) == 0 || !fullMusicEnabled() {
		t.Fatal("RGB ring or playback helper unavailable")
	}
	b, err := os.ReadFile("/etc/asound.conf")
	if err != nil {
		t.Fatal(err)
	}
	mix, err := parsePlaybackMix(string(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ring segments=%d; mixer=%s; player=%s stock_mixer_running=%t", len(r.channels)/3, mix.pcm, nativeTrack().state, mix.stockPlayerRunning())
	ctx, stop := context.WithTimeout(context.Background(), 45*time.Second)
	defer stop()
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var index indexStore
	ix, err := index.update(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("public recordings=%d", len(*ix))
	ids := make([]string, 0, len(*ix))
	for id := range *ix {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	f, err := downloadRecording(ctx, client, (*ix)[ids[0]])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := openRecording(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	d.close()
	t.Log("decoded 250 ms of public audio")
}
