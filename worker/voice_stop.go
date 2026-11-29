package main

import (
	"bytes"
	"regexp"
	"strings"
	"time"
)

// Accept the final native ASR result of a voice turn. Quasar also issues
// player_pause.activation while listening to unrelated requests, and our own
// handoff sends TEXT_INPUT "пауза"; neither is a user stop by itself.
type voiceStop struct{ until time.Time }

var inputEvent = regexp.MustCompile(`\[directive_sequencer\.cpp:[0-9]+\] routeDirective \([^)]*\)(listen\.VOICE_INPUT|alice_request\.TEXT_INPUT) via AliceCapability(,|$)`)
var finalPhrase = regexp.MustCompile(`\[alice_state_machine\.cpp:[0-9]+\] onAliceStateChanged: (BUSY|SPEAKING), recognizedPhrase='([^']{1,256})'\s*$`)

func (v *voiceStop) consume(line []byte, now time.Time) bool {
	if bytes.Contains(line, []byte("] routeDirective ")) {
		if m := inputEvent.FindSubmatch(line); m != nil {
			if string(m[1]) == "listen.VOICE_INPUT" {
				v.until = now.Add(30 * time.Second)
			} else {
				v.until = time.Time{}
			}
		}
		return false
	}
	if !now.Before(v.until) || !bytes.Contains(line, []byte("recognizedPhrase='")) {
		return false
	}
	m := finalPhrase.FindSubmatch(line)
	if m == nil {
		return false
	}
	v.until = time.Time{}
	return isMusicStop(string(m[2]))
}

func isMusicStop(phrase string) bool {
	words := strings.FieldsFunc(strings.ToLower(phrase), func(r rune) bool {
		return strings.ContainsRune(" \t\r\n.,!?:;—", r)
	})
	// ASR may capture a stray first word before the repeated wake name.
	if len(words) > 2 && words[1] == "алиса" {
		words = words[2:]
	} else if len(words) > 0 && words[0] == "алиса" {
		words = words[1:]
	}
	text := " " + strings.Join(words, " ") + " "
	text = strings.TrimSpace(strings.ReplaceAll(text, " пожалуйста ", " "))
	switch text {
	case "стоп", "стоп стоп", "пауза", "на паузу", "поставь на паузу", "поставь музыку на паузу", "поставь песню на паузу", "поставь трек на паузу", "хватит играть", "остановись", "останови", "останови музыку", "останови песню", "останови трек", "останови воспроизведение", "выключи музыку", "выключи песню", "выключи трек":
		return true
	}
	return false
}
