package ledger

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
)

// The log is the only source of truth. One record is:
//
//	length (4 bytes) | CRC32C of the payload (4 bytes) | payload
//
// and its payload is one whole batch, one JSON entry per line. A disk may save the
// end of a write before its beginning, so the batch is covered by a single checksum:
// after a crash either all of it counts or none of it does.
//
// A crash can leave the last record half written. That batch was never
// acknowledged to anyone, so it is safe to cut off. A damaged record with good
// records after it is different: that is lost history, and we refuse to start.

const (
	headerSize = 8
	maxRecord  = 1 << 26
)

var (
	castagnoli = crc32.MakeTable(crc32.Castagnoli)

	// ErrCorrupt means the log is damaged somewhere other than its last record.
	ErrCorrupt = errors.New("log is damaged before its end")
)

type file interface {
	io.Writer
	Sync() error
	Close() error
}

func appendRecord(buf, payload []byte) []byte {
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(payload)))
	buf = binary.LittleEndian.AppendUint32(buf, crc32.Checksum(payload, castagnoli))
	return append(buf, payload...)
}

// next returns the record at the start of b, or ok=false if it is cut short or damaged.
func next(b []byte) (payload []byte, size int, ok bool) {
	if len(b) < headerSize {
		return nil, 0, false
	}
	n := int(binary.LittleEndian.Uint32(b))
	if n == 0 || n > maxRecord || headerSize+n > len(b) {
		return nil, 0, false
	}
	payload = b[headerSize : headerSize+n]
	if crc32.Checksum(payload, castagnoli) != binary.LittleEndian.Uint32(b[4:]) {
		return nil, 0, false
	}
	return payload, headerSize + n, true
}

// replay calls apply for every good record and returns how many bytes of b are good.
func replay(b []byte, apply func([]byte) error) (int, error) {
	at := 0
	for at < len(b) {
		payload, size, ok := next(b[at:])
		if !ok {
			// Is there any whole record later on? Then this is damage, not a torn tail.
			for i := at + 1; i+headerSize < len(b); i++ {
				if _, _, ok := next(b[i:]); ok {
					return at, fmt.Errorf("%w: byte %d is bad but byte %d is fine", ErrCorrupt, at, i)
				}
			}
			return at, nil
		}
		if err := apply(payload); err != nil {
			return at, fmt.Errorf("record at byte %d: %w", at, err)
		}
		at += size
	}
	return at, nil
}

// openLog replays the log, cuts off a torn last record and returns the file ready for appending.
func openLog(path string, apply func([]byte) error) (*os.File, int, error) {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}
	created := err != nil
	good, err := replay(b, apply)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, 0, err
	}
	torn := len(b) - good
	if torn > 0 {
		if err := f.Truncate(int64(good)); err != nil {
			return nil, 0, errors.Join(err, f.Close())
		}
	}
	if torn > 0 || created {
		if err := f.Sync(); err != nil {
			return nil, 0, errors.Join(err, f.Close())
		}
	}
	if created { // a new file is only durable once its folder is
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return nil, 0, errors.Join(err, f.Close())
		}
		err = errors.Join(dir.Sync(), dir.Close())
		if err != nil {
			return nil, 0, errors.Join(err, f.Close())
		}
	}
	return f, torn, nil
}
