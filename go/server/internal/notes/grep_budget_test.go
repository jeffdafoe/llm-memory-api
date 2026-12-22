package notes

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The byte budget of one grep (LLM-1437), through the REST route. A note
// holds at most 500 KB (note_maximum_size) and a grep reads at most 100, so
// without the budget one call loaded 50 MB.
const testGrepBudget = 8 << 20

// grepAnswer is documents/grep's answer. Truncated is nil when the answer
// has no such key.
type grepAnswer struct {
	Results []struct {
		Slug       string     `json:"slug"`
		MatchCount int        `json:"matchCount"`
		Matches    []GrepLine `json:"matches"`
	} `json:"results"`
	Truncated *bool `json:"truncated"`
}

// grepNotes greps for "a" in a namespace that holds one note per content.
func grepNotes(t *testing.T, contents ...string) (grepAnswer, string) {
	t.Helper()
	mock := testutil.NewMock(t)
	rows := pgxmock.NewRows([]string{"id", "namespace", "slug", "title", "content", "updated_at"})
	for i, content := range contents {
		title := "T"
		rows.AddRow(i+1, "owner", fmt.Sprintf("n%d", i+1), &title, content, nil)
	}
	mock.ExpectQuery("FROM documents").WithArgs("owner", "%a%", pgxmock.AnyArg()).WillReturnRows(rows)
	rt := &Routes{Service: &Service{DB: mock}, Namespaces: &permissions.Namespaces{DB: mock}}
	r := httpapi.WithStateValue(httptest.NewRequest("POST", "/v1/documents/grep", nil),
		&httpapi.State{AuthenticatedAgent: "owner", Body: json.RawMessage(`{"namespace":"owner","pattern":"a","limit":100}`)})
	rec := httptest.NewRecorder()
	if err := rt.grep(rec, r); err != nil {
		t.Fatal(err)
	}
	var got grepAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got, rec.Body.String()
}

// grep stops reading notes at the budget and says so. The notes come newest
// first, so the ones left out are the oldest.
func TestGrepStopsReadingAtTheByteBudget(t *testing.T) {
	contents := make([]string, 100)
	for i := range contents {
		contents[i] = "a\n" + strings.Repeat("x", 500*1024-2)
	}
	got, _ := grepNotes(t, contents...)
	want := testGrepBudget / (500 * 1024)
	if len(got.Results) != want || got.Results[0].Slug != "n1" || got.Truncated == nil || !*got.Truncated {
		t.Errorf("%d notes, want %d; truncated %v", len(got.Results), want, got.Truncated)
	}
}

// A line costs more in the answer than its text, so a note of very short
// lines meets the budget on the lines it would show. Its match count is
// still the whole note's.
func TestGrepStopsWritingAtTheByteBudget(t *testing.T) {
	const lines = 250 * 1024
	note := strings.Repeat("a\n", lines)
	got, body := grepNotes(t, note, note)
	if len(got.Results) != 1 || got.Results[0].MatchCount != lines || got.Truncated == nil || !*got.Truncated {
		t.Fatalf("%d notes, truncated %v", len(got.Results), got.Truncated)
	}
	if shown := len(got.Results[0].Matches); shown == 0 || len(body) > testGrepBudget {
		t.Errorf("%d lines in %d bytes", shown, len(body))
	}
}

// The budget counts a line as JSON writes it: a control character, which a
// REST save keeps, is one byte in the note and six in the answer.
func TestGrepCountsTheEscapedLines(t *testing.T) {
	note := "a" + strings.Repeat("\x01", 500_000)
	got, body := grepNotes(t, note, note, note)
	if len(body) > testGrepBudget || got.Truncated == nil || !*got.Truncated {
		t.Errorf("%d bytes, truncated %v", len(body), got.Truncated)
	}
	// The note whose line did not fit is still named, with its count.
	if n := len(got.Results); n != 3 || got.Results[2].MatchCount != 1 || len(got.Results[2].Matches) != 0 {
		t.Errorf("%d notes", n)
	}
}

// Notes that fill the read budget exactly go over the budget for the answer
// by the cost of their lines; the last line is then left out and marked.
func TestGrepStopsAtTheBudgetBetweenNotes(t *testing.T) {
	contents := make([]string, 17)
	for i := range contents {
		contents[i] = "a" + strings.Repeat("x", 511_999)
	}
	contents[16] = "a" + strings.Repeat("x", testGrepBudget-16*512_000-1)
	got, _ := grepNotes(t, contents...)
	if len(got.Results) != 17 || len(got.Results[16].Matches) != 0 || got.Truncated == nil || !*got.Truncated {
		t.Errorf("%d notes, truncated %v", len(got.Results), got.Truncated)
	}
}

// One note larger than the budget is still searched: a grep always reads
// one, so it cannot come back empty because of a note's size.
func TestGrepAlwaysReadsOneNote(t *testing.T) {
	got, _ := grepNotes(t, "a\n"+strings.Repeat("x", testGrepBudget), "a")
	if len(got.Results) != 1 || got.Results[0].MatchCount != 1 || got.Truncated == nil || !*got.Truncated {
		t.Errorf("%d notes, truncated %v", len(got.Results), got.Truncated)
	}
}

// A grep under the budget has the shape it always had: no truncated key.
func TestGrepLeavesAFullAnswerAsItWas(t *testing.T) {
	_, body := grepNotes(t, "a cat\nb")
	want := `{"results":[{"namespace":"owner","slug":"n1","title":"T","matchCount":1,"matches":[` +
		`{"lineNumber":1,"line":"a cat","isMatch":true},{"lineNumber":2,"line":"b","isMatch":false}]}]}`
	if body != want {
		t.Errorf("got %s\nwant %s", body, want)
	}
}
