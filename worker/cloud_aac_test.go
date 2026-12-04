package main

import (
	"bytes"
	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"
	"testing"
)

func TestCloudAACFrames(t *testing.T) {
	init := mp4.CreateEmptyInit()
	tr := init.AddEmptyTrack(44100, "audio", "en")
	if err := tr.SetAACDescriptor(aac.AAClc, 44100); err != nil {
		t.Fatal(err)
	}
	var seg, out bytes.Buffer
	if err := init.Encode(&seg); err != nil {
		t.Fatal(err)
	}
	var reader cloudAAC
	if err := reader.unpack(seg.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	seg.Reset()
	frag, err := mp4.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte{1, 2, 3, 4, 5}
	if err = frag.AddFullSampleToTrack(mp4.FullSample{Sample: mp4.Sample{Dur: 1024, Size: uint32(len(data))}, Data: data}, 1); err != nil {
		t.Fatal(err)
	}
	if err = frag.Encode(&seg); err != nil {
		t.Fatal(err)
	}
	if err = reader.unpack(seg.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	header, _, err := aac.DecodeADTSHeader(&out)
	if err != nil || header.Frequency() != 44100 || int(header.PayloadLength) != len(data) || !bytes.Equal(out.Bytes(), data) {
		t.Fatal(header, err)
	}
	if reader.unpack(seg.Bytes()[:seg.Len()-1], &out) == nil {
		t.Fatal("accepted truncated fragment")
	}
}
