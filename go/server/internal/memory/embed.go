package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apibase"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsonutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// EmbeddingModel is the OpenAI model every stored chunk was embedded with.
// A search must use the same model, or the vectors do not compare.
const EmbeddingModel = "text-embedding-3-small"

// Embedder turns texts into vectors.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float64, error)
}

// OpenAI calls POST <OPENAI_API_BASE>/v1/embeddings.
type OpenAI struct {
	Client *http.Client
}

// Embed returns one vector per text, in order. The values are kept as
// float64, as JSON.parse read them, so VectorLiteral writes the same text
// Node sent to Postgres.
func (o *OpenAI) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	base, err := apibase.Base("OPENAI_API_BASE")
	if err != nil {
		return nil, err
	}
	body, err := jsonutil.Marshal(struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{EmbeddingModel, texts})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Node interpolated process.env.OPENAI_API_KEY, which is "undefined"
	// when the variable is not set.
	key, ok := os.LookupEnv("OPENAI_API_KEY")
	if !ok {
		key = "undefined"
	}
	req.Header.Set("Authorization", "Bearer "+key)

	client := o.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := apibase.ReadAnswer(resp.Body, maxEmbedAnswer)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &APIError{Status: resp.StatusCode, Body: string(data)}
	}
	var parsed struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	if parsed.Data == nil {
		return nil, fmt.Errorf("OpenAI API response has no data")
	}
	out := make([][]float64, len(parsed.Data))
	for i, d := range parsed.Data {
		// A vector of another size would fail later, inside the search
		// query or the chunk write, as a database error that the outage
		// fallbacks do not catch. Refused here, it is a provider failure.
		if len(d.Embedding) != EmbeddingDimensions {
			return nil, fmt.Errorf("OpenAI API returned a vector of %d dimensions, want %d", len(d.Embedding), EmbeddingDimensions)
		}
		out[i] = d.Embedding
	}
	return out, nil
}

// maxEmbedAnswer bounds one embeddings answer. A full batch (embedBatchInputs
// vectors of EmbeddingDimensions numbers as JSON text) is about 25 MB.
const maxEmbedAnswer = 64 * 1024 * 1024

// EmbeddingDimensions is the size of an EmbeddingModel vector, the size of
// the memory_chunks.embedding column (vector(1536)).
const EmbeddingDimensions = 1536

// APIError is a non-2xx answer from the embeddings endpoint. The status
// lets an ingest tell a provider outage (rate limit, no credit, a 5xx),
// which it writes through without embeddings, from a request the provider
// refuses for its content, which fails as before (see embedOutage).
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("OpenAI API error %d: %s", e.Status, e.Body)
}

// embedOutage reports whether an embedding failure may pass without the
// text changing: a timeout, a network error, a rate limit, an account
// without credit, a server error, or a wrong endpoint or model (404, fixed
// by a config change and a restart). An ingest then writes its chunks
// without embeddings, for the re-embed pass to fill. A 400, 413 or 422
// rejects the input itself; sending the same text again would fail the same
// way, so the ingest fails as before and the re-embed pass sets the chunk
// aside (see ReembedPass) instead of retrying it on every tick.
func embedOutage(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
			return false
		}
	}
	return true
}

// defaultEmbedTimeout bounds one embeddings request when
// embedding_timeout_seconds is missing, not a number, or not above 0. An
// ordinary request answers in well under a second; the bound is there for
// a provider that hangs.
const defaultEmbedTimeout = 10 * time.Second

// embedTimeout is embedding_timeout_seconds as a duration. It is read on
// every call, so a change in the config table applies at once. A missing
// key gives the default rather than an error: the timeout exists so search
// and ingest survive a broken provider, and a config gap must not break
// them instead.
func (s *Service) embedTimeout() time.Duration {
	if s.Config == nil {
		return defaultEmbedTimeout
	}
	value, err := s.Config.Get("embedding_timeout_seconds")
	if err != nil {
		return defaultEmbedTimeout
	}
	seconds := config.ParseNonNegativeFinite(value, true, 0)
	if seconds <= 0 {
		return defaultEmbedTimeout
	}
	// The bounds keep the conversion sane: a huge value would overflow
	// time.Duration, and one below a millisecond would time every request
	// out at once.
	timeout := time.Duration(math.Min(seconds, maxEmbedTimeout.Seconds()) * float64(time.Second))
	if timeout < minEmbedTimeout {
		return minEmbedTimeout
	}
	return timeout
}

const (
	minEmbedTimeout = time.Millisecond
	maxEmbedTimeout = 10 * time.Minute
)

// embedErrorDetail is an embedding failure as a log line or a system_errors
// row carries it. For an API error it is the status and the error code and
// type from OpenAI's error object ({"error": {"code", "type", "message"}}),
// never the body text: the message can quote the input, which is note
// content. Other errors (a timeout, a network error) carry no provider text.
func embedErrorDetail(err error) string {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	detail := fmt.Sprintf("OpenAI API error %d", apiErr.Status)
	var body struct {
		Error struct {
			Code any    `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(apiErr.Body), &body) != nil {
		return detail
	}
	// code is a string or null in OpenAI's answers; fmt prints whichever
	// came, and the length cap keeps an odd value short.
	if code := fmt.Sprint(body.Error.Code); body.Error.Code != nil && len(code) <= maxLoggedField {
		detail += " code " + code
	}
	if body.Error.Type != "" && len(body.Error.Type) <= maxLoggedField {
		detail += " type " + body.Error.Type
	}
	return detail
}

const maxLoggedField = 64

// embed is one embeddings request bounded by embedTimeout. When the bound
// passes, the request's context is cancelled and Embed returns a
// context.DeadlineExceeded error, which the callers treat like any other
// provider failure. The caller's own context is not touched: a caller can
// tell its own cancellation (ctx.Err() set) from the provider's timeout.
func (s *Service) embed(ctx context.Context, texts []string) ([][]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, s.embedTimeout())
	defer cancel()
	return s.Embedder.Embed(ctx, texts)
}

// VectorLiteral is pgvector.toSql: the vector as JSON.stringify writes the
// array, which Postgres parses into float4 values. Sending this text, not a
// float32 vector, keeps the rounding Node had (double to shortest decimal to
// float4).
func VectorLiteral(v []float64) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = jsutil.NumberString(x)
	}
	return "[" + strings.Join(parts, ",") + "]"
}
