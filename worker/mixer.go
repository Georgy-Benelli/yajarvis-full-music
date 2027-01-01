package main

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Use the firmware speaker mixer; never attach to a segment just because it
// has a plausible buffer size. ALSA places the mixing sums at ipc_key+1.
type playbackMix struct {
	key int
	pcm string
}

var keyField = regexp.MustCompile(`(?m)^\s*ipc_key\s+(\d+)\b`)
var hwField = regexp.MustCompile(`(?:slave\.)?pcm\s+"hw:(\d+),(\d+)(?:,(\d+))?"`)
var mixerBlock = regexp.MustCompile(`(?m)^\s*pcm\.(?:dmix_spk|dmixer)\s*\{`)

func parsePlaybackMix(text string) (playbackMix, error) {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i], _, _ = strings.Cut(l, "#")
	}
	text = strings.Join(lines, "\n")
	for _, loc := range mixerBlock.FindAllStringIndex(text, -1) {
		block := text[loc[1]:]
		depth := 1
		end := 0
		for ; end < len(block); end++ {
			if block[end] == '{' {
				depth++
			}
			if block[end] == '}' {
				depth--
				if depth == 0 {
					break
				}
			}
		}
		if depth != 0 {
			continue
		}
		block = block[:end]
		k := keyField.FindStringSubmatch(block)
		h := hwField.FindStringSubmatch(block)
		if len(k) == 0 || len(h) == 0 {
			continue
		}
		key, err := strconv.Atoi(k[1])
		if err != nil || key < 1 || key >= 1<<30 {
			continue
		}
		sub := h[3]
		if sub == "" {
			sub = "0"
		}
		return playbackMix{key + 1, fmt.Sprintf("/proc/asound/card%s/pcm%sp/sub%s/", h[1], h[2], sub)}, nil
	}
	return playbackMix{}, fmt.Errorf("unsupported ALSA playback mixer")
}
func (m playbackMix) stockPlayerRunning() bool {
	status, err := os.ReadFile(m.pcm + "status")
	if err != nil || !bytes.HasPrefix(status, []byte("state: RUNNING\n")) {
		return false
	}
	data, err := os.ReadFile("/proc/sysvipc/shm")
	if err != nil {
		return false
	}
	pid := mixerCreator(data, m.key)
	if pid <= 0 {
		return false
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	return err == nil && strings.HasSuffix(exe, "/quasar/maind")
}

func mixerCreator(table []byte, key int) int {
	for _, line := range strings.Split(string(table), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 7 || fields[0] != strconv.Itoa(key) {
			continue
		}
		// nattch counts attachments, including multiple mappings by the same client.
		attached, err := strconv.Atoi(fields[6])
		if err != nil || attached <= 0 {
			return 0
		}
		pid, _ := strconv.Atoi(fields[4])
		return pid
	}
	return 0
}
