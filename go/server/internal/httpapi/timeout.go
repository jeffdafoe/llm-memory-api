package httpapi

import (
	"io"
	"net/http"
	"time"
)

// BodyTimeout bounds how long a request body may take to arrive. The bound
// ends with the body: what the handler does next, such as a model call or an
// open stream, can take as long as it needs.
//
// It starts here, not at the first read, because net/http itself reads the
// rest of a body that the handler left, before it sends the answer. A handler
// that streams for longer than the limit must read its body to the end first.
func BodyTimeout(limit time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			conn := http.NewResponseController(w)
			// The error is for a ResponseWriter without a connection (a
			// test's recorder), which needs no deadline.
			_ = conn.SetReadDeadline(time.Now().Add(limit))
			r.Body = &timedBody{ReadCloser: r.Body, conn: conn}
		}
		next.ServeHTTP(w, r)
	})
}

// timedBody removes the connection's read deadline when the body ends. The
// server goes on reading the connection to see the client hang up, and a
// deadline that passed there would cancel the request's context.
type timedBody struct {
	io.ReadCloser
	conn *http.ResponseController
}

func (b *timedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		_ = b.conn.SetReadDeadline(time.Time{})
	}
	return n, err
}
