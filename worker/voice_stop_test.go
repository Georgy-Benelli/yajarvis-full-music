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

func TestJarvisStop(t *testing.T) {
	for line, want := range map[string]bool{
		"2026/12/30 13:55:01 команды: распознаватель услышал «стоп» (0.56; разговор=false, музыка=true, пауза=false)": true,
		"2026/12/30 13:55:01 Джарвис: разговор прерван (голосовая команда «стоп»)":                                    true,
		"2026/12/30 13:55:01 Джарвис: остановлен до начала разговора (сказали «стоп»)":                                true,
		"2026/12/30 13:55:01 Джарвис: ответ «команды: распознаватель услышал «стоп»»":                                 false,
		"2026/12/30 13:55:01 команды: распознаватель услышал «громче» (0.56; разговор=false)":                         false,
		"2026/12/30 13:55:01 команды: пропустил «стоп» с низкой уверенностью (0.31)":                                  false,
		"2026/12/30 13:55:01 Джарвис: разговор прерван (Алиса заговорила)":                                            false,
	} {
		if jarvisStopLine.MatchString(line) != want {
			t.Fatal(line)
		}
	}
}
