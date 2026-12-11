package httpapi

import (
	"net/http"
	"strconv"
	"sync"
	"time"
)

// admission.go — a process-wide bound on the request bodies held in memory
// at once (LLM-1296).
//
// Every route reads its whole body before it does anything else: up to
// MaxBodyBytes for JSON (ParseJSONBody), MaxFormBytes for a form, and 4 MiB
// on /mcp. The body then lives on, several times over, while the handler
// runs: the raw bytes, a charset-decoded or repaired copy, the strings
// json.Unmarshal makes from it, and on /v1/mail/send the base64-decoded
// images. nginx counts connections and requests per client address, so many
// clients together can still make the process hold more bodies than the
// 2 GB VPS has room for.
//
// Admission is a byte budget, taken before any body byte is read and given
// back when the handler returns. A request is charged its Content-Length,
// which net/http enforces (the handler cannot read past it), so the charge
// is the most the request can bring in. A request the budget cannot take is
// answered 503 at once, without reading its body: it never waits, so it
// holds nothing while the server is short of memory.
//
// Small bodies are never refused because of large ones: a body over
// AdmissionSmallBody is admitted only while the bytes in flight stay within
// AdmissionLargeCeiling, which leaves the rest of AdmissionBudget to small
// bodies alone. A request with no body is charged nothing and never refused.
//
// The limits are far above real traffic. In the week to 2026-12-11 the
// largest body was a 2.97 MB mail with image attachments, and no two bodies
// over 64 KiB were ever in flight together (request_log). Salem's
// /v1/chat/send bodies stay under 64 KiB and code-review diffs by mail under
// 450 KiB.
const (
	// AdmissionBudget is the most body bytes all requests in flight may
	// declare together.
	AdmissionBudget = 40 << 20
	// AdmissionLargeCeiling is the most body bytes in flight once a large
	// body is admitted: four bodies at MaxBodyBytes, or seven 3 MB mails with
	// images.
	AdmissionLargeCeiling = 24 << 20
	// AdmissionSmallBody is the largest body that counts as small: room for
	// salem's chat context and the routine MCP and admin traffic.
	AdmissionSmallBody = 256 << 10

	// admissionRetryAfter is the Retry-After of a refusal, in seconds. Large
	// requests in prod finish in under 300 ms, so a few seconds frees room.
	admissionRetryAfter = 2
	// admissionLogInterval spaces the log lines about refusals, so a flood
	// of refused requests writes one line a minute with a count, not a line
	// each.
	admissionLogInterval = time.Minute
)

// Admission is the byte budget. The zero value is not usable; use
// NewAdmission. One Admission serves the whole process: server.Handler makes
// it once.
type Admission struct {
	Budget       int64
	LargeCeiling int64
	SmallBody    int64

	// Refuse writes the 503 for a request the budget cannot take. Nil writes
	// WriteAdmissionRefused. The server sets it so /mcp gets a JSON-RPC
	// error, which MCP clients show as text.
	Refuse func(w http.ResponseWriter, r *http.Request)
	// OnRefuse reports refusals: at most one call each admissionLogInterval,
	// with the number of refusals since the last call and the latest one's
	// path, charge and the bytes in flight when it came. Nil reports nothing.
	OnRefuse func(path string, charge, inFlight int64, refused int)

	mu       sync.Mutex
	inFlight int64
	// refused and lastReport throttle OnRefuse.
	refused    int
	lastReport time.Time
}

// NewAdmission is an Admission with the production limits.
func NewAdmission() *Admission {
	return &Admission{Budget: AdmissionBudget, LargeCeiling: AdmissionLargeCeiling, SmallBody: AdmissionSmallBody}
}

// Middleware charges each request before next reads its body, and gives the
// charge back when next returns. It must sit before ParseJSONBody and every
// other body reader.
func (a *Admission) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		charge := bodyCharge(r)
		if charge == 0 {
			next.ServeHTTP(w, r)
			return
		}
		inFlight, ok := a.acquire(charge)
		if !ok {
			a.refuse(w, r, charge, inFlight)
			return
		}
		// defer gives the charge back on every way out of next, a panic
		// included (Recover sits outside this middleware too).
		defer a.release(charge)
		next.ServeHTTP(w, r)
	})
}

// bodyCharge is the most body bytes a request can make the server hold. A
// known Content-Length is the exact bound; it is capped at MaxBodyBytes, the
// most any reader here reads (a longer JSON body is refused 413 unread). A
// body of unknown length (chunked) is charged MaxBodyBytes. nginx buffers
// each body and sends a Content-Length, so in production every body has one.
func bodyCharge(r *http.Request) int64 {
	if r.Body == nil || r.Body == http.NoBody {
		return 0
	}
	if r.ContentLength < 0 || r.ContentLength > MaxBodyBytes {
		return MaxBodyBytes
	}
	return r.ContentLength
}

// acquire takes charge from the budget if there is room for it. It returns
// the bytes in flight before the request, for the refusal report.
func (a *Admission) acquire(charge int64) (int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	limit := a.Budget
	if charge > a.SmallBody {
		limit = a.LargeCeiling
	}
	if a.inFlight+charge > limit {
		return a.inFlight, false
	}
	a.inFlight += charge
	return a.inFlight - charge, true
}

func (a *Admission) release(charge int64) {
	a.mu.Lock()
	a.inFlight -= charge
	a.mu.Unlock()
}

// InFlight is the body bytes the requests in flight hold.
func (a *Admission) InFlight() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inFlight
}

func (a *Admission) refuse(w http.ResponseWriter, r *http.Request, charge, inFlight int64) {
	// Connection: close tells net/http not to read the unread body to reuse
	// the connection: the body is not read at all.
	w.Header().Set("Connection", "close")
	w.Header().Set("Retry-After", strconv.Itoa(admissionRetryAfter))
	if a.Refuse != nil {
		a.Refuse(w, r)
	} else {
		WriteAdmissionRefused(w)
	}

	a.mu.Lock()
	a.refused++
	now := time.Now()
	report := a.OnRefuse != nil && now.Sub(a.lastReport) >= admissionLogInterval
	refused := a.refused
	if report {
		a.refused = 0
		a.lastReport = now
	}
	a.mu.Unlock()
	if report {
		a.OnRefuse(RawPath(r), charge, inFlight, refused)
	}
}

// AdmissionRefusedMessage tells the client the refusal is temporary.
const AdmissionRefusedMessage = "The server is busy with other large requests. Retry in a few seconds."

// WriteAdmissionRefused is the 503 of a /v1 or other JSON route. Retry-After
// and Connection: close are set by the caller.
func WriteAdmissionRefused(w http.ResponseWriter) {
	WriteError(w, http.StatusServiceUnavailable, "SERVER_BUSY", AdmissionRefusedMessage)
}
