package httpapi

import (
	"context"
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
// back when the handler returns, or later when work the handler leaves
// running keeps the request's input (HoldAdmission). A request is charged
// its Content-Length, which net/http enforces (the handler cannot read past
// it), so the charge is the most the request can bring in. A request the
// budget cannot take is answered 503 at once and no handler reads its body:
// it never waits, so it holds nothing while the server is short of memory.
// (net/http itself may read and throw away some of the unread body as it
// closes the connection; it keeps none of it.)
//
// At least AdmissionBudget - AdmissionLargeCeiling (16 MiB) is kept for
// small bodies: a body over AdmissionSmallBody is admitted only while the
// bytes in flight, small and large together, stay within
// AdmissionLargeCeiling; a small body is admitted up to the whole budget.
// Large bodies can fill at most the ceiling, so small bodies are refused
// only once they hold the rest themselves. A request with no body is charged
// nothing and never refused.
//
// As a workload sample, not a bound: with the budget full (eight 3 MB image
// mails and sixty-four 256 KiB bodies, all parsed and kept), the requests
// held 92 MiB of heap, 2.4 times their body bytes. Image pixel decodes come
// on top: one at a time, of at most 100 MB (decodeSlots and MaxDecodeBytes in
// internal/mail/attachments.go).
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
	// AdmissionLargeCeiling bounds a large body's admission: it is admitted
	// only if the bytes in flight, small and large together and its own
	// included, stay within this. Room for four bodies at MaxBodyBytes, or
	// eight 3 MB mails with images.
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
// charge back when next returns, unless next handed it to work that goes on
// (HoldAdmission). It must sit before ParseJSONBody and every other body
// reader.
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
		ticket := &admissionTicket{admission: a, charge: charge}
		// defer gives the charge back on every way out of next, a panic
		// included (Recover sits outside this middleware too).
		defer ticket.handlerDone()
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), admissionTicketKey{}, ticket)))
	})
}

// bodyCharge is the most body bytes a request can make the server hold. A
// known Content-Length is the exact bound (net/http stops the body there);
// it is capped at MaxBodyBytes, because every reader refuses a longer
// declared body without reading it (ParseJSONBody 413, ReadForm over
// MaxFormBytes, /mcp over 4 MiB). A body of unknown length (chunked) is
// charged MaxBodyBytes+1, the most ParseJSONBody reads before it refuses;
// the other readers stop sooner. nginx buffers request bodies (our config
// leaves proxy_request_buffering on) and sends a Content-Length, so in
// production a chunked body is rare.
func bodyCharge(r *http.Request) int64 {
	if r.Body == nil || r.Body == http.NoBody {
		return 0
	}
	if r.ContentLength < 0 {
		return MaxBodyBytes + 1
	}
	if r.ContentLength > MaxBodyBytes {
		return MaxBodyBytes
	}
	return r.ContentLength
}

// admissionTicket is one admitted request's charge. It goes back once, when
// the handler has returned and every hold HoldAdmission gave out has been
// let go, whichever of those comes last.
type admissionTicket struct {
	admission *Admission
	charge    int64

	mu              sync.Mutex
	handlerReturned bool
	holds           int
	released        bool
}

type admissionTicketKey struct{}

func (t *admissionTicket) handlerDone() {
	t.mu.Lock()
	t.handlerReturned = true
	t.mu.Unlock()
	t.releaseIfDone()
}

func (t *admissionTicket) letGo() {
	t.mu.Lock()
	t.holds--
	t.mu.Unlock()
	t.releaseIfDone()
}

// releaseIfDone gives the charge back if nothing needs the input any more,
// and only the first time that is so.
func (t *admissionTicket) releaseIfDone() {
	t.mu.Lock()
	if t.released || !t.handlerReturned || t.holds > 0 {
		t.mu.Unlock()
		return
	}
	t.released = true
	t.mu.Unlock()
	t.admission.release(t.charge)
}

// HoldAdmission extends the request's charge past the handler's return, for
// work that keeps the request's input after the handler returns (a 2025-era
// MCP batch whose client hung up runs its calls to the end). The handler
// calls it before it returns; the work calls the returned function when it
// no longer needs the input. The charge goes back when both the handler has
// returned and every hold is let go, in either order. Calling the returned
// function more than once lets go once. A request with no charge (no body,
// or no Admission in the chain) gets a function that does nothing.
func HoldAdmission(r *http.Request) func() {
	ticket, _ := r.Context().Value(admissionTicketKey{}).(*admissionTicket)
	if ticket == nil {
		return func() {}
	}
	ticket.mu.Lock()
	ticket.holds++
	ticket.mu.Unlock()
	var once sync.Once
	return func() { once.Do(ticket.letGo) }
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
	// Connection: close tells net/http not to drain the unread body to reuse
	// the connection. It sends the answer first and closes the connection
	// after; it may read and discard some of the body on the way, keeping
	// none of it.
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
