package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// trackedBody is a request body that counts its reads, so a test can show a
// refused request's body was never touched.
type trackedBody struct {
	io.Reader
	reads *atomic.Int32
}

func (b trackedBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return b.Reader.Read(p)
}

func (b trackedBody) Close() error { return nil }

// jsonRequest is a POST of a JSON object of size bytes, whose reads count
// into reads.
func jsonRequest(size int, reads *atomic.Int32) *http.Request {
	payload := `{"x":"` + strings.Repeat("a", size-8) + `"}`
	r := httptest.NewRequest(http.MethodPost, "/v1/mail/send", nil)
	r.Body = trackedBody{Reader: strings.NewReader(payload), reads: reads}
	r.ContentLength = int64(len(payload))
	r.Header.Set("Content-Type", "application/json")
	return r
}

// admissionChain is Admission → WithState → ParseJSONBody → a handler that
// counts its calls, the order server.Handler uses (WithState only gives
// ParseJSONBody its State here).
func admissionChain(a *Admission, calls *atomic.Int32) http.Handler {
	return a.Middleware(WithState(ParseJSONBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))))
}

func smallAdmission() *Admission {
	return &Admission{Budget: 1000, LargeCeiling: 600, SmallBody: 100}
}

// The point of the ticket: with the budget full, a request is refused before
// the JSON parser reads a byte of its body, and the refusal says to retry.
func TestAdmissionRefusesBeforeBodyIsRead(t *testing.T) {
	a := smallAdmission()
	a.inFlight = 600 // a large request already holds the large ceiling
	var reads, calls atomic.Int32
	rec := httptest.NewRecorder()
	admissionChain(a, &calls).ServeHTTP(rec, jsonRequest(300, &reads))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", rec.Code)
	}
	if reads.Load() != 0 {
		t.Fatalf("body read %d times before the refusal, want 0", reads.Load())
	}
	if calls.Load() != 0 {
		t.Fatal("the handler ran for a refused request")
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After %q, want 2", got)
	}
	if got := rec.Header().Get("Connection"); got != "close" {
		t.Fatalf("Connection %q, want close", got)
	}
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "SERVER_BUSY" || !strings.Contains(body.Error.Message, "Retry") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if a.InFlight() != 600 {
		t.Fatalf("in flight %d after a refusal, want 600 unchanged", a.InFlight())
	}
}

// A large body cannot use the room kept for small ones: with the large
// ceiling reached, a large request is refused while a small one still goes
// through, up to the whole budget.
func TestAdmissionSmallBodiesPassWhileLargeAreRefused(t *testing.T) {
	a := smallAdmission()
	a.inFlight = 550
	var reads, calls atomic.Int32

	rec := httptest.NewRecorder()
	admissionChain(a, &calls).ServeHTTP(rec, jsonRequest(200, &reads))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("large: status %d, want 503", rec.Code)
	}

	rec = httptest.NewRecorder()
	admissionChain(a, &calls).ServeHTTP(rec, jsonRequest(90, &reads))
	if rec.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("small: status %d, handler calls %d; want 200, 1", rec.Code, calls.Load())
	}

	// The reserve is a floor, not a separate pool: small bodies are refused
	// once small and large together reach the whole budget.
	a.inFlight = 950
	rec = httptest.NewRecorder()
	admissionChain(a, &calls).ServeHTTP(rec, jsonRequest(90, &reads))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("small past the budget: status %d, want 503", rec.Code)
	}
}

// Large requests in flight together are admitted up to the large ceiling,
// the next one is refused, and room comes back when one finishes.
func TestAdmissionHoldsUntilHandlerReturns(t *testing.T) {
	a := smallAdmission()
	entered := make(chan struct{})
	finish := make(chan struct{})
	blocking := a.Middleware(WithState(ParseJSONBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-finish
	}))))

	var reads atomic.Int32
	done := make(chan struct{})
	for i := 0; i < 2; i++ {
		go func() {
			blocking.ServeHTTP(httptest.NewRecorder(), jsonRequest(300, &reads))
			done <- struct{}{}
		}()
		<-entered
	}
	if a.InFlight() != 600 {
		t.Fatalf("in flight %d with two 300-byte requests, want 600", a.InFlight())
	}

	var calls atomic.Int32
	rec := httptest.NewRecorder()
	admissionChain(a, &calls).ServeHTTP(rec, jsonRequest(300, &reads))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("third large: status %d, want 503", rec.Code)
	}

	finish <- struct{}{}
	<-done
	rec = httptest.NewRecorder()
	admissionChain(a, &calls).ServeHTTP(rec, jsonRequest(300, &reads))
	if rec.Code != http.StatusOK {
		t.Fatalf("after one finished: status %d, want 200", rec.Code)
	}

	finish <- struct{}{}
	<-done
	if a.InFlight() != 0 {
		t.Fatalf("in flight %d with nothing running, want 0", a.InFlight())
	}
}

// A handler that panics still gives its charge back.
func TestAdmissionReleasesOnPanic(t *testing.T) {
	a := smallAdmission()
	h := Recover(a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})))
	var reads atomic.Int32
	h.ServeHTTP(httptest.NewRecorder(), jsonRequest(300, &reads))
	if a.InFlight() != 0 {
		t.Fatalf("in flight %d after a panic, want 0", a.InFlight())
	}
}

// A request with no body is charged nothing, so it passes a full budget; a
// body of unknown length is charged MaxBodyBytes+1, the most ParseJSONBody
// reads of it; a Content-Length over
// MaxBodyBytes is charged MaxBodyBytes, the most any reader takes.
func TestAdmissionCharges(t *testing.T) {
	a := smallAdmission()
	a.inFlight = a.Budget
	var calls atomic.Int32
	rec := httptest.NewRecorder()
	admissionChain(a, &calls).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mail/check", nil))
	if rec.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("no body: status %d, handler calls %d; want 200, 1", rec.Code, calls.Load())
	}

	chunked := httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader("{}"))
	chunked.ContentLength = -1
	if got := bodyCharge(chunked); got != MaxBodyBytes+1 {
		t.Fatalf("unknown length charged %d, want %d", got, MaxBodyBytes+1)
	}
	huge := httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader("{}"))
	huge.ContentLength = 50 << 20
	if got := bodyCharge(huge); got != MaxBodyBytes {
		t.Fatalf("50 MiB declared charged %d, want %d", got, MaxBodyBytes)
	}
}

// The production limits admit any body the server accepts when nothing else
// is in flight, keep room for small bodies, and stay far above real traffic.
func TestAdmissionProductionLimits(t *testing.T) {
	a := NewAdmission()
	if a.LargeCeiling < 4*MaxBodyBytes {
		t.Fatalf("large ceiling %d admits fewer than four bodies at MaxBodyBytes", a.LargeCeiling)
	}
	if a.Budget-a.LargeCeiling < 32*a.SmallBody {
		t.Fatalf("room kept for small bodies (%d) is under 32 at the small limit", a.Budget-a.LargeCeiling)
	}
	// Salem's chat sends (64 KiB of context) must count as small.
	if a.SmallBody < 128<<10 {
		t.Fatalf("small body limit %d is under 128 KiB", a.SmallBody)
	}
}

// Refusals are reported once per interval, with how many there were.
func TestAdmissionReportsRefusalsThrottled(t *testing.T) {
	a := smallAdmission()
	a.inFlight = a.Budget
	var reports []int
	a.OnRefuse = func(path string, charge, inFlight int64, refused int) {
		if path != "/v1/mail/send" || charge != 50 || inFlight != a.Budget {
			t.Errorf("report path %q charge %d in flight %d", path, charge, inFlight)
		}
		reports = append(reports, refused)
	}
	var reads, calls atomic.Int32
	for i := 0; i < 3; i++ {
		admissionChain(a, &calls).ServeHTTP(httptest.NewRecorder(), jsonRequest(50, &reads))
	}
	if len(reports) != 1 || reports[0] != 1 {
		t.Fatalf("reports %v, want [1]: the first refusal reports, the next two wait", reports)
	}
	a.lastReport = a.lastReport.Add(-admissionLogInterval)
	admissionChain(a, &calls).ServeHTTP(httptest.NewRecorder(), jsonRequest(50, &reads))
	if len(reports) != 2 || reports[1] != 3 {
		t.Fatalf("reports %v, want [1 3]", reports)
	}
}
