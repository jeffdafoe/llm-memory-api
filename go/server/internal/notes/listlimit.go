package notes

import (
	"encoding/json"
	"math"
	"strconv"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/pgbind"
)

// ListMaxLimit caps the limit a client's listing asks for (LLM-1313): MCP
// list_notes and REST documents/list passed the caller's limit straight to
// SQL LIMIT, so one call could return every note of a large namespace. 500
// is the page memory-sync asks for, so the cap does not change what it
// gets. The admin listing has the same cap (LLM-1437). List and ListLive
// themselves are not capped: dream and chunk call them with their own sizes.
const ListMaxLimit = 500

// ClientListLimit is a client's raw limit with ListMaxLimit applied. A value
// whose JavaScript Number() is past ListMaxLimit (a number, or a string such
// as "1000") becomes ListMaxLimit. One that is not a number becomes "NaN",
// which Postgres refuses: Postgres reads some spellings JavaScript does not
// ("1_000_000", "+0xFFFF"), so passing the text on would let them past the
// cap. Every other value is kept as it is, so absent or falsy still lists 50
// (List's default).
func ClientListLimit(raw json.RawMessage) json.RawMessage {
	if !pgbind.Truthy(raw) {
		return raw
	}
	n := jsutil.ToNumber(raw)
	if math.IsNaN(n) {
		return json.RawMessage(`"NaN"`)
	}
	if n <= ListMaxLimit {
		return raw
	}
	return json.RawMessage(strconv.Itoa(ListMaxLimit))
}
