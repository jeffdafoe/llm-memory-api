package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	// The blank imports register the PNG and JPEG decoders with the image
	// package, so image.DecodeConfig and image.Decode read those formats.
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
)

// attachments.go — image attachments on mail (LLM-1040). A sender attaches
// up to MaxAttachments images to a message; a virtual agent that receives it
// sees them with the text (virtualagent/mail.go), and a reader fetches them
// with Attachment.

// MaxAttachments is the most images one message can carry.
const MaxAttachments = 8

// MaxAttachmentBytes is the most image data one message can carry, all its
// images together. Base64 makes it a third larger in the request, so a mail
// at the limit, with its text, still fits the 5 MiB JSON body limit
// (httpapi.MaxBodyBytes).
const MaxAttachmentBytes = 3 * 1024 * 1024

// imageTypes are the media types an attachment may have, each with the
// format name Go's image package reports for it. PNG and JPEG only: every
// provider a virtual agent can read images on takes both (GIF and WebP are
// not universal), and the standard library decodes both in full.
var imageTypes = map[string]string{"image/png": "png", "image/jpeg": "jpeg"}

// The limits on an image's size, checked from its header before it is
// decoded, because a small file can declare a huge image.
const (
	MaxImageSide   = 4096
	MaxImagePixels = 12_000_000
	// MaxMessagePixels bounds the pixels of all of one message's images
	// together (LLM-1284), and so the decode work one send can ask for.
	MaxMessagePixels = 24_000_000

	// MaxDecodeBytes is the most memory the decode of one image may take
	// (LLM-1434). Pixels alone do not bound it: a 12 MP image takes 36 MB as
	// a plain JPEG and up to 228 MB as a progressive one. decodeCost works
	// out an image's need from its header, and an image over the budget is
	// refused. decodeSlots lets one decode run at a time, so this is also
	// the most that all image checks hold at once: a quarter of the
	// service's GOMEMLIMIT (400 MiB). A decode uses up to 1 MB more for row
	// buffers and the decompressor. Memory of finished decodes can stay
	// allocated until the garbage collector runs; GOMEMLIMIT, a target and
	// not a hard limit, makes it run before that adds up (a test program with
	// 60 MiB of other data and a constant stream of the costliest images
	// peaked at 395 MiB).
	//
	// What it allows: every 12 MP image except a progressive JPEG (5.2 MP)
	// and an interlaced PNG with 16 bits a channel (6.2 MP).
	MaxDecodeBytes = 100_000_000
)

// decodeSlots lets the whole server decode one image at a time (LLM-1284,
// LLM-1434), so parallel sends cannot add up to more than MaxDecodeBytes. It
// is a buffered channel used as a semaphore: a send takes the slot, a
// receive frees it.
var decodeSlots = make(chan struct{}, 1)

// decodeWaiters counts the decodes taking or waiting for a slot. Each holds
// its request's attachments (up to 3 MiB) while it waits, so past
// maxDecodeWaiters a send is refused at once (503) instead of queueing, and
// a wait longer than decodeWaitTimeout is refused too.
var decodeWaiters atomic.Int32

const (
	maxDecodeWaiters  = 8
	decodeWaitTimeout = 30 * time.Second
)

// decodeTimeout is the longest one decode may take. A 12 MP image takes well
// under a second, but a progressive JPEG can ask for tens of thousands of
// passes over the picture in 3 MiB, which is minutes of work, and would keep
// the only slot all that time. The decoder is stopped at its next read of the
// file (contextReader), so it can run a little over. A variable so that a test
// can shorten it.
var decodeTimeout = 10 * time.Second

var errDecodeBusy = apierr.New(http.StatusServiceUnavailable, "The server is busy reading other images; try again shortly")

// Attachment is one image a sender attaches.
type Attachment struct {
	Filename  string
	MediaType string
	Data      []byte
}

// AttachmentInfo describes an attachment without its bytes: the listing in
// receive.
type AttachmentInfo struct {
	ID        string `json:"id"`
	Filename  string `json:"filename"`
	MediaType string `json:"media_type"`
	SizeBytes int    `json:"size_bytes"`
}

// ParseAttachments reads the `attachments` field of a send: absent or null is
// none; otherwise an array of {filename, media_type, data_base64}.
func ParseAttachments(raw json.RawMessage) ([]Attachment, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var in []struct {
		Filename   string `json:"filename"`
		MediaType  string `json:"media_type"`
		DataBase64 string `json:"data_base64"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, badRequest("attachments must be an array of {filename, media_type, data_base64}")
	}
	out := make([]Attachment, len(in))
	for i, a := range in {
		data, err := base64.StdEncoding.DecodeString(a.DataBase64)
		if err != nil {
			return nil, badRequest(fmt.Sprintf("attachments[%d].data_base64 is not valid base64", i))
		}
		out[i] = Attachment{Filename: a.Filename, MediaType: a.MediaType, Data: data}
	}
	return out, nil
}

// validateAttachments checks the count, the total size, each filename and
// that each one's bytes are the image type it says it is. Every header is
// read, and the total pixels checked, before any image is decoded.
func validateAttachments(ctx context.Context, list []Attachment) error {
	if len(list) > MaxAttachments {
		return badRequest(fmt.Sprintf("At most %d attachments per message", MaxAttachments))
	}
	total, totalPixels := 0, 0
	for i, a := range list {
		if a.Filename == "" || len(a.Filename) > 255 || strings.ContainsAny(a.Filename, "/\\\x00") {
			return badRequest(fmt.Sprintf("attachments[%d].filename must be a plain file name of at most 255 bytes", i))
		}
		format, known := imageTypes[a.MediaType]
		if !known {
			return badRequest(fmt.Sprintf("attachments[%d].media_type must be image/png or image/jpeg", i))
		}
		if len(a.Data) == 0 {
			return badRequest(fmt.Sprintf("attachments[%d] is empty", i))
		}
		total += len(a.Data)
		if total > MaxAttachmentBytes {
			return badRequest(fmt.Sprintf("Attachments total more than %d bytes", MaxAttachmentBytes))
		}
		pixels, err := checkImageHeader(a.Data, format)
		if err != nil {
			return badRequest(fmt.Sprintf("attachments[%d] (%s): %s", i, a.Filename, err))
		}
		totalPixels += pixels
		if totalPixels > MaxMessagePixels {
			return badRequest(fmt.Sprintf("Attachments total more than %d pixels", MaxMessagePixels))
		}
	}
	for i, a := range list {
		if err := decodeImage(ctx, a.Data); err != nil {
			if ctx.Err() != nil || errors.Is(err, errDecodeBusy) {
				return err
			}
			return badRequest(fmt.Sprintf("attachments[%d] (%s): %s", i, a.Filename, err))
		}
	}
	return nil
}

// checkImageHeader reads the image's header only: the format, the
// dimensions within the limits, and the decode within MaxDecodeBytes. It
// returns the pixel count.
func checkImageHeader(data []byte, format string) (int, error) {
	conf, got, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, fmt.Errorf("not a readable image (%v)", err)
	}
	if got != format {
		return 0, fmt.Errorf("the data is %s, not %s", got, format)
	}
	if conf.Width <= 0 || conf.Height <= 0 || conf.Width > MaxImageSide || conf.Height > MaxImageSide ||
		conf.Width*conf.Height > MaxImagePixels {
		return 0, fmt.Errorf("%dx%d is outside the limits (at most %d a side, %d pixels)",
			conf.Width, conf.Height, MaxImageSide, MaxImagePixels)
	}
	cost, err := decodeCost(data, format, conf)
	if err != nil {
		return 0, err
	}
	if cost > MaxDecodeBytes {
		advice := "save it without interlacing"
		if format == "jpeg" {
			advice = "save it as a baseline (not progressive) JPEG"
		}
		return 0, fmt.Errorf("%dx%d in this form takes too much memory to check (%d MB, at most %d MB): %s, or make it smaller",
			conf.Width, conf.Height, cost/1_000_000, MaxDecodeBytes/1_000_000, advice)
	}
	return conf.Width * conf.Height, nil
}

// progressiveMarker is the two bytes that start the frame header of a
// progressive JPEG.
var progressiveMarker = []byte{0xff, 0xc2}

// decodeCost is the most memory, in bytes, that image.Decode takes for the
// pixels of an image, worked out from its header. It counts everything the
// decoder allocates for them, also what it could free before the end;
// TestAcceptedImagesStayInTheDecodeBudget holds it against the real decoders.
// The rest is small: under 1 MB, plus 4 KB for each unknown chunk of a PNG,
// which is garbage as soon as the chunk is read.
//
// It does not go by conf.ColorModel, except to refuse CMYK, because the
// decoders may allocate more than that suggests: a marker that turns a JPEG
// into RGB can come after the part DecodeConfig reads, and a gray PNG with a
// transparent level decodes to four channels.
func decodeCost(data []byte, format string, conf image.Config) (int, error) {
	if format == "jpeg" {
		// The most costly form (24 bytes a pixel), used for print and not by
		// screenshots or cameras.
		if conf.ColorModel == color.CMYKModel {
			return 0, errors.New("a CMYK JPEG is not accepted; save it as RGB")
		}
		// 3 bytes a pixel for the picture, and 4 for the RGBA copy Go makes
		// of a JPEG that holds RGB.
		perPixel := 3 + 4
		// A progressive file also keeps one int32 a pixel for each of the
		// three components until its last pass. DecodeConfig does not tell
		// which kind it is, so look for the marker anywhere in the file
		// instead of following the file's structure as the decoder does: a
		// decoder that sees a progressive frame has read these two bytes
		// next to each other, so this cannot miss one. It can only be wrong
		// the safe way, when a baseline file has the two bytes in its
		// metadata (the picture data never has them).
		if bytes.Contains(data, progressiveMarker) {
			perPixel += 3 * 4
		}
		// The decoder works in whole blocks of up to 32x32 pixels.
		return roundUp32(conf.Width) * roundUp32(conf.Height) * perPixel, nil
	}

	// PNG: the bit depth and the interlace flag are bytes of the IHDR chunk.
	// The PNG standard wants that chunk first, so they are at a fixed place;
	// Go's decoder also takes a file with some other chunk before it.
	const ihdrName, ihdrDepth, ihdrInterlace = 12, 24, 28
	if len(data) <= ihdrInterlace || string(data[ihdrName:ihdrName+4]) != "IHDR" {
		return 0, errors.New("not a readable image (the PNG does not start with its header chunk)")
	}
	perPixel := 4
	if data[ihdrDepth] == 16 {
		perPixel = 8
	}
	// An interlaced PNG is decoded as seven smaller pictures, together as big
	// as the whole, that are copied into it.
	if data[ihdrInterlace] != 0 {
		perPixel *= 2
	}
	return conf.Width * conf.Height * perPixel, nil
}

func roundUp32(n int) int { return (n + 31) / 32 * 32 }

// contextReader is a reader that fails once its context has ended. The image
// decoders take no context, but they read the file piece by piece, so this
// stops them at their next read.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// decodeImage decodes the whole image, which catches a file cut short after
// its header, holding the decode slot while it does. A wait for the slot
// ends with ctx, or after decodeWaitTimeout with errDecodeBusy; with too
// many waiting already it is errDecodeBusy at once. The decode itself ends
// with ctx, or after decodeTimeout. The caller has checked the header
// (checkImageHeader), which is what bounds the memory.
func decodeImage(ctx context.Context, data []byte) error {
	if decodeWaiters.Add(1) > maxDecodeWaiters {
		decodeWaiters.Add(-1)
		return errDecodeBusy
	}
	timer := time.NewTimer(decodeWaitTimeout)
	defer timer.Stop()
	select {
	case decodeSlots <- struct{}{}:
		decodeWaiters.Add(-1)
	case <-ctx.Done():
		decodeWaiters.Add(-1)
		return ctx.Err()
	case <-timer.C:
		decodeWaiters.Add(-1)
		return errDecodeBusy
	}
	defer func() { <-decodeSlots }()
	decodeCtx, cancel := context.WithTimeout(ctx, decodeTimeout)
	defer cancel()
	if _, _, err := image.Decode(contextReader{decodeCtx, bytes.NewReader(data)}); err != nil {
		// ctx first: decodeCtx ends with it too.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if decodeCtx.Err() != nil {
			return errors.New("the image takes too long to decode")
		}
		return fmt.Errorf("the image does not decode (%v)", err)
	}
	return nil
}

// insertAttachments writes a message's attachments in the caller's
// transaction, in order.
func insertAttachments(ctx context.Context, tx pgx.Tx, mailID string, list []Attachment) error {
	for i, a := range list {
		if _, err := tx.Exec(ctx, `INSERT INTO mail_attachment (mail_id, position, filename, media_type, size_bytes, data)
             VALUES ($1, $2, $3, $4, $5, $6)`, mailID, i, a.Filename, a.MediaType, len(a.Data), a.Data); err != nil {
			return err
		}
	}
	return nil
}

// attachmentInfos lists the attachments of the given messages, by mail id,
// each message's in order. Receive calls it only with the ids it has just
// read for the agent (addressed to it, not acked, not unsent).
func (s *Service) attachmentInfos(ctx context.Context, mailIDs []string) (map[string][]AttachmentInfo, error) {
	out := map[string][]AttachmentInfo{}
	if len(mailIDs) == 0 {
		return out, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT mail_id, id, filename, media_type, size_bytes FROM mail_attachment
         WHERE mail_id = ANY($1::uuid[]) ORDER BY mail_id, position`, mailIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var mailID string
		var a AttachmentInfo
		if err := rows.Scan(&mailID, &a.ID, &a.Filename, &a.MediaType, &a.SizeBytes); err != nil {
			return nil, err
		}
		out[mailID] = append(out[mailID], a)
	}
	return out, rows.Err()
}

// FetchedAttachment is the answer to an attachment fetch: the description
// and the bytes as base64.
type FetchedAttachment struct {
	AttachmentInfo
	MailID     string `json:"mail_id"`
	DataBase64 string `json:"data_base64"`
}

var errAttachmentNotFound = apierr.New(http.StatusNotFound, "Attachment not found, or its mail is not to or from you")

// Attachment returns one attachment of a message the agent sent or received
// and that is not unsent.
func (s *Service) Attachment(ctx context.Context, agent, id string) (*FetchedAttachment, error) {
	if agent == "" || id == "" {
		return nil, badRequest("Required fields: agent, id")
	}
	if !uuidPattern.MatchString(id) {
		return nil, badRequest("Invalid attachment id")
	}
	actor, err := s.Actors.RequireByName(ctx, agent)
	if err != nil {
		return nil, err
	}
	var out FetchedAttachment
	var data []byte
	err = s.DB.QueryRow(ctx, `SELECT a.id, a.mail_id, a.filename, a.media_type, a.size_bytes, a.data
         FROM mail_attachment a JOIN mail m ON m.id = a.mail_id
         WHERE a.id = $1 AND m.deleted_at IS NULL AND (m.to_actor_id = $2 OR m.from_actor_id = $2)`, id, actor.ID).
		Scan(&out.ID, &out.MailID, &out.Filename, &out.MediaType, &out.SizeBytes, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errAttachmentNotFound
	}
	if err != nil {
		return nil, err
	}
	out.DataBase64 = base64.StdEncoding.EncodeToString(data)
	s.logMail("attachment", logger.Fields{{Key: "agent", Value: agent}, {Key: "attachment_id", Value: id}, {Key: "mail_id", Value: out.MailID}})
	return &out, nil
}
