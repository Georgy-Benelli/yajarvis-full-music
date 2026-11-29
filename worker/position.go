package main

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"strconv"
	"time"
)

// Read only the tail and only consume the timestamp, numeric track ID and
// playhead of a pause issued during this handoff. Never log the vendor log.
var pauseLine = regexp.MustCompile(`\[(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3})\][^\n]*?\[audio stream=([0-9]+) [^\]\n]*\] pause \(position `)

func latestPause(b []byte, since, until time.Time) (string, time.Duration) {
	lines := bytes.Split(b, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !bytes.Contains(line, []byte("] pause (position ")) {
			continue
		}
		m := pauseLine.FindSubmatch(line)
		if m == nil {
			continue
		}
		stamp, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), until.Location())
		if err != nil || stamp.Before(since.Truncate(time.Millisecond)) || stamp.After(until) {
			continue
		}
		// The stream and timestamp confirm the pause even when the playhead is stale.
		_, payload, _ := bytes.Cut(line, m[0])
		return string(m[2]), parsePlayhead(payload)
	}
	return "", 0
}

// A negative result leaves the handoff to use its elapsed-time estimate.
func parsePlayhead(payload []byte) time.Duration {
	position, rest, ok := bytes.Cut(payload, []byte(" updated "))
	if !ok {
		return -1
	}
	value, _, ok := bytes.Cut(rest, []byte(" ago)"))
	if !ok {
		return -1
	}
	ms, err := strconv.ParseInt(string(position), 10, 64)
	age, ageErr := time.ParseDuration(string(value))
	if err != nil || ageErr != nil || ms < 0 || ms > 20*60*1000 || age < 0 || age > 3*time.Second {
		return -1
	}
	return time.Duration(ms)*time.Millisecond + age
}

// ok confirms ownership of the pause; pos is usable only when nonnegative.
func loggedPausePosition(id string, requested time.Time) (time.Duration, bool) {
	now := time.Now()
	for _, path := range []string{"/data/quasar/daemons_logs/mediad.log", "/data/quasar/daemons_logs/mediad.log.1"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		stat, err := f.Stat()
		if err == nil && stat.Mode().IsRegular() {
			tail, _ := io.ReadAll(io.NewSectionReader(f, max(0, stat.Size()-64*1024), 64*1024))
			pausedID, pos := latestPause(tail, requested, now)
			f.Close()
			if pausedID != "" {
				return pos, pausedID == id
			}
		} else {
			f.Close()
		}
	}
	return 0, false
}

func handoffPosition(id string, observed, requested time.Time) (time.Duration, string) {
	if pos, ok := loggedPausePosition(id, requested); ok && pos >= 0 {
		return pos, "player"
	}
	return max(0, requested.Sub(observed)), "estimated"
}
