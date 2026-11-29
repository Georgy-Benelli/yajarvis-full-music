package main

import (
	"testing"
	"time"
)

const voiceInput = "[directive_sequencer.cpp:758] routeDirective (req)listen.VOICE_INPUT via AliceCapability, vins=example"
const textInput = "[directive_sequencer.cpp:758] routeDirective (req)alice_request.TEXT_INPUT via AliceCapability, vins=example"
const pauseActivation = "[directive_sequencer.cpp:758] routeDirective (req)player_pause.activation via LegacyPlayerDirectiveHandler, vins=example"

func aliceResult(state, phrase string) string {
	return "[alice_state_machine.cpp:416] onAliceStateChanged: " + state + ", recognizedPhrase='" + phrase + "'"
}

func TestAliceVoiceStop(t *testing.T) {
	now := time.Now()
	for _, p := range []string{"останови музыку", "Алиса, стоп!", "эй Алиса стоп", "поставь музыку на паузу, пожалуйста"} {
		var v voiceTurn
		for _, l := range []string{voiceInput, aliceResult("LISTENING", "стоп"), pauseActivation} {
			if isMusicStop(v.phrase([]byte(l), now)) {
				t.Fatal("partial activation interrupted music")
			}
		}
		if !isMusicStop(v.phrase([]byte(aliceResult("BUSY", p)), now)) {
			t.Fatalf("missed %q", p)
		}
		if isMusicStop(v.phrase([]byte(aliceResult("SPEAKING", p)), now)) {
			t.Fatal("double stop")
		}
	}
}
func TestOwnPauseAndUnrelatedVoiceLeaveRecordingAlone(t *testing.T) {
	now := time.Now()
	for _, lines := range [][]string{
		{voiceInput, textInput, aliceResult("BUSY", "пауза")},
		{aliceResult("BUSY", "стоп")},
		{voiceInput, aliceResult("BUSY", "не выключи музыку")},
		{voiceInput, aliceResult("BUSY", "включи песню про стоп"), pauseActivation},
		{voiceInput, pauseActivation},
	} {
		var v voiceTurn
		for _, l := range lines {
			if isMusicStop(v.phrase([]byte(l), now)) {
				t.Fatalf("unexpected stop for %v", lines)
			}
		}
	}
	var v voiceTurn
	v.phrase([]byte(voiceInput), now)
	if isMusicStop(v.phrase([]byte(aliceResult("BUSY", "стоп")), now.Add(time.Minute))) {
		t.Fatal("stale voice turn")
	}
}
