package segment

import (
	"bytes"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"

	"github.com/ckir/wardreel/internal/media"
)

func TestWriterWithAudioRebuildsByteForByteIdenticalIndex(t *testing.T) {
	asc, err := (mpeg4audio.AudioSpecificConfig{
		Type:          mpeg4audio.ObjectTypeAACLC,
		SampleRate:    48000,
		ChannelConfig: 2,
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		ap      media.AudioParams
		payload []byte
		step    int64
	}{
		{
			name:    "aac",
			ap:      media.AudioParams{Codec: media.AAC, SampleRate: 48000, Channels: 2, Config: asc},
			payload: []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c},
			step:    1024,
		},
		{
			name:    "opus",
			ap:      media.AudioParams{Codec: media.Opus, SampleRate: 48000, Channels: 2},
			payload: []byte{0xf8, 0xff, 0xfe},
			step:    960,
		},
	}
	vp := testParams(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var closed Info
			base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			w := &Writer{
				Dir:     t.TempDir(),
				Camera:  "cam1",
				MaxLen:  10 * time.Second,
				Wall:    func(a time.Duration) time.Time { return base.Add(a) },
				OnClose: func(i Info) { closed = i },
			}
			for g := 0; g < 3; g++ {
				dts0 := int64(g) * media.ClockRate
				arr0 := time.Duration(g) * time.Second
				units := []media.Unit{
					{Arrival: arr0, PTS: dts0, DTS: dts0, NALUs: [][]byte{{0x65, 1, 2, 3}}, Keyframe: true},
					{Arrival: arr0 + 100*time.Millisecond, PTS: dts0 + 9000, DTS: dts0 + 9000, NALUs: [][]byte{{0x41, 4, 5, 6}}},
				}
				var audio []media.AudioUnit
				for k := 0; k < 5; k++ {
					pts := int64(g*5+k) * tc.step
					audio = append(audio, media.AudioUnit{
						Arrival: arr0 + time.Duration(k*20)*time.Millisecond,
						PTS:     pts,
						Payload: tc.payload,
					})
				}
				if err := w.WriteGOPWithAudio(vp, tc.ap, units, audio, dts0+media.ClockRate, g < 2); err != nil {
					t.Fatalf("group %d: %v", g, err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if closed.Damaged || closed.Record == nil {
				t.Fatalf("closed = %+v", closed)
			}
			normal, err := BuildIndex(closed.Record, 0)
			if err != nil {
				t.Fatalf("BuildIndex(normal): %v", err)
			}
			c, err := Classify(closed.Path)
			if err != nil || c.Class != ClassOpen {
				t.Fatalf("Classify(open) = %+v, %v; want ClassOpen", c, err)
			}
			rebuilt, err := BuildIndex(c.Record, 0)
			if err != nil {
				t.Fatalf("BuildIndex(rebuilt): %v", err)
			}
			if !bytes.Equal(normal, rebuilt) {
				t.Fatalf("rebuilt index (%d bytes) differs from normal index (%d bytes)", len(rebuilt), len(normal))
			}
			if err := Finalise(closed.Path, closed.Record); err != nil {
				t.Fatalf("Finalise: %v", err)
			}
			c2, err := Classify(closed.Path)
			if err != nil || c2.Class != ClassClosed {
				t.Fatalf("Classify(finalised) = %+v, %v; want ClassClosed", c2, err)
			}
		})
	}
}
