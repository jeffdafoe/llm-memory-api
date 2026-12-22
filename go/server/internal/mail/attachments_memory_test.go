package mail

import (
	"context"
	"errors"
	"image"
	"runtime"
	"strings"
	"testing"
	"time"
)

// attachments_memory_test.go — the memory and time that the check of a mail
// image may use (LLM-1434).

// allocatedBy is the bytes f allocates in all, freed or not. The most memory
// f holds at one time is never more than this, and unlike a heap reading it
// does not depend on when the garbage collector runs.
func allocatedBy(f func()) int {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return int(after.TotalAlloc - before.TotalAlloc)
}

// decodeExtra is what a decode allocates besides pixels: row buffers and the
// decompressor.
const decodeExtra = 1_000_000

// Each kind of image, as big as the limits allow: it is accepted, and its
// check allocates no more than decodeCost said and MaxDecodeBytes allows.
// This runs the real decoders, so it also fails if a new Go version makes
// them use more.
func TestAcceptedImagesStayInTheDecodeBudget(t *testing.T) {
	for name, c := range map[string]struct {
		mediaType string
		data      []byte
	}{
		"baseline JPEG, 12 MP":            {"image/jpeg", flatJPEG(jpegSpec{w: 4000, h: 3000, comps: 3})},
		"baseline JPEG, 12 MP, RGB":       {"image/jpeg", flatJPEG(jpegSpec{w: 4000, h: 3000, comps: 3, adobeRGB: true})},
		"baseline JPEG, 12 MP, gray":      {"image/jpeg", flatJPEG(jpegSpec{w: 4000, h: 3000, comps: 1})},
		"progressive JPEG, 5.2 MP":        {"image/jpeg", flatJPEG(jpegSpec{w: 2560, h: 2048, comps: 3, progressive: true})},
		"progressive JPEG, 5.2 MP, RGB":   {"image/jpeg", flatJPEG(jpegSpec{w: 2560, h: 2048, comps: 3, progressive: true, adobeRGB: true})},
		"progressive JPEG, RGB mark late": {"image/jpeg", flatJPEG(jpegSpec{w: 2560, h: 2048, comps: 3, progressive: true, adobeRGB: true, lateAdobe: true})},
		// Odd sizes with subsampled colors: the decoder pads the picture to
		// whole blocks, of 32x32 pixels at the most (4x2 with 2x4; it takes
		// no component of 4x4).
		"progressive JPEG, 4:2:0":            {"image/jpeg", flatJPEG(jpegSpec{w: 2529, h: 2017, comps: 3, progressive: true, sampling: [3]byte{0x22, 0x11, 0x11}})},
		"progressive JPEG, 4x2 sampling":     {"image/jpeg", flatJPEG(jpegSpec{w: 2529, h: 2017, comps: 3, progressive: true, sampling: [3]byte{0x42, 0x42, 0x42}})},
		"progressive JPEG, mixed sampling":   {"image/jpeg", flatJPEG(jpegSpec{w: 2529, h: 2017, comps: 3, progressive: true, sampling: [3]byte{0x11, 0x42, 0x24}})},
		"PNG, 12 MP":                         {"image/png", flatPNG(pngSpec{w: 4000, h: 3000, depth: 8, colorType: 2})},
		"PNG, 12 MP, interlaced":             {"image/png", flatPNG(pngSpec{w: 4000, h: 3000, depth: 8, colorType: 6, interlaced: true})},
		"PNG, 12 MP, gray, transparent":      {"image/png", flatPNG(pngSpec{w: 4000, h: 3000, depth: 8, colorType: 0, transparentGray: true, interlaced: true})},
		"PNG, 12 MP, 16 bits a channel":      {"image/png", flatPNG(pngSpec{w: 4000, h: 3000, depth: 16, colorType: 6})},
		"PNG, 6 MP, 16 bits, interlaced":     {"image/png", flatPNG(pngSpec{w: 3000, h: 2000, depth: 16, colorType: 6, interlaced: true})},
		"PNG, one pixel high":                {"image/png", flatPNG(pngSpec{w: 4096, h: 1, depth: 16, colorType: 6, interlaced: true})},
		"progressive JPEG, one pixel high":   {"image/jpeg", flatJPEG(jpegSpec{w: 4096, h: 1, comps: 3, progressive: true, adobeRGB: true})},
		"progressive JPEG with extra passes": {"image/jpeg", flatJPEG(jpegSpec{w: 1920, h: 1080, comps: 3, progressive: true, emptyScans: 10})},
	} {
		var err error
		used := allocatedBy(func() {
			err = validateAttachments(context.Background(), []Attachment{{Filename: "a", MediaType: c.mediaType, Data: c.data}})
		})
		if err != nil {
			t.Errorf("%s: refused: %v", name, err)
			continue
		}
		if used > MaxDecodeBytes+decodeExtra {
			t.Errorf("%s: the check allocated %d bytes, over the budget of %d", name, used, MaxDecodeBytes)
		}
		cost, err := checkedCost(c.data, imageTypes[c.mediaType])
		if err != nil {
			t.Errorf("%s: cost: %v", name, err)
		}
		if used > cost+decodeExtra {
			t.Errorf("%s: the check allocated %d bytes, decodeCost said %d", name, used, cost)
		}
	}
}

// The images that would need more than the budget are refused from the
// header: the refusal itself allocates next to nothing.
func TestCostlyImagesAreRefusedBeforeTheDecode(t *testing.T) {
	for name, c := range map[string]struct {
		mediaType string
		data      []byte
		want      string
	}{
		"progressive JPEG, 12 MP":        {"image/jpeg", flatJPEG(jpegSpec{w: 4000, h: 3000, comps: 3, progressive: true}), "progressive"},
		"progressive JPEG, 12 MP, RGB":   {"image/jpeg", flatJPEG(jpegSpec{w: 4000, h: 3000, comps: 3, progressive: true, adobeRGB: true}), "progressive"},
		"progressive JPEG, 12 MP, CMYK":  {"image/jpeg", flatJPEG(jpegSpec{w: 4000, h: 3000, comps: 4, progressive: true}), "CMYK"},
		"baseline JPEG, small, CMYK":     {"image/jpeg", flatJPEG(jpegSpec{w: 64, h: 64, comps: 4}), "CMYK"},
		"PNG, 12 MP, 16 bits interlaced": {"image/png", flatPNG(pngSpec{w: 4000, h: 3000, depth: 16, colorType: 6, interlaced: true}), "interlacing"},
		// decodeCost reads the header chunk at its fixed place, so it must
		// be there.
		"PNG with a chunk before the header": {"image/png", flatPNG(pngSpec{w: 64, h: 64, depth: 8, colorType: 2, leadingChunk: true}), "header"},
	} {
		var err error
		used := allocatedBy(func() {
			err = validateAttachments(context.Background(), []Attachment{{Filename: "a", MediaType: c.mediaType, Data: c.data}})
		})
		if status(err) != 400 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a 400 about %q, got %v", name, c.want, err)
		}
		if used > decodeExtra {
			t.Errorf("%s: the refusal allocated %d bytes", name, used)
		}
	}
}

// What people and agents really send: screenshots and photos of the usual
// sizes, as the usual encoders write them.
func TestOrdinaryImagesPass(t *testing.T) {
	for name, list := range map[string][]Attachment{
		"a 4K screenshot":         {{Filename: "s.png", MediaType: "image/png", Data: encodePNG(3840, 2160)}},
		"a 12 MP photo":           {{Filename: "p.jpg", MediaType: "image/jpeg", Data: encodeJPEG(4000, 3000)}},
		"a tall page":             {{Filename: "t.png", MediaType: "image/png", Data: encodePNG(1280, 4096)}},
		"a web progressive JPEG":  {{Filename: "w.jpg", MediaType: "image/jpeg", Data: flatJPEG(jpegSpec{w: 2048, h: 1536, comps: 3, progressive: true, emptyScans: 9})}},
		"a set of eight 1080p":    repeated(Attachment{Filename: "r.png", MediaType: "image/png", Data: encodePNG(1920, 1080)}, 8),
		"a one pixel PNG":         {{Filename: "o.png", MediaType: "image/png", Data: encodePNG(1, 1)}},
		"a one pixel JPEG":        {{Filename: "o.jpg", MediaType: "image/jpeg", Data: encodeJPEG(1, 1)}},
		"a photo and its preview": {{Filename: "p.jpg", MediaType: "image/jpeg", Data: encodeJPEG(4000, 3000)}, {Filename: "v.png", MediaType: "image/png", Data: encodePNG(400, 300)}},
	} {
		if err := validateAttachments(context.Background(), list); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func repeated(a Attachment, n int) []Attachment {
	out := make([]Attachment, n)
	for i := range out {
		out[i] = a
	}
	return out
}

// The budget is for one decode, so it holds for the server only while one
// decode runs at a time.
func TestOneDecodeAtATime(t *testing.T) {
	if cap(decodeSlots) != 1 {
		t.Errorf("%d decodes at once", cap(decodeSlots))
	}
}

// A JPEG can ask for thousands of passes over the picture in a small file.
// The decode of one stops when its time is up, or when the sender hangs up,
// and gives its slot back: it must not keep every other mail's images
// waiting.
func TestSlowDecodeIsStopped(t *testing.T) {
	slow := flatJPEG(jpegSpec{w: 2560, h: 2048, comps: 1, progressive: true, emptyScans: 50_000})
	if len(slow) > MaxAttachmentBytes {
		t.Fatalf("the file is %d bytes, too big to send", len(slow))
	}
	list := []Attachment{{Filename: "slow.jpg", MediaType: "image/jpeg", Data: slow}}

	old := decodeTimeout
	decodeTimeout = 50 * time.Millisecond
	defer func() { decodeTimeout = old }()
	start := time.Now()
	err := validateAttachments(context.Background(), list)
	if status(err) != 400 || !strings.Contains(err.Error(), "too long") {
		t.Errorf("time up: %v", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("stopped only after %v", took)
	}

	decodeTimeout = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := validateAttachments(ctx, list); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the sender hung up: %v", err)
	}
	if len(decodeSlots) != 0 || decodeWaiters.Load() != 0 {
		t.Errorf("left behind: %d slots, %d waiters", len(decodeSlots), decodeWaiters.Load())
	}
}

// checkedCost is decodeCost for a whole file.
func checkedCost(data []byte, format string) (int, error) {
	conf, _, err := image.DecodeConfig(strings.NewReader(string(data)))
	if err != nil {
		return 0, err
	}
	return decodeCost(data, format, conf)
}
