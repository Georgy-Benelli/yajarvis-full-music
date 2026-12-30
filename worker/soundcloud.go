package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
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
	ID                             int64
	Title, Access, Policy, Sharing string
	Duration                       int64
	Streamable                     *bool
	User                           struct{ Username string }
	Publisher                      struct{ Artist string } `json:"publisher_metadata"`
	Authorization                  string                  `json:"track_authorization"`
	Media                          struct{ Transcodings []cloudFormat }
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

// stream returns a short-lived CDN address of a complete recording.
func (c *cloudClient) stream(ctx context.Context, track cloudTrack) (string, bool, error) {
	for _, protocol := range []string{"progressive", "hls"} {
		for _, f := range track.Media.Transcodings {
			if f.Snipped || f.Format.Protocol != protocol || !cloudURL(f.URL) {
				continue
			}
			u, _ := url.Parse(f.URL)
			if u.Hostname() != "api-v2.soundcloud.com" {
				continue
			}
			v := u.Query()
			v.Set("client_id", c.webID)
			if track.Authorization != "" {
				v.Set("track_authorization", track.Authorization)
			}
			u.RawQuery = v.Encode()
			reply, e := c.get(ctx, u.String(), 64<<10)
			if e != nil {
				continue
			}
			var result struct{ URL string }
			if json.Unmarshal(reply, &result) == nil && cloudURL(result.URL) {
				return result.URL, protocol == "hls", nil
			}
		}
	}
	return "", false, errors.New("подходящая полная запись не найдена")
}
func (c *cloudClient) search(ctx context.Context, q string) (cloudTrack, string, bool, error) {
	if e := c.session(ctx); e != nil {
		return cloudTrack{}, "", false, e
	}
	params := url.Values{"q": {q}, "client_id": {c.webID}, "limit": {"12"}}
	b, e := c.get(ctx, "https://api-v2.soundcloud.com/search/tracks?"+params.Encode(), 2<<20)
	if e != nil {
		c.webID = ""
		return cloudTrack{}, "", false, e
	}
	var data struct{ Collection []cloudTrack }
	if json.Unmarshal(b, &data) != nil {
		return cloudTrack{}, "", false, errors.New("некорректный ответ поиска")
	}
	slices.SortStableFunc(data.Collection, func(a, b cloudTrack) int { return b.score(q) - a.score(q) })
	for _, track := range data.Collection {
		if !track.playable() || track.score(q) <= 0 {
			continue
		}
		if raw, hls, e := c.stream(ctx, track); e == nil {
			return track, raw, hls, nil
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
func (c *cloudClient) audio(ctx context.Context, raw string, hls bool) (*os.File, error) {
	parts := []string{raw}
	fragmented := false
	var aacStream cloudAAC
	if hls {
		b, e := c.get(ctx, raw, 512<<10)
		if e != nil {
			return nil, e
		}
		fragmented = bytes.Contains(b, []byte("#EXT-X-MAP:"))
		parts, e = cloudSegments(raw, b)
		if e != nil {
			return nil, e
		}
	}
	var space syscall.Statfs_t
	if err := syscall.Statfs(os.TempDir(), &space); err != nil {
		return nil, err
	}
	remaining := min(int64(32<<20), int64(space.Bavail)*int64(space.Bsize)-(12<<20))
	f, e := os.CreateTemp("", "fk-soundcloud-*.audio")
	if e != nil {
		return nil, e
	}
	if e = os.Remove(f.Name()); e != nil {
		f.Close()
		return nil, e
	}
	for _, part := range parts {
		if remaining <= 0 {
			e = errors.New("недостаточно места для записи")
			break
		}
		start, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			e = err
			break
		}
		var n int64
		for attempt := 0; attempt < 2; attempt++ {
			if attempt > 0 {
				if ctx.Err() != nil {
					break
				}
				if err = f.Truncate(start); err != nil {
					e = err
					break
				}
				if _, err = f.Seek(start, io.SeekStart); err != nil {
					e = err
					break
				}
			}
			if fragmented {
				var segment bytes.Buffer
				_, e = c.copyAudioPart(ctx, part, &segment, min(remaining, 4<<20))
				if e == nil {
					var frames bytes.Buffer
					e = aacStream.unpack(segment.Bytes(), &frames)
					if e == nil && int64(frames.Len()) > remaining {
						e = errors.New("недостаточно места для записи")
					}
					if e == nil {
						n, e = frames.WriteTo(f)
					}
				}
			} else {
				n, e = c.copyAudioPart(ctx, part, f, remaining)
			}
			if e == nil {
				break
			}
		}
		if e != nil {
			break
		}
		remaining -= n
	}
	if e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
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
		return 0, errors.New("аудио больше доступного места")
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil || n == 0 || (resp.ContentLength >= 0 && resp.ContentLength != n) {
		return n, fmt.Errorf("неполный сегмент с %s (%d байт)", req.URL.Hostname(), n)
	}
	if n > limit {
		return n, errors.New("аудио больше доступного места")
	}
	return n, nil
}
