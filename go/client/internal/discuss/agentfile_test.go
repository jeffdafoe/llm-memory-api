package discuss

import (
	"os"
	"strings"
	"testing"
)

func TestAgentFileInstallAndCheck(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	exe, base := "/opt/bin/discuss", "/home/u/.cache/llm-memory"

	err := CheckAgentFile(exe, base, ".agent.json")
	if err == nil || !strings.Contains(err.Error(), "discuss install-agent --config .agent.json") {
		t.Fatalf("missing agent file: %v", err)
	}

	path, err := InstallAgentFile(exe, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckAgentFile(exe, base, ""); err != nil {
		t.Fatalf("fresh install refused: %v", err)
	}
	// Another binary or work dir means the hook would check the wrong things
	if CheckAgentFile("/other/discuss", base, "") == nil || CheckAgentFile(exe, "/tmp/x", "") == nil {
		t.Error("agent file for another binary or work dir accepted")
	}
	// An edited file (say, tools widened) is refused
	data, _ := os.ReadFile(path)
	os.WriteFile(path, []byte(strings.Replace(string(data), "tools: Bash, Write", "tools: Bash, Read, Write, WebFetch", 1)), 0644)
	if CheckAgentFile(exe, base, "") == nil {
		t.Error("edited agent file accepted")
	}
}

func TestAgentFileContent(t *testing.T) {
	got := AgentFileContent("C:/dev/bin/discuss.exe", "C:/tmp/llm")
	for _, want := range []string{
		"name: discuss-worker\n",
		"tools: Bash, Write\n",
		"    - matcher: \"*\"\n",
		`command: "'C:/dev/bin/discuss.exe' hook --work-dir 'C:/tmp/llm' --exe 'C:/dev/bin/discuss.exe'"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("agent file lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "mcp__") || strings.Contains(got, "permissionMode") {
		t.Errorf("agent file grants more than it should:\n%s", got)
	}
}
