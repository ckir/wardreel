package segment

import (
	"os"
	"testing"
	"time"
)

// written records three groups into one file and returns the file's path,
// its bytes as written and the index a normal close builds.
func written(t *testing.T) (string, []byte, *Record, []byte) {
	t.Helper()
	w, infos := newWriter(t, time.Minute)
	info := recordOne(t, w, infos, 10, 10, 10)
	b, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := BuildIndex(info.Record, 0)
	if err != nil {
		t.Fatal(err)
	}
	return info.Path, b, info.Record, idx
}
