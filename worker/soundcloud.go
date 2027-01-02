package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"yajarvis.local/full-music/worker/internal/musicmatch"
)

// Use only the public listener catalogue; do not accept user-supplied URLs,
// follow off-site redirects or log CDN URLs (they may contain signatures).
type cloudClient struct {
	http  *http.Client
	webID string
}

func cloudURL(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	h := u.Hostname()
	return h == "soundcloud.com" || h == "api-v2.soundcloud.com" || strings.HasSuffix(h, ".sndcdn.com") || strings.HasSuffix(h, ".soundcloud.cloud")
}
func newCloudClient() *cloudClient {
	return &cloudClient{http: &http.Client{Transport: cloudTransport(), Timeout: 12 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 4 || !cloudURL(r.URL.String()) {
			return errors.New("неподдерживаемый адрес потока")
		}
		return nil
	}}}
}
func (c *cloudClient) get(ctx context.Context, raw string, limit int64) ([]byte, error) {
	if !cloudURL(raw) {
		return nil, errors.New("неподдерживаемый адрес SoundCloud")
	}
	req, e := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if e != nil {
		return nil, errors.New("ошибка адреса SoundCloud")
	}
	resp, e := c.http.Do(req)
	if e != nil {
		return nil, fmt.Errorf("нет связи с %s", req.URL.Hostname())
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: HTTP %d", req.URL.Hostname(), resp.StatusCode)
	}
	return readAllLimited(resp.Body, limit)
}

var errSearchJSON = errors.New("некорректный ответ поиска")
var cloudScripts = regexp.MustCompile(`<script[^>]*\bsrc=["'](https://[^"']+\.js)["']`)
var browserClient = regexp.MustCompile(`(?:client_id|clientId)\s*[:=]\s*["']([a-zA-Z0-9]{32})["']`)

func (c *cloudClient) session(ctx context.Context) error {
	if c.webID != "" {
		return nil
	}
	b, e := c.get(ctx, "https://soundcloud.com/", 2<<20)
	if e != nil {
		return e
	}
	scripts := cloudScripts.FindAllSubmatch(b, 64)
	for i := len(scripts) - 1; i >= max(0, len(scripts)-8); i-- {
		script, e := c.get(ctx, string(scripts[i][1]), 4<<20)
		if e != nil {
			continue
		}
		if m := browserClient.FindSubmatch(script); m != nil {
			c.webID = string(m[1])
			return nil
		}
	}
	return errors.New("публичный каталог SoundCloud недоступен")
}

type cloudFormat struct {
	URL     string
	Snipped bool
	Format  struct {
		Protocol string
		MIME     string `json:"mime_type"`
	}
}
type cloudTrack struct {
	Artwork                        string `json:"artwork_url"`
	ID                             int64
	Title, Access, Policy, Sharing string
	Duration                       int64
	Streamable                     *bool
	User                           struct{ Username string }
	Publisher                      struct {
		Artist      string
		RemixArtist string `json:"remix_artist"`
	} `json:"publisher_metadata"`
	Genre         string
	Tags          string `json:"tag_list"`
	Authorization string `json:"track_authorization"`
	Media         struct{ Transcodings []cloudFormat }
}

func (t cloudTrack) artist() string {
	if t.Publisher.Artist != "" {
		return t.Publisher.Artist
	}
	return t.User.Username
}
func (t cloudTrack) score(q string) int {
	return musicmatch.Score(q, musicmatch.Candidate{Title: t.Title, Artist: t.artist()})
}
func (t cloudTrack) playable() bool {
	return t.Title != "" && t.Duration >= 1000 && t.Duration <= 1200000 && t.Sharing != "private" && t.Access != "preview" && t.Access != "blocked" && t.Policy != "SNIP" && t.Policy != "BLOCK" && (t.Streamable == nil || *t.Streamable)
}

// open: есть поток без шифрования.
func (t cloudTrack) open() bool {
	for _, f := range t.Media.Transcodings {
		if !f.Snipped && (f.Format.Protocol == "progressive" || f.Format.Protocol == "hls") {
			return true
		}
	}
	return false
}

// Resolve just before use. A valid URL does not imply the media CDN works.
func (c *cloudClient) formats(ctx context.Context, track cloudTrack, accept func(string, bool) error) error {
	var last error
	if !track.playable() {
		return errors.New("запись недоступна")
	}
	for _, protocol := range []string{"progressive", "hls"} {
		for _, f := range track.Media.Transcodings {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if f.Snipped || f.Format.Protocol != protocol || !cloudURL(f.URL) {
				continue
			}
			u, _ := url.Parse(f.URL)
			if u.Hostname() != "api-v2.soundcloud.com" {
				continue
			}
			v := u.Query()
			if track.Authorization != "" {
				v.Set("track_authorization", track.Authorization)
			}
			u.RawQuery = v.Encode()
			var link struct{ URL string }
			if e := c.api(ctx, u.String(), &link); e != nil {
				last = e
				continue
			}
			if !cloudURL(link.URL) {
				continue
			}
			if last = accept(link.URL, protocol == "hls"); last == nil {
				return nil
			}
		}
	}
	if last != nil {
		return last
	}
	return errors.New("подходящая полная запись не найдена")
}

func (c *cloudClient) download(ctx context.Context, t cloudTrack) (cloudItem, error) {
	item := cloudItem{track: t}
	err := c.formats(ctx, t, func(raw string, hls bool) error {
		var e error
		item.file, e = c.audio(ctx, raw, hls)
		return e
	})
	return item, err
}

func (c *cloudClient) search(ctx context.Context, q string) (cloudTrack, string, bool, error) {
	tracks, err := c.candidates(ctx, q)
	if err != nil {
		return cloudTrack{}, "", false, err
	}
	for _, t := range tracks {
		var address string
		var hls bool
		if c.formats(ctx, t, func(u string, h bool) error { address, hls = u, h; return nil }) == nil {
			return t, address, hls, nil
		}
	}
	return cloudTrack{}, "", false, errors.New("подходящая полная запись не найдена")
}

// SoundCloud public VOD playlists use separate AAC/MP3 media fragments.
// Reject unsupported encryption, ranges and live or unbounded playlists.
func cloudSegments(base string, b []byte) ([]string, error) {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "#EXTM3U" || !strings.Contains(string(b), "#EXT-X-ENDLIST") {
		return nil, errors.New("неподдерживаемый плейлист SoundCloud")
	}
	var parts []string
	u, _ := url.Parse(base)
	for _, line := range lines {
		l := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(l, "#EXT-X-KEY:") && l != "#EXT-X-KEY:METHOD=NONE", strings.HasPrefix(l, "#EXT-X-BYTERANGE"), strings.HasPrefix(l, "#EXT-X-STREAM-INF"):
			return nil, errors.New("неподдерживаемый формат потока SoundCloud")
		case strings.HasPrefix(l, "#EXT-X-MAP:"):
			_, tail, ok := strings.Cut(l, `URI="`)
			if !ok || strings.Contains(l, "BYTERANGE") {
				return nil, errors.New("неподдерживаемый заголовок потока")
			}
			l, _, ok = strings.Cut(tail, `"`)
			if !ok {
				return nil, errors.New("ошибка заголовка потока")
			}
		case l == "" || strings.HasPrefix(l, "#"):
			continue
		}
		ref, e := u.Parse(l)
		if e != nil || !cloudURL(ref.String()) || len(parts) >= 600 {
			return nil, errors.New("ошибка адреса сегмента")
		}
		parts = append(parts, ref.String())
	}
	if len(parts) == 0 {
		return nil, errors.New("пустой поток")
	}
	return parts, nil
}
func audioTemp() (*os.File, int64, error) {
	var space syscall.Statfs_t
	if err := syscall.Statfs(os.TempDir(), &space); err != nil {
		return nil, 0, err
	}
	remaining := min(int64(32<<20), int64(space.Bavail)*int64(space.Bsize)-(12<<20))
	f, e := os.CreateTemp("", "fk-soundcloud-*.audio")
	if e != nil {
		return nil, 0, e
	}
	if e = os.Remove(f.Name()); e != nil {
		f.Close()
		return nil, 0, e
	}
	if remaining <= 0 {
		f.Close()
		return nil, 0, errPartSize
	}
	return f, remaining, nil
}
func (c *cloudClient) writeAudio(ctx context.Context, w io.Writer, raw string, hls bool, limit int64) error {
	parts := []string{raw}
	fragmented := false

	if hls {
		b, e := c.get(ctx, raw, 512<<10)
		if e != nil {
			return e
		}
		fragmented = bytes.Contains(b, []byte("#EXT-X-MAP:"))
		parts, e = cloudSegments(raw, b)
		if e != nil {
			return e
		}
	}

	if hls {
		return c.writeSegments(ctx, w, parts, limit, fragmented)
	}
	_, err := c.copyAudioPart(ctx, raw, w, limit)
	return err
}
func (c *cloudClient) audio(ctx context.Context, raw string, hls bool) (*os.File, error) {

	for attempt := 0; ; attempt++ {
		f, limit, e := audioTemp()
		if e != nil {
			return nil, e
		}
		e = c.writeAudio(ctx, f, raw, hls, limit)
		if e == nil {
			return f, nil
		}
		f.Close()
		if hls || attempt > 0 || ctx.Err() != nil {
			return nil, e
		}
	}
}
func (c *cloudClient) copyAudioPart(ctx context.Context, part string, w io.Writer, limit int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", part, nil)
	if err != nil {
		return 0, errors.New("ошибка адреса аудио")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("нет соединения с %s", req.URL.Hostname())
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		return 0, fmt.Errorf("аудиосервер %s: HTTP %d", req.URL.Hostname(), resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return 0, errPartSize
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil || n == 0 || (resp.ContentLength >= 0 && resp.ContentLength != n) {
		return n, fmt.Errorf("неполный сегмент с %s (%d байт)", req.URL.Hostname(), n)
	}
	if n > limit {
		return n, errPartSize
	}
	return n, nil
}

// Download two adjacent segments at a time. Decode in playlist order, including
// the initialization fragment. A slow or broken request cannot grow a backlog.
func (c *cloudClient) writeSegments(parent context.Context, f io.Writer, parts []string, left int64, fragmented bool) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	type result struct {
		bytes.Buffer
		err error
	}
	fetch := func(part string, limit int64) <-chan *result {
		ch := make(chan *result, 1)
		go func() {
			r := new(result)
			for attempt := 0; attempt < 2; attempt++ {
				r.Reset()
				_, r.err = c.copyAudioPart(ctx, part, &r.Buffer, min(limit, 4<<20))
				if r.err == nil || ctx.Err() != nil || errors.Is(r.err, errPartSize) {
					break
				}
			}
			ch <- r
		}()
		return ch
	}
	var decoder cloudAAC
	if left <= 0 {
		return errPartSize
	}
	next := fetch(parts[0], left)
	for i, part := range parts {
		current := next
		if i+1 < len(parts) {
			next = fetch(parts[i+1], left)
		}
		r := <-current
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !fragmented && errors.Is(r.err, errPartSize) && left > 4<<20 {
			n, e := c.copyAudioPart(ctx, part, f, left)
			if e != nil {
				return e
			}
			left -= n
			continue
		}
		if r.err != nil {
			return r.err
		}
		data := r.Bytes()
		if fragmented {
			var frames bytes.Buffer
			if e := decoder.unpack(data, &frames); e != nil {
				return e
			}
			data = frames.Bytes()
		}
		if int64(len(data)) > left {
			return errPartSize
		}
		n, e := f.Write(data)
		if e != nil {
			return e
		}
		left -= int64(n)
	}
	return nil
}

var errPartSize = errors.New("аудио больше доступного места")
