package main

import (
	"context"
	"io"
	"os"
	"sync/atomic"
	"time"
)

// A bounded, unlinked file in tmpfs doubles as the replay buffer for seeking.
// Only written bytes are exposed to fdsrc. The downloader belongs to the track,
// not the decoder (a backward seek replaces only the reader).
type spool struct {
	file   *os.File
	ready  chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
	n      atomic.Int64
	err    error
}

func canStream() bool { _, err := os.Stat(quasarDir + "/maind"); return err == nil }
func (s *spool) Write(b []byte) (int, error) {
	n, e := s.file.Write(b)
	if n > 0 && s.n.Add(int64(n)) == int64(n) {
		close(s.ready)
	}
	return n, e
}
func (s *spool) pump(ctx context.Context, w *os.File) {
	defer w.Close()
	var pos int64
	for ctx.Err() == nil {
		if n := s.n.Load() - pos; n > 0 {
			if _, err := io.CopyN(w, io.NewSectionReader(s.file, pos, n), n); err != nil {
				return
			}
			pos += n
			continue
		}
		select {
		case <-s.done:
			if pos == s.n.Load() {
				return
			}
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Millisecond):
		}
	}
}
func (s *spool) decoder(ctx context.Context) (*pcmDecoder, error) {
	rd, wr, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	child, stop := context.WithCancel(ctx)
	go s.pump(child, wr)
	dec, err := primeDecoder(child, rd, false)
	rd.Close()
	if err == nil {
		dec.stopPump = stop
		return dec, nil
	}
	stop()
	// Some firmware builds do not ship fdsrc. Fall back only after completion.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		if s.err != nil {
			return nil, s.err
		}
		return openRecording(ctx, s.file)
	}
}
func (i cloudItem) open(ctx context.Context) (*pcmDecoder, error) {
	if i.stream == nil {
		return openRecording(ctx, i.file)
	}
	return i.stream.decoder(ctx)
}
func (i cloudItem) close() {
	if i.stream != nil {
		i.stream.cancel()
		<-i.stream.done
	}
	i.file.Close()
}
func (c *cloudClient) streamTrack(prep, lifetime context.Context, t cloudTrack) (cloudItem, error) {
	var item cloudItem
	err := c.formats(prep, t, func(raw string, hls bool) error {
		f, limit, err := audioTemp()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(lifetime, 90*time.Second)
		s := &spool{file: f, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{})}
		go func() {
			defer close(s.done)
			defer cancel()
			s.err = c.writeAudio(ctx, s, raw, hls, limit)
		}()
		select {
		case <-prep.Done():
			cancel()
			<-s.done
			f.Close()
			return prep.Err()
		case <-s.ready:
		case <-s.done:
			if s.err != nil {
				f.Close()
				return s.err
			}
		}
		item = cloudItem{file: f, stream: s, track: t}
		return nil
	})
	return item, err
}
