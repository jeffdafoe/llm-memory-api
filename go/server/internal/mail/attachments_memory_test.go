package mail

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// attachments_memory_test.go — the memory and time that the check of a mail
// image may use (LLM-1434). The tests that decode big pictures are in
// attachments_decode_test.go.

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
