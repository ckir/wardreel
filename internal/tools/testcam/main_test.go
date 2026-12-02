package main

import "testing"

func TestParsePTSReadsOneTimePerLine(t *testing.T) {
	got, err := parsePTS("0\r\n27000,\n9000\n\n18000\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{0, 27000, 9000, 18000}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestParsePTSRefusesWhatIsNotATime(t *testing.T) {
	for _, in := range []string{"", "\n\n", "0\nN/A\n"} {
		if _, err := parsePTS(in); err == nil {
			t.Errorf("%q: no error", in)
		}
	}
}
