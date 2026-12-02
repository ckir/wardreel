package segment

// Sample is one sample as it was written into a fragment.
type Sample struct {
	Size      uint32
	Duration  uint32 // in the track's timescale
	PTSOffset int32  // presentation time minus decode time
	Sync      bool   // a keyframe, by media.IsKeyframe for video
}

// Run is one track's samples in one fragment. Their data lies one after
// another in the file, starting at Offset.
type Run struct {
	BaseTime uint64 // decode time of the first sample (tfdt), track timescale
	Offset   int64  // file offset of the first sample's data
	Samples  []Sample
}

// Track is everything written for one track of a segment.
type Track struct {
	ID   uint32
	Runs []Run
}

// Record is what the recorder knows about a segment file it has written: the
// layout of the file's head and, for each track, every sample. The index of
// the finished file is built from it (BuildIndex), and recovery builds the
// same record from the file itself, so that the two indexes can be compared
// byte for byte.
type Record struct {
	FtypSize int64  // F: size of the ftyp box at offset 0
	SlotSize int64  // S: size of the slot box that follows it
	Moov     []byte // the first moov, with mvex, exactly as written
	Tracks   []Track
	End      int64 // file size when writing stopped
}

// MoovAt is the file offset of the first moov.
func (r *Record) MoovAt() int64 { return r.FtypSize + r.SlotSize + 16 }
