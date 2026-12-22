package mail

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"io"
)

// attachments_fixtures_test.go — images that Go's encoders cannot write, for
// the decode memory tests (LLM-1434). Each is one flat color, so a 12 MP
// image is well under 100 KB: the size a hostile sender would use.

// jpegSpec describes a JPEG that flatJPEG builds.
type jpegSpec struct {
	w, h  int
	comps int // 1 gray, 3 color, 4 CMYK
	// progressive: Go keeps every coefficient of such a file in memory until
	// its last scan.
	progressive bool
	// adobeRGB adds the Adobe marker that says "RGB, not YCbCr"; Go then
	// makes a second, RGBA copy of the picture. lateAdobe puts that marker
	// after the picture data, where image.DecodeConfig does not see it.
	adobeRGB, lateAdobe bool
	// emptyScans adds that many further passes over the whole picture
	// (progressive only), each about 40 bytes long.
	emptyScans int
	// sampling is each component's sampling factors, 0xHV (0 means 0x11,
	// full resolution for all). With it set, each component gets a pass of
	// its own. Color, progressive only.
	sampling [3]byte
}

// flatJPEG builds the file marker by marker.
func flatJPEG(s jpegSpec) []byte {
	var b bytes.Buffer
	segment := func(marker byte, body []byte) {
		b.Write([]byte{0xff, marker, byte((len(body) + 2) >> 8), byte(len(body) + 2)})
		b.Write(body)
	}
	adobe := []byte("Adobe\x00\x64\x00\x00\x00\x00\x00") // the last byte is the color transform: 0, none
	b.Write([]byte{0xff, 0xd8})
	if (s.adobeRGB && !s.lateAdobe) || s.comps == 4 {
		segment(0xee, adobe)
	}
	segment(0xdb, append([]byte{0}, bytes.Repeat([]byte{1}, 64)...)) // quantization table, all ones
	sof := []byte{8, byte(s.h >> 8), byte(s.h), byte(s.w >> 8), byte(s.w), byte(s.comps)}
	for c := 1; c <= s.comps; c++ {
		factors := byte(0x11)
		if s.sampling[0] != 0 {
			factors = s.sampling[c-1]
		}
		sof = append(sof, byte(c), factors, 0)
	}
	sofMarker := byte(0xc0)
	if s.progressive {
		sofMarker = 0xc2
	}
	segment(sofMarker, sof)
	// Huffman tables with a single one-bit code, 0. For DC it means "no
	// change from the block before", for AC "end of block"; the progressive
	// AC table's code means "the next 16384 blocks have nothing".
	table := func(class, symbol byte) []byte {
		out := append([]byte{class << 4}, make([]byte, 16)...)
		out[1] = 1
		return append(out, symbol)
	}
	segment(0xc4, table(0, 0))
	bitsPerBlock := 2
	acSymbol := byte(0)
	if s.progressive {
		bitsPerBlock, acSymbol = 1, 0xe0
	}
	segment(0xc4, table(1, acSymbol))

	// scan writes one pass, over the components from first on.
	scan := func(first, comps int, start, end byte, bits int) {
		sos := []byte{byte(comps)}
		for c := first; c < first+comps; c++ {
			sos = append(sos, byte(c), 0)
		}
		segment(0xda, append(sos, start, end, 0))
		b.Write(make([]byte, (bits+7)/8))
	}
	blocks := ((s.w + 7) / 8) * ((s.h + 7) / 8)
	switch {
	case s.sampling[0] != 0:
		// One bit for each block of the padded picture is enough for any
		// factors; the decoder skips bytes it does not need.
		for c := 1; c <= s.comps; c++ {
			scan(c, 1, 0, 0, roundUp32(s.w)*roundUp32(s.h)/64)
		}
	case s.progressive:
		scan(1, s.comps, 0, 0, blocks*s.comps*bitsPerBlock)
	default:
		scan(1, s.comps, 0, 63, blocks*s.comps*bitsPerBlock)
	}
	for i := 0; i < s.emptyScans; i++ {
		scan(1, 1, 1, 1, (blocks/16384+1)*15)
	}
	if s.lateAdobe {
		segment(0xee, adobe)
	}
	b.Write([]byte{0xff, 0xd9})
	return b.Bytes()
}

// pngSpec describes a PNG that flatPNG builds. colorType is the PNG one: 0
// gray, 2 RGB, 6 RGB with alpha.
type pngSpec struct {
	w, h             int
	depth, colorType byte
	interlaced       bool
	transparentGray  bool // one gray level is see-through: Go decodes gray to four channels
	leadingChunk     bool // an unknown chunk before the header chunk, which Go accepts
	extraChunks      int  // that many empty chunks before the picture data
}

func flatPNG(s pngSpec) []byte {
	var b bytes.Buffer
	chunk := func(kind string, body []byte) {
		_ = binary.Write(&b, binary.BigEndian, uint32(len(body)))
		b.WriteString(kind)
		b.Write(body)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(kind), body...)))
	}
	b.WriteString("\x89PNG\r\n\x1a\n")
	if s.leadingChunk {
		chunk("teSt", []byte("x"))
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], uint32(s.w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(s.h))
	ihdr[8], ihdr[9] = s.depth, s.colorType
	if s.interlaced {
		ihdr[12] = 1
	}
	chunk("IHDR", ihdr)
	if s.transparentGray {
		chunk("tRNS", []byte{0, 1})
	}
	for i := 0; i < s.extraChunks; i++ {
		chunk("teSt", nil)
	}
	channels := map[byte]int{0: 1, 2: 3, 6: 4}[s.colorType]
	size := func(w, h int) int64 {
		if w == 0 || h == 0 {
			return 0
		}
		return int64(h) * int64(1+(w*channels*int(s.depth)+7)/8)
	}
	total := size(s.w, s.h)
	if s.interlaced {
		// The seven passes of Adam7: step across, step down, first column,
		// first row.
		total = 0
		for _, p := range [][4]int{{8, 8, 0, 0}, {8, 8, 4, 0}, {4, 8, 0, 4}, {4, 4, 2, 0}, {2, 4, 0, 2}, {2, 2, 1, 0}, {1, 2, 0, 1}} {
			total += size((s.w-p[2]+p[0]-1)/p[0], (s.h-p[3]+p[1]-1)/p[1])
		}
	}
	var packed bytes.Buffer
	z := zlib.NewWriter(&packed)
	_, _ = io.CopyN(z, zeros{}, total)
	_ = z.Close()
	chunk("IDAT", packed.Bytes())
	chunk("IEND", nil)
	return b.Bytes()
}

// zeros is an endless reader of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
