package tagger

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
)

const maxMoovBytes = 64 << 20

var errBadMP4 = errors.New("damaged MP4 structure")

// eachBox calls visit with the type and payload of every box in data. Payloads
// are slices of data.
func eachBox(data []byte, visit func(kind string, payload []byte)) error {
	for len(data) >= 8 {
		size, header := uint64(binary.BigEndian.Uint32(data)), uint64(8)
		switch size {
		case 0:
			size = uint64(len(data))
		case 1:
			if len(data) < 16 {
				return errBadMP4
			}
			size, header = binary.BigEndian.Uint64(data[8:]), 16
		}
		if size < header || size > uint64(len(data)) {
			return errBadMP4
		}
		visit(string(data[4:8]), data[header:size])
		data = data[size:]
	}
	return nil
}

func child(data []byte, kind string) []byte {
	var found []byte
	_ = eachBox(data, func(k string, payload []byte) {
		if k == kind && found == nil {
			found = payload
		}
	})
	return found
}

// upperReplayGain renames lowercase ReplayGain atoms (as the Diapason app and
// many taggers write them) to the spelling TagLib writes. TagLib matches names
// exactly, so a lowercase atom would otherwise survive next to its replacement.
// The names keep their length, so nothing else in the file moves.
func upperReplayGain(path string) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}

	var head [16]byte
	for offset := int64(0); offset+8 <= info.Size(); {
		if _, err := f.ReadAt(head[:], offset); err != nil && err != io.EOF {
			return err
		}
		size, header := int64(binary.BigEndian.Uint32(head[:])), int64(8)
		switch size {
		case 0:
			size = info.Size() - offset
		case 1:
			size, header = int64(binary.BigEndian.Uint64(head[8:])), 16
		}
		if size < header || size > info.Size()-offset {
			return errBadMP4
		}
		if string(head[4:8]) != "moov" {
			offset += size
			continue
		}
		if size > maxMoovBytes {
			return errBadMP4
		}
		moov := make([]byte, size-header)
		if _, err := f.ReadAt(moov, offset+header); err != nil {
			return err
		}
		before := bytes.Clone(moov)
		meta := child(child(moov, "udta"), "meta")
		if len(meta) < 4 {
			return nil
		}
		if err := eachBox(child(meta[4:], "ilst"), func(kind string, item []byte) {
			if kind != "----" {
				return
			}
			mean, name := child(item, "mean"), child(item, "name")
			if len(mean) < 4 || len(name) < 4 || string(mean[4:]) != "com.apple.iTunes" {
				return
			}
			if lower := string(name[4:]); strings.HasPrefix(strings.ToLower(lower), "replaygain_") {
				copy(name[4:], strings.ToUpper(lower))
			}
		}); err != nil {
			return err
		}
		if bytes.Equal(before, moov) {
			return nil
		}
		_, err = f.WriteAt(moov, offset+header)
		return err
	}
	return nil
}
