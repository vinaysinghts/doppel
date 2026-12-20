package segment

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
)

// On-disk record, all integers little-endian:
//
//	offset  size  field
//	0       4     magic        0x64706c31 ("dpl1"), marks the start of a record
//	4       4     length       of data, in bytes
//	8       4     crc          CRC32C over length | fingerprint | data
//	12      32    fingerprint  content hash of data (from internal/hashing)
//	44      n     data
//
// The CRC is what makes a torn write detectable: if a crash cuts a record
// short or leaves garbage, the CRC won't match. It also covers the length, so
// a corrupted length can't send the reader off into the wrong bytes unnoticed.
const (
	magic           uint32 = 0x64706c31
	FingerprintSize        = 32
	headerSize             = 4 + 4 + 4 + FingerprintSize

	// MaxRecord caps one record's data. A length larger than this in a header
	// is treated as corruption instead of an instruction to read 4 GiB.
	MaxRecord = 64 << 20
)

// Fingerprint is the content hash of a chunk.
type Fingerprint [FingerprintSize]byte

var castagnoli = crc32.MakeTable(crc32.Castagnoli) // hardware-accelerated on amd64 and arm64

// errBad means "this is not a valid record": too short, wrong magic,
// impossible length or checksum mismatch. Recovery decides what that means.
var errBad = errors.New("segment: bad record")

func checksum(lenField []byte, fp *Fingerprint, data []byte) uint32 {
	c := crc32.Checksum(lenField, castagnoli)
	c = crc32.Update(c, castagnoli, fp[:])
	return crc32.Update(c, castagnoli, data)
}

// encode appends one framed record to buf and returns it.
func encode(buf []byte, fp *Fingerprint, data []byte) []byte {
	var h [headerSize]byte
	binary.LittleEndian.PutUint32(h[0:4], magic)
	binary.LittleEndian.PutUint32(h[4:8], uint32(len(data)))
	copy(h[12:], fp[:])
	binary.LittleEndian.PutUint32(h[8:12], checksum(h[4:8], fp, data))
	buf = append(buf, h[:]...)
	return append(buf, data...)
}

// decode parses the record at the start of b. It returns the fingerprint, the
// data (a sub-slice of b, not a copy) and the record's total size.
func decode(b []byte) (fp Fingerprint, data []byte, n int, err error) {
	if len(b) < headerSize {
		return fp, nil, 0, errBad
	}
	if binary.LittleEndian.Uint32(b[0:4]) != magic {
		return fp, nil, 0, errBad
	}
	length := binary.LittleEndian.Uint32(b[4:8])
	if length > MaxRecord || uint64(len(b)-headerSize) < uint64(length) {
		return fp, nil, 0, errBad
	}
	copy(fp[:], b[12:headerSize])
	data = b[headerSize : headerSize+int(length)]
	if binary.LittleEndian.Uint32(b[8:12]) != checksum(b[4:8], &fp, data) {
		return fp, nil, 0, errBad
	}
	return fp, data, headerSize + int(length), nil
}
