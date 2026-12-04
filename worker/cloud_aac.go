package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
)

// Mini 2 decodes ADTS, but its qtdemux can emit EOS without audio for the
// fragmented MP4 used by SoundCloud. Keep the compressed AAC frames intact.
type cloudAAC struct {
	header *aac.ADTSHeader
	trex   *mp4.TrexBox
}

var errCloudAAC = errors.New("неподдерживаемая структура AAC SoundCloud")

func (a *cloudAAC) unpack(data []byte, w io.Writer) error {
	var fragment *mp4.MoofBox
	init, media := false, false
	for pos := 0; pos < len(data); {
		if len(data)-pos < 8 {
			return errCloudAAC
		}
		size := int64(binary.BigEndian.Uint32(data[pos:]))
		if size < 8 || size > int64(len(data)-pos) {
			return errCloudAAC
		}
		boxData := data[pos : pos+int(size)]
		switch string(boxData[4:8]) {
		case "moov", "moof":
			if size > 256<<10 {
				return errCloudAAC
			}
			box, err := mp4.DecodeBoxSR(uint64(pos), bits.NewFixedSliceReader(boxData))
			if err != nil {
				return errCloudAAC
			}
			switch b := box.(type) {
			case *mp4.MoovBox:
				if b.Trak == nil || len(b.Traks) != 1 || b.Mvex == nil || b.Mvex.Trex == nil || b.Trak.Mdia == nil || b.Trak.Mdia.Minf == nil || b.Trak.Mdia.Minf.Stbl == nil {
					return errCloudAAC
				}
				sd := b.Trak.Mdia.Minf.Stbl.Stsd
				if sd == nil || sd.SampleCount != 1 || sd.Mp4a == nil || sd.Mp4a.Sinf != nil || sd.Mp4a.Esds == nil {
					return errCloudAAC
				}
				dc := sd.Mp4a.Esds.DecConfigDescriptor
				if dc == nil || dc.DecSpecificInfo == nil {
					return errCloudAAC
				}
				cfg, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(dc.DecSpecificInfo.DecConfig))
				if err != nil || cfg.ChannelConfiguration < 1 || cfg.ChannelConfiguration > 7 {
					return errCloudAAC
				}
				a.header, err = aac.NewADTSHeader(cfg.SamplingFrequency, cfg.ChannelConfiguration, cfg.ObjectType, 0)
				if err != nil {
					return errCloudAAC
				}
				a.trex = b.Mvex.Trex
				init = true
			case *mp4.MoofBox:
				if fragment != nil || a.header == nil || len(b.Trafs) != 1 || b.Traf.Tfhd == nil || b.Traf.Tfhd.TrackID != a.trex.TrackID || b.Traf.Tfhd.HasBaseDataOffset() || b.Traf.Senc != nil || b.Traf.UUIDSenc != nil || b.Traf.Saiz != nil || b.Traf.Saio != nil {
					return errCloudAAC
				}
				fragment = b
			}
		case "mdat":
			if fragment == nil || len(fragment.Traf.Truns) == 0 {
				return errCloudAAC
			}
			start := int64(pos + 8)
			off := start
			for _, run := range fragment.Traf.Truns {
				if run.HasDataOffset() {
					off = int64(fragment.StartPos) + int64(run.DataOffset)
				}
				run.AddSampleDefaultValues(fragment.Traf.Tfhd, a.trex)
				for _, sample := range run.Samples {
					end := off + int64(sample.Size)
					if off < start || end > int64(pos)+size || sample.Size == 0 || sample.Size > 8191-7 {
						return errCloudAAC
					}
					a.header.PayloadLength = uint16(sample.Size)
					if _, err := w.Write(a.header.Encode()); err != nil {
						return err
					}
					if _, err := w.Write(data[off:end]); err != nil {
						return err
					}
					off = end
					media = true
				}
			}
			fragment = nil
		}
		pos += int(size)
	}
	if fragment != nil || (!init && !media) {
		return errCloudAAC
	}
	return nil
}
