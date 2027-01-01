package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

// The SDK process closes stdin on disable/uninstall. Workers also receive
// cancellation on EOF after an unexpected parent exit.
type task struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (t *task) set(parent context.Context, on bool, run func(context.Context)) {
	if on == (t.cancel != nil) {
		return
	}
	if !on {
		t.cancel()
		<-t.done
		t.cancel = nil
		return
	}
	ctx, cancel := context.WithCancel(parent)
	t.cancel, t.done = cancel, make(chan struct{})
	go func() { defer close(t.done); run(ctx) }()
}

func tailAtEnd(path string) logCursor {
	info, err := os.Stat(path)
	if err != nil {
		return logCursor{}
	}
	return logCursor{info: info, offset: info.Size()}
}

const aliceLog = "/data/quasar/daemons_logs/maind.log"
const jarvisLog = "/tmp/jarvisd/jarvisd.log"

type activity struct {
	yieldUntil  atomic.Int64
	interrupted atomic.Uint64
	seekTarget  atomic.Pointer[atomic.Int64]
}

func (a *activity) watch(ctx context.Context) {
	alice, jarvis := tailAtEnd(aliceLog), tailAtEnd(jarvisLog)
	var voice voiceTurn
	var targetAtInput *atomic.Int64
	for waitFor(ctx, 200*time.Millisecond) {
		alice.read(aliceLog, func(line []byte) {
			// Never store a transcript. Ignore our own TEXT_INPUT pause.
			if bytes.Contains(line, []byte("onPhraseSpotted")) && bytes.Contains(line, []byte("alice_capability")) ||
				bytes.Contains(line, []byte("listen.VOICE_INPUT via")) {
				a.yieldUntil.Store(time.Now().Add(8 * time.Second).UnixNano())
			}
			if bytes.Contains(line, []byte("listen.VOICE_INPUT via")) {
				targetAtInput = a.seekTarget.Load()
			}
			phrase := voice.phrase(line, time.Now())
			if phrase != "" && targetAtInput != nil && targetAtInput == a.seekTarget.Load() {
				if delta := relativeSeek(phrase); delta != 0 {
					targetAtInput.Add(int64(delta))
				}
			}
			if (phrase != "" && isMusicStop(phrase)) || bytes.HasSuffix(line, []byte("Command phrase spotted: стоп")) ||
				bytes.HasSuffix(line, []byte("Command phrase spotted: пауза")) ||
				bytes.Contains(line, []byte("Toggle play/pause")) {
				a.interrupted.Add(1)
			}
		})
		jarvis.read(jarvisLog, func(line []byte) {
			if bytes.Contains(line, []byte("Джарвис: активация (")) {
				a.yieldUntil.Store(time.Now().Add(8 * time.Second).UnixNano())
			}
			if jarvisStopLine.Match(line) {
				a.interrupted.Add(1)
			}
		})
	}
}

func main() {
	log.SetFlags(0)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	var art nativeArtwork
	var a activity
	var lights, music, observer, cloud task

	configs := make(chan [3]bool)
	go func() {
		defer close(configs)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			var l, m, sc bool
			if n, err := fmt.Sscan(scanner.Text(), &l, &m, &sc); err != nil || n != 3 {
				return
			}
			select {
			case configs <- [3]bool{l, m, sc}:
			case <-ctx.Done():
				return
			}
		}
	}()
	log.Print("full-music: worker ready")
	for {
		select {
		case opts, ok := <-configs:
			if !ok {
				cancel()
				break
			}
			observer.set(ctx, opts[0] || opts[1] || opts[2], a.watch)
			cloud.set(ctx, opts[2], func(c context.Context) { runCloud(c, &a) })
			lights.set(ctx, opts[0], func(c context.Context) { runLights(c, &art, &a) })
			music.set(ctx, opts[1] && fullMusicEnabled(), func(c context.Context) { runFullMusic(c, &art, &a) })
			continue
		case <-ctx.Done():
		}
		break
	}
	cloud.set(ctx, false, nil)
	lights.set(ctx, false, nil)
	music.set(ctx, false, nil)
	observer.set(ctx, false, nil)
}
