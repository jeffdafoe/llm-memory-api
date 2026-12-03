package server

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNginxLogsNoQuery runs two parts of the production nginx site in a real
// nginx: the log format, and the location for /mcp with a login in the URL
// (LLM-1135). No log may have a query string. It skips where nginx is not
// installed, except in CI, where it must run.
func TestNginxLogsNoQuery(t *testing.T) {
	nginx, err := exec.LookPath("nginx")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("nginx is not installed on the CI runner")
		}
		t.Skip("nginx is not installed")
	}
	raw, err := os.ReadFile("../../../../infrastructure/roles/nginx/templates/site-production.conf.j2")
	if err != nil {
		t.Fatal(err)
	}
	// The whole template needs Ansible to render; these parts only have plain
	// {{ variables }}.
	part := func(from, to string) string {
		_, rest, found := strings.Cut(string(raw), from)
		text, _, ended := strings.Cut(rest, to)
		if !found || !ended {
			t.Fatalf("the template has no text from %q to %q", from, to)
		}
		return from + text
	}
	format := part("map $request_uri $memory_log_path", "# Default catch-all")
	mcp := part("if ($args ~* token)", "# All other requests")

	arrived := make(chan string, 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		arrived <- r.Method + " " + r.URL.RequestURI()
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))

	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	var temp strings.Builder
	for _, kind := range []string{"client_body", "proxy", "fastcgi", "uwsgi", "scgi"} {
		fmt.Fprintf(&temp, "%s_temp_path %s/%s;\n", kind, dir, kind)
	}
	conf := "daemon off;\npid /var/log/nginx/nginx.pid;\nevents {}\nhttp {\n" + temp.String() +
		"limit_req_zone $binary_remote_addr zone=api_limit:1m rate=30r/s;\n" + format +
		"server {\nlisten " + addr + ";\n" + mcp +
		"location / { proxy_pass http://127.0.0.1:{{ memory_api_port }}; }\n" +
		"access_log /var/log/nginx/access.log memory_no_query;\n" +
		"error_log /var/log/nginx/{{ project_name }}_{{ domain }}_error.log;\n}\n}\n"
	conf = strings.NewReplacer(
		"{{ memory_api_port }}", port, "{{ project_name }}", "memory", "{{ domain }}", "test",
		"/var/log/nginx/", dir+"/",
	).Replace(conf)
	file := filepath.Join(dir, "nginx.conf")
	if err := os.WriteFile(file, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}

	var output strings.Builder
	cmd := exec.Command(nginx, "-e", "stderr", "-p", dir, "-c", file)
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		<-exited
	}()
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if conn, err := net.Dial("tcp", addr); err == nil {
			conn.Close()
			break
		}
		select {
		case <-exited:
			t.Fatalf("nginx did not start:\n%s", output.String())
		default:
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("nginx did not listen within 10s")
		}
	}

	post := func(target string, want int) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "http://"+addr+target, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Referer", "https://memory.test/register?code=not-for-logs")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s = %d, want %d", target, resp.StatusCode, want)
		}
	}
	// The server still gets the path and the token.
	const login = "/mcp?x=1&token=not-for-logs"
	for _, target := range []string{login, "/mcp"} {
		post(target, http.StatusOK)
		if got := <-arrived; got != "POST "+target {
			t.Errorf("the server got %q, want %q", got, "POST "+target)
		}
	}
	upstream.Close()
	post(login, http.StatusBadGateway)
	// The same failure on another path does reach the error log. That log writes
	// the referer in full, so this request has none.
	resp, err := http.Get("http://" + addr + "/other?canary")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	var logs, errorLog string
	for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(20 * time.Millisecond) {
		access, _ := os.ReadFile(filepath.Join(dir, "access.log"))
		errors, _ := os.ReadFile(filepath.Join(dir, "memory_test_error.log"))
		logs, errorLog = string(access), string(errors)
		if strings.Count(logs, "\n") == 4 && strings.Contains(errorLog, "canary") {
			break
		}
	}
	if !strings.Contains(logs, `"POST /mcp HTTP/1.1" 200`) || !strings.Contains(logs, `"https://memory.test/register"`) {
		t.Errorf("access log lines are not as expected:\n%s", logs)
	}
	if !strings.Contains(errorLog, "canary") {
		t.Errorf("error log has no line for the other path:\n%s", errorLog)
	}
	if strings.Contains(logs+errorLog, "not-for-logs") {
		t.Errorf("a log has the query string:\n%s%s", logs, errorLog)
	}
}
