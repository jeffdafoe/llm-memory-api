package server

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNginxLogsNoQuery runs the access log format of the production nginx site
// in a real nginx (LLM-1135): a line may not have a query string. It skips
// where nginx is not installed, except in CI, where it must run.
func TestNginxLogsNoQuery(t *testing.T) {
	nginx := nginxPath(t)
	raw, err := os.ReadFile("../../../../infrastructure/roles/nginx/templates/site-production.conf.j2")
	if err != nil {
		t.Fatal(err)
	}
	// The whole template needs Ansible to render; this part is plain nginx.
	const from, to = "map $request_uri $memory_log_path", "# Default catch-all"
	_, rest, found := strings.Cut(string(raw), from)
	format, _, ended := strings.Cut(rest, to)
	if !found || !ended {
		t.Fatalf("the template has no text from %q to %q", from, to)
	}

	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	conf := "daemon off;\npid " + dir + "/nginx.pid;\nevents {}\nhttp {\n" + nginxTempPaths(dir) + from + format +
		"server {\nlisten " + addr + ";\nlocation / { return 200; }\n" +
		"access_log " + dir + "/access.log memory_no_query;\n}\n}\n"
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

	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/mcp?x=1&token=not-for-logs", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Referer", "https://memory.test/register?code=not-for-logs")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// nginx writes the line after it has sent the answer.
	var logs string
	for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(20 * time.Millisecond) {
		access, _ := os.ReadFile(filepath.Join(dir, "access.log"))
		logs = string(access)
		if strings.Contains(logs, "\n") {
			break
		}
	}
	if !strings.Contains(logs, `"POST /mcp HTTP/1.1" 200`) || !strings.Contains(logs, `"https://memory.test/register"`) {
		t.Errorf("access log lines are not as expected:\n%s", logs)
	}
	if strings.Contains(logs, "not-for-logs") {
		t.Errorf("the access log has the query string:\n%s", logs)
	}
}

// nginxPath skips the test where nginx is not installed, except in CI.
func nginxPath(t *testing.T) string {
	t.Helper()
	nginx, err := exec.LookPath("nginx")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("nginx is not installed on the CI runner")
		}
		t.Skip("nginx is not installed")
	}
	return nginx
}

// nginxTempPaths keeps nginx out of the system's directories, which a test
// may not write to.
func nginxTempPaths(dir string) string {
	var temp strings.Builder
	for _, kind := range []string{"client_body", "proxy", "fastcgi", "uwsgi", "scgi"} {
		fmt.Fprintf(&temp, "%s_temp_path %s/%s;\n", kind, dir, kind)
	}
	return temp.String()
}

// TestNginxLimitsLoad checks in a real nginx that the limits of the production
// site are valid and that rate-limiting.conf has the zones they name.
func TestNginxLimitsLoad(t *testing.T) {
	nginx := nginxPath(t)
	const templates = "../../../../infrastructure/roles/nginx/templates/"
	zones, err := os.ReadFile(templates + "rate-limiting.conf.j2")
	if err != nil {
		t.Fatal(err)
	}
	site, err := os.ReadFile(templates + "site-production.conf.j2")
	if err != nil {
		t.Fatal(err)
	}
	// Each limit line gets a location of its own: one block cannot repeat a
	// setting.
	var locations strings.Builder
	for i, line := range strings.Split(string(site), "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "limit_") {
			fmt.Fprintf(&locations, "location /%d { %s }\n", i, line)
		}
	}
	if !strings.Contains(locations.String(), "limit_conn ") {
		t.Fatal("the template has no connection limit")
	}
	dir := t.TempDir()
	conf := "pid " + dir + "/nginx.pid;\nevents {}\nhttp {\naccess_log off;\n" + nginxTempPaths(dir) + string(zones) +
		"server {\nlisten 127.0.0.1:8099;\n" + locations.String() + "}\n}\n"
	file := filepath.Join(dir, "nginx.conf")
	if err := os.WriteFile(file, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	// -t reads the configuration and stops.
	if out, err := exec.Command(nginx, "-t", "-e", "stderr", "-p", dir, "-c", file).CombinedOutput(); err != nil {
		t.Errorf("nginx refuses the limits: %v\n%s", err, out)
	}
}
