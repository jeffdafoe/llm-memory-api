package staleness

import (
	"fmt"
	"regexp"
	"strings"
)

// needrestart's batch mode (`needrestart -b`) prints one `NEEDRESTART-<KEY>:
// <value>` line per fact (its README.batch.md). The keys this check reads:
//
//   - VER: needrestart's version. Every run prints it, so a run without it
//     did not produce batch output.
//   - SVC: a systemd service that still runs deleted (upgraded) libraries or
//     binaries. One line per service.
//   - CONT: a container in the same state. One line per container.
//   - SESS: a user session in the same state, as "<user> @ <session>".
//   - UCSTA: CPU microcode status: 0 unknown or failed to detect, 1 current,
//     2 obsolete. UCCUR and UCEXP are the running and the available revision.
//
// The kernel lines (KCUR, KEXP, KSTA) are ignored on purpose: AssessReboot
// owns the kernel check, so a new kernel is reported once, not twice.
var needrestartLine = regexp.MustCompile(`^NEEDRESTART-([A-Z]+):[ \t]*(.*)$`)

// noBatchOutput is the problem for output with no version line. Check leaves
// it out when the run itself failed, since the failure already says so.
const noBatchOutput = "needrestart printed no NEEDRESTART-VER line, so its output is not batch output"

// Restarts is what needrestart found still running old code.
type Restarts struct {
	Services   []string `json:"services"`
	Containers []string `json:"containers"`
	Sessions   []string `json:"sessions"`
	// MicrocodeObsolete is UCSTA 2. MicrocodeRunning and MicrocodeAvailable
	// are UCCUR and UCEXP, "" when the run did not print them.
	MicrocodeObsolete  bool   `json:"microcodeObsolete"`
	MicrocodeRunning   string `json:"microcodeRunning"`
	MicrocodeAvailable string `json:"microcodeAvailable"`
}

// NeedrestartResult is what ParseNeedrestart read: Restarts is nil when
// nothing needs a restart; Problems are output it could not make sense of.
type NeedrestartResult struct {
	Restarts *Restarts
	Problems []string
}

// ParseNeedrestart reads `needrestart -b` output. A line that is not a
// NEEDRESTART line is a problem, as is output with no VER line or a UCSTA
// that is not 0, 1 or 2: a silent misread would look like all clear.
// UCSTA 0 is not a finding: a virtual machine usually cannot read its
// microcode, and that would report every week.
func ParseNeedrestart(out string) NeedrestartResult {
	r := &Restarts{Services: []string{}, Containers: []string{}, Sessions: []string{}}
	var problems []string
	sawVersion := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		m := needrestartLine.FindStringSubmatch(line)
		if m == nil {
			problems = append(problems, fmt.Sprintf("unexpected needrestart line: %q", line))
			continue
		}
		key, value := m[1], strings.TrimSpace(m[2])
		// An empty record is a problem, not "nothing to restart": a version
		// line with no version is not proof of a batch run, and an empty
		// SVC/CONT/SESS line means a finding was lost.
		if value == "" && (key == "VER" || key == "SVC" || key == "CONT" || key == "SESS") {
			problems = append(problems, fmt.Sprintf("empty needrestart line: %q", line))
			continue
		}
		switch key {
		case "VER":
			sawVersion = true
		case "SVC":
			r.Services = appendNew(r.Services, value)
		case "CONT":
			r.Containers = appendNew(r.Containers, value)
		case "SESS":
			r.Sessions = appendNew(r.Sessions, value)
		case "UCSTA":
			switch value {
			case "0", "1":
			case "2":
				r.MicrocodeObsolete = true
			default:
				problems = append(problems, fmt.Sprintf("unexpected needrestart microcode status: %q", value))
			}
		case "UCCUR":
			r.MicrocodeRunning = value
		case "UCEXP":
			r.MicrocodeAvailable = value
		}
	}
	if !sawVersion {
		problems = append(problems, noBatchOutput)
	}
	if len(r.Services) == 0 && len(r.Containers) == 0 && len(r.Sessions) == 0 && !r.MicrocodeObsolete {
		r = nil
	}
	return NeedrestartResult{Restarts: r, Problems: problems}
}

// appendNew appends value unless it is already in list.
func appendNew(list []string, value string) []string {
	for _, v := range list {
		if v == value {
			return list
		}
	}
	return append(list, value)
}

// countRestarts is the subject-line counts for Restarts, in report order.
func countRestarts(r *Restarts) []string {
	var counts []string
	count := func(n int, one, many string) {
		if n == 1 {
			counts = append(counts, "1 "+one)
		} else if n > 1 {
			counts = append(counts, fmt.Sprintf("%d %s", n, many))
		}
	}
	count(len(r.Services), "service to restart", "services to restart")
	count(len(r.Containers), "container to restart", "containers to restart")
	count(len(r.Sessions), "session to restart", "sessions to restart")
	if r.MicrocodeObsolete {
		counts = append(counts, "obsolete microcode")
	}
	return counts
}

// describeRestarts is the "Restarts needed" section, blank line included.
func describeRestarts(r *Restarts) []string {
	lines := []string{"## Restarts needed", ""}
	if len(r.Services)+len(r.Containers)+len(r.Sessions) > 0 {
		lines = append(lines, "These still run code from before an upgrade, so its fixes are not in effect for them yet:", "")
		for _, s := range r.Services {
			lines = append(lines, "- Service `"+s+"`")
		}
		for _, c := range r.Containers {
			lines = append(lines, "- Container `"+c+"`")
		}
		for _, s := range r.Sessions {
			lines = append(lines, "- Session `"+s+"`")
		}
		lines = append(lines, "")
		if len(r.Services) > 0 {
			lines = append(lines, "Restart a service with `sudo systemctl restart <name>`. A reboot restarts them all.")
		}
		if len(r.Sessions) > 0 {
			lines = append(lines, "A login session picks up the new code when its user logs out and in again. A user manager (`user@<uid>.service`) can outlive the logout: restart it with `sudo systemctl restart user@<uid>.service`, or reboot.")
		}
		lines = append(lines, "")
	}
	if r.MicrocodeObsolete {
		line := "The CPU microcode is obsolete"
		if r.MicrocodeRunning != "" && r.MicrocodeAvailable != "" {
			line += fmt.Sprintf(" (running %s, installed %s)", r.MicrocodeRunning, r.MicrocodeAvailable)
		}
		lines = append(lines, line+". Microcode loads at boot, so the next reboot applies it.", "")
	}
	return lines
}
