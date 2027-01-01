package releasekeys

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
)

// keyFilesDir is where the client tools' self-update keeps its trust set.
const keyFilesDir = "../../../client/internal/selfupdate"

func get(t *testing.T, method string) *httptest.ResponseRecorder {
	t.Helper()
	top := httpapi.NewRawMux("", http.HandlerFunc(httpapi.NotFound))
	Register(top)
	w := httptest.NewRecorder()
	top.ServeHTTP(w, httptest.NewRequest(method, Path, nil))
	return w
}

// The page and the key files built into the client tools must say the same,
// in the way the page tells a reader to compare them. This fails while the
// backup key is still a placeholder.
func TestPageMatchesTheKeyFiles(t *testing.T) {
	files, err := filepath.Glob(keyFilesDir + "/release-*.pub")
	if err != nil {
		t.Fatal(err)
	}
	shown := map[string]bool{}
	for _, k := range keys {
		shown[k.File] = true
	}
	if len(shown) != len(keys) {
		t.Error("the page has a key file twice")
	}
	for _, file := range files {
		if !shown[filepath.Base(file)] {
			t.Errorf("the client tools trust %s, but the page does not show it", filepath.Base(file))
		}
	}
	// html/template writes "+" as "&#43;" in text; a browser shows it as "+".
	body := strings.ReplaceAll(get(t, http.MethodGet).Body.String(), "&#43;", "+")
	for _, k := range keys {
		data, err := os.ReadFile(filepath.Join(keyFilesDir, k.File))
		if err != nil {
			t.Error(err)
			continue
		}
		if k.Fingerprint == "" || fileFingerprint(k.File, data) != k.Fingerprint {
			t.Errorf("%s: the page says %q, the file holds:\n%s", k.File, k.Fingerprint, data)
		}
		if !strings.Contains(body, "<code>"+k.Fingerprint+"</code>") {
			t.Errorf("the page does not show the fingerprint of %s", k.File)
		}
	}
}

// fileFingerprint works out a key file's fingerprint the way the page tells a
// reader to, or returns "" when the file does not have the expected form.
func fileFingerprint(name string, data []byte) string {
	if strings.HasPrefix(name, "release-ed25519") {
		line, ok := strings.CutPrefix(string(data), "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEA")
		line, ended := strings.CutSuffix(line, "\n-----END PUBLIC KEY-----\n")
		if !ok || !ended {
			return ""
		}
		return line
	}
	block, rest := pem.Decode(data)
	if block == nil || len(rest) > 0 {
		return ""
	}
	sum := sha256.Sum256(block.Bytes)
	return base64.StdEncoding.EncodeToString(sum[:])
}

func TestPageHeaders(t *testing.T) {
	w := get(t, http.MethodGet)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("got %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'none'") {
		t.Errorf("Content-Security-Policy is %q", csp)
	}
	head := get(t, http.MethodHead)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("HEAD: %d, %d bytes", head.Code, head.Body.Len())
	}
}
