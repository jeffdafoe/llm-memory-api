// Package releasekeys serves GET /release-keys: the fingerprints of the keys
// that sign the client tools' releases and devsync's (LLM-1406). The same
// fingerprints are in both repositories. The page is a second place to
// compare them, so a key swapped on GitHub alone can be noticed.
//
// The keys belong to the published releases, not to the server that shows
// them, so they are constants here and not config.
package releasekeys

import (
	"bytes"
	"html/template"
	"net/http"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
)

// Path is where the page is served.
const Path = "/release-keys"

// key is one row of the page.
type key struct {
	Name string
	// File is the public key's file name in the repositories.
	File string
	// Fingerprint is the raw 32-byte Ed25519 public key in base64.
	Fingerprint string
}

// keys is the trust set of the client tools' self-update
// (go/client/internal/selfupdate). TestPageMatchesTheKeyFiles compares the
// two.
var keys = []key{
	{"Signing key", "release-ed25519.pub", "K3Q1/t0kGMcae7fDJEBNnjmaOVmqSilEiXLpb559dDc="},
	{"Backup key", "release-ed25519-backup.pub", "ewkcNYKazqLkemunSTVSHL5ESd857a2zEesBQeS+nRM="},
}

// Register adds GET /release-keys (and HEAD, which the mux answers with GET).
func Register(m *httpapi.RawMux) {
	m.Handle(http.MethodGet, Path, http.HandlerFunc(servePage))
}

// page is built once at start: nothing on it changes while the server runs.
// template.Must panics on an error, which the package's tests would show.
var page = func() []byte {
	var out bytes.Buffer
	template.Must(template.New("releasekeys").Parse(pageHTML)).Execute(&out, keys)
	return out.Bytes()
}()

const pageHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Release Keys</title>
<style>
:root { color-scheme: light dark; --text: #1d1d1f; --line: #d9d9de; --bg: #ffffff; --link: #0b57d0; }
@media (prefers-color-scheme: dark) { :root { --text: #e8e8ea; --line: #3a3a40; --bg: #141416; --link: #8ab4f8; } }
body { margin: 0; background: var(--bg); color: var(--text); font: 16px/1.6 system-ui, -apple-system, "Segoe UI", Roboto, sans-serif; }
main { max-width: 46rem; margin: 0 auto; padding: 2rem 1rem 4rem; }
h1 { line-height: 1.25; }
a { color: var(--link); }
dt { margin-top: 1rem; font-weight: 600; }
dd { margin: .25rem 0 0; padding: .5rem .6rem; border: 1px solid var(--line); overflow-wrap: anywhere; }
code { font-size: .9em; }
</style>
</head>
<body>
<main>
<h1>Release Keys</h1>
<p>The client tools of <a href="https://github.com/jeffdafoe/llm-memory-api">llm-memory-api</a> and <a href="https://github.com/jeffdafoe/devsync">devsync</a> install an update only when one of these Ed25519 keys signed it. The backup key signs only when the signing key is lost or stolen.</p>
<dl>
{{range .}}<dt>{{.Name}} (<code>{{.File}}</code>)</dt>
<dd><code>{{.Fingerprint}}</code></dd>
{{end}}</dl>
<p>To check a key file from either repository, open it: the line between BEGIN and END must be <code>MCowBQYDK2VwAyEA</code> followed by the fingerprint shown here.</p>
</main>
</body>
</html>
`

func servePage(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// The page needs nothing but its own inline style.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	// A new key must show at once after a deploy.
	h.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(page)
	}
}
