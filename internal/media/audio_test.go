package media

import "testing"

func TestAudioParamsCompleteAndEqual(t *testing.T) {
	if (AudioParams{}).Complete() {
		t.Fatal("zero AudioParams reported complete")
	}
	aac := AudioParams{Codec: AAC, SampleRate: 48000, Channels: 2, Config: []byte{0x11, 0x90}}
	if !aac.Complete() {
		t.Fatal("valid AAC params reported incomplete")
	}
	if (AudioParams{Codec: AAC, SampleRate: 48000, Channels: 2}).Complete() {
		t.Fatal("AAC without Config reported complete")
	}
	opus := AudioParams{Codec: Opus, SampleRate: 48000, Channels: 2}
	if !opus.Complete() {
		t.Fatal("valid Opus params reported incomplete")
	}
	if aac.Equal(opus) {
		t.Fatal("AAC and Opus reported equal")
	}
	aac2 := AudioParams{Codec: AAC, SampleRate: 48000, Channels: 2, Config: []byte{0x11, 0x90}}
	if !aac.Equal(aac2) {
		t.Fatal("identical AAC params reported unequal")
	}
	if AAC.String() != "aac" || Opus.String() != "opus" || AudioNone.String() != "none" {
		t.Fatalf("unexpected codec names: %q %q %q", AAC, Opus, AudioNone)
	}
}
