package notes

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// A direct caller (an MCP tool) gets Node's `limit || 50` and `offset || 0`
// from the service, not only from the route.
func TestListDefaultsInTheService(t *testing.T) {
	cases := []struct {
		limit, offset json.RawMessage
		wantLimit     any
		wantOffset    any
	}{
		{nil, nil, 50, 0},
		{json.RawMessage(`0`), json.RawMessage(`""`), 50, 0},
		{json.RawMessage(` null `), json.RawMessage(`false`), 50, 0},
		{json.RawMessage(`7`), json.RawMessage(`2`), jsutil.Number("7"), jsutil.Number("2")},
		{json.RawMessage(`"3"`), nil, "3", 0},
	}
	for _, c := range cases {
		mock := testutil.NewMock(t)
		mock.ExpectQuery("FROM documents d").
			WithArgs("ns", c.wantLimit, c.wantOffset).
			WillReturnRows(pgxmock.NewRows([]string{"id"}))
		s := &Service{DB: mock}
		if _, err := s.List(context.Background(), ListInput{Namespace: "ns", Limit: c.limit, Offset: c.offset}); err != nil {
			t.Errorf("limit %s offset %s: %v", c.limit, c.offset, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("limit %s offset %s: %v", c.limit, c.offset, err)
		}
	}
}

func TestRawJSONHelpersAcceptWhitespace(t *testing.T) {
	meta, err := metadataJSON(json.RawMessage(" \n{\"a\": 1} "))
	if err != nil || meta == nil || *meta != `{"a":1}` {
		t.Errorf("whitespace-wrapped metadata: %v %v", meta, err)
	}
	if meta, err := metadataJSON(json.RawMessage(" null ")); err != nil || meta != nil {
		t.Errorf("whitespace-wrapped null metadata: %v %v", meta, err)
	}
	if _, err := metadataJSON(json.RawMessage(`[1]`)); err == nil {
		t.Error("an array is not a plain object")
	}
	page, err := PaginateContent("a\nb\nc", json.RawMessage(" 2 "), json.RawMessage(" null "))
	if err != nil || page == nil || page.Text != "[lines 2-3 of 3]\n\nb\nc" {
		t.Errorf("whitespace-wrapped offset: %+v %v", page, err)
	}
}

// A save drops the server-owned keys from the metadata it is given
// (LLM-1314), at the top level only, and keeps the rest in its order. A
// value that is not a plain object is still refused, and the size limit is
// still applied.
func TestMetadataDropsServerOwnedKeys(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{"session_id":"s","purged_at":"2026-01-01","file_size":9}`, `{"session_id":"s","file_size":9}`},
		{`{"cognitive_type":"episodic","_enriched_at":"2099-01-01T00:00:00Z","a":1}`, `{"a":1}`},
		{`{"dreamed_at":"2099-01-01T00:00:00Z","a":1}`, `{"a":1}`},
		// An empty purged_at stopped the retention purge too (its guard is
		// IS NULL), so it goes as well.
		{`{"purged_at":"","a":1}`, `{"a":1}`},
		{`{"purged_at":"x"}`, `{}`},
		// Only the top level: a nested key with the same name is the
		// client's own data.
		{`{"a":{"purged_at":"x"}}`, `{"a":{"purged_at":"x"}}`},
		{`{"counterpart":"bob"}`, `{"counterpart":"bob"}`},
	}
	for _, c := range cases {
		meta, err := metadataJSON(json.RawMessage(c.in))
		if err != nil || meta == nil || *meta != c.want {
			t.Errorf("metadata %s: got %v %v, want %s", c.in, meta, err, c.want)
		}
	}
	for _, in := range []string{`{} {}`, `{"purged_at":1} x`, `"{}"`} {
		if meta, err := metadataJSON(json.RawMessage(in)); err == nil {
			t.Errorf("metadata %s was accepted as %v", in, meta)
		}
	}

	// Dropping a key leaves the rest serialized as jsutil.Stringify writes
	// it: array-index keys first and ascending, numbers as JavaScript
	// writes them, a repeated key's last value.
	withKeys := `{"b":1,"10":"x","purged_at":"p","2":1.50,"cognitive_type":"c","a":1e21,"_enriched_at":"e","b":2}`
	withoutKeys := `{"b":1,"10":"x","2":1.50,"a":1e21,"b":2}`
	want, err := jsutil.Stringify([]byte(withoutKeys))
	if err != nil {
		t.Fatal(err)
	}
	if meta, err := metadataJSON(json.RawMessage(withKeys)); err != nil || meta == nil || *meta != want {
		t.Errorf("metadata %s: got %v %v, want %s", withKeys, meta, err, want)
	}
}

// The 10 KB limit is on the metadata as stored, after the server-owned keys
// are dropped, and counted in UTF-16 units. The value is emoji, two units
// (four bytes, one rune) each, so a count in bytes or runes fails the test:
// {"a":"<5116 emoji>"} is 5116 * 2 + 8 = 10240 units.
func TestMetadataSizeLimitAfterTheDrop(t *testing.T) {
	value := strings.Repeat("\U0001F600", 5116)
	atLimit := `{"a":"` + value + `"}`
	if meta, err := metadataJSON(json.RawMessage(atLimit)); err != nil || meta == nil || *meta != atLimit {
		t.Errorf("10240 units: %v %v, want stored as given", meta, err)
	}
	overLimit := `{"a":"` + value + `x"}`
	if meta, err := metadataJSON(json.RawMessage(overLimit)); err == nil {
		t.Errorf("10241 units: stored as %v, want refused", meta)
	}
	withBigKey := `{"a":"` + value + `","purged_at":"` + strings.Repeat("p", 20000) + `"}`
	if meta, err := metadataJSON(json.RawMessage(withBigKey)); err != nil || meta == nil || *meta != atLimit {
		t.Errorf("a large dropped key: %v %v, want the kept object, unchanged", meta, err)
	}
}

func TestStringifyRejectsTrailingData(t *testing.T) {
	for _, in := range []string{`{} {}`, `{} garbage`, `[1]]`} {
		if out, err := jsutil.Stringify([]byte(in)); err == nil {
			t.Errorf("Stringify(%q) = %q, want an error as JSON.parse throws", in, out)
		}
	}
	if out, err := jsutil.Stringify([]byte(" {} \n")); err != nil || out != "{}" {
		t.Errorf("trailing whitespace: %q %v", out, err)
	}
}

func TestMetadataWithALoneSurrogateFailsAsInNode(t *testing.T) {
	bad := []string{`{"x":"\ud800"}`, `{"x":"\udc00"}`, `{"x":"\ud800\u0041"}`, `{"x":"\ud800"}  `, `{"\ud83d":1}`}
	for _, in := range bad {
		if _, err := metadataJSON(json.RawMessage(in)); err == nil {
			t.Errorf("metadata %s was accepted", in)
		}
	}
	good := []string{`{"x":"\ud83d\ude00"}`, `{"x":"\\ud800"}`, `{"x":"\u00e9"}`}
	for _, in := range good {
		if _, err := metadataJSON(json.RawMessage(in)); err != nil {
			t.Errorf("metadata %s: %v", in, err)
		}
	}
}
