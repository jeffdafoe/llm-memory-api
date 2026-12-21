package staleness

import (
	"reflect"
	"strings"
	"testing"
)

// The batch output example from needrestart's README.batch.md.
const readmeNeedrestart = `NEEDRESTART-VER: 2.1
NEEDRESTART-KCUR: 3.19.3-tl1+
NEEDRESTART-KEXP: 3.19.3-tl1+
NEEDRESTART-KSTA: 1
NEEDRESTART-UCSTA: 1
NEEDRESTART-UCCUR: 0x0a20102d
NEEDRESTART-UCEXP: 0x0a20102d
NEEDRESTART-SVC: systemd-journald.service
NEEDRESTART-SVC: systemd-machined.service
NEEDRESTART-CONT: LXC web1
NEEDRESTART-SESS: metabase @ user manager service
NEEDRESTART-SESS: root @ session #28017
`

func TestParseNeedrestartReadmeExample(t *testing.T) {
	got := ParseNeedrestart(readmeNeedrestart)
	if len(got.Problems) != 0 {
		t.Fatalf("problems %q", got.Problems)
	}
	want := &Restarts{
		Services:           []string{"systemd-journald.service", "systemd-machined.service"},
		Containers:         []string{"LXC web1"},
		Sessions:           []string{"metabase @ user manager service", "root @ session #28017"},
		MicrocodeRunning:   "0x0a20102d",
		MicrocodeAvailable: "0x0a20102d",
	}
	if !reflect.DeepEqual(got.Restarts, want) {
		t.Fatalf("restarts %+v", got.Restarts)
	}
}

func TestParseNeedrestart(t *testing.T) {
	cases := []struct {
		name     string
		out      string
		restarts *Restarts
		problems []string
	}{
		{
			name: "clean run is nothing",
			out:  cleanNeedrestart,
		},
		{
			// AssessReboot owns the kernel: KSTA 3 alone is not a finding.
			name: "a pending kernel is ignored",
			out:  "NEEDRESTART-VER: 3.8\nNEEDRESTART-KCUR: 6.12.113+deb13-amd64\nNEEDRESTART-KEXP: 6.12.120+deb13-amd64\nNEEDRESTART-KSTA: 3\n",
		},
		{
			name: "obsolete microcode",
			out:  "NEEDRESTART-VER: 3.8\r\nNEEDRESTART-UCSTA: 2\r\nNEEDRESTART-UCCUR: 0x0a201016\r\nNEEDRESTART-UCEXP: 0x0a20102d\r\n",
			restarts: &Restarts{Services: []string{}, Containers: []string{}, Sessions: []string{},
				MicrocodeObsolete: true, MicrocodeRunning: "0x0a201016", MicrocodeAvailable: "0x0a20102d"},
		},
		{
			name:     "a repeated service counts once",
			out:      "NEEDRESTART-VER: 3.8\nNEEDRESTART-SVC: nginx.service\nNEEDRESTART-SVC: nginx.service\n\n",
			restarts: &Restarts{Services: []string{"nginx.service"}, Containers: []string{}, Sessions: []string{}},
		},
		{
			name:     "empty finding records are problems",
			out:      "NEEDRESTART-VER: 3.8\nNEEDRESTART-SVC:\nNEEDRESTART-CONT: \nNEEDRESTART-SESS:\t\n",
			problems: []string{`empty needrestart line: "NEEDRESTART-SVC:"`, `empty needrestart line: "NEEDRESTART-CONT: "`, `empty needrestart line: "NEEDRESTART-SESS:\t"`},
		},
		{
			name:     "an empty version is not batch output",
			out:      "NEEDRESTART-VER:\nNEEDRESTART-KSTA: 1\n",
			problems: []string{`empty needrestart line: "NEEDRESTART-VER:"`, "needrestart printed no NEEDRESTART-VER line, so its output is not batch output"},
		},
		{
			name:     "no output is a problem",
			out:      "",
			problems: []string{"needrestart printed no NEEDRESTART-VER line, so its output is not batch output"},
		},
		{
			name:     "a stray line and an unknown microcode status are problems; the services still count",
			out:      "Scanning processes...\nNEEDRESTART-VER: 3.8\nNEEDRESTART-UCSTA: 9\nNEEDRESTART-SVC: ssh.service\n",
			restarts: &Restarts{Services: []string{"ssh.service"}, Containers: []string{}, Sessions: []string{}},
			problems: []string{
				`unexpected needrestart line: "Scanning processes..."`,
				`unexpected needrestart microcode status: "9"`,
			},
		},
	}
	for _, c := range cases {
		got := ParseNeedrestart(c.out)
		if !reflect.DeepEqual(got.Restarts, c.restarts) {
			t.Errorf("%s: restarts %+v, want %+v", c.name, got.Restarts, c.restarts)
		}
		if !reflect.DeepEqual(got.Problems, c.problems) {
			t.Errorf("%s: problems %q, want %q", c.name, got.Problems, c.problems)
		}
	}
}

func TestReportRestartsSection(t *testing.T) {
	report := BuildReport(ReportInput{
		Host: "host5",
		Restarts: &Restarts{
			Services:           []string{"nginx.service", "postgresql@17-main.service"},
			Containers:         []string{},
			Sessions:           []string{"jeff @ session #12"},
			MicrocodeObsolete:  true,
			MicrocodeRunning:   "0x0a201016",
			MicrocodeAvailable: "0x0a20102d",
		},
	})
	if report == nil {
		t.Fatal("no report")
	}
	if want := "Staleness check (host5): 2 services to restart, 1 session to restart, obsolete microcode"; report.Subject != want {
		t.Errorf("subject %q", report.Subject)
	}
	want := strings.Join([]string{
		"Weekly staleness check for **host5**. Nothing was installed.",
		"",
		"## Restarts needed",
		"",
		"These still run code from before an upgrade, so its fixes are not in effect for them yet:",
		"",
		"- Service `nginx.service`",
		"- Service `postgresql@17-main.service`",
		"- Session `jeff @ session #12`",
		"",
		"Restart a service with `sudo systemctl restart <name>`. A reboot restarts them all.",
		"A login session picks up the new code when its user logs out and in again. A user manager (`user@<uid>.service`) can outlive the logout: restart it with `sudo systemctl restart user@<uid>.service`, or reboot.",
		"",
		"The CPU microcode is obsolete (running 0x0a201016, installed 0x0a20102d). Microcode loads at boot, so the next reboot applies it.",
		"",
	}, "\n")
	if report.Body != want {
		t.Errorf("body:\n%s\nwant:\n%s", report.Body, want)
	}
}

// The section sits after "Reboot needed" and before the updates.
func TestReportRestartsOrder(t *testing.T) {
	report := BuildReport(ReportInput{
		Host:     "host5",
		Upgrades: []Upgrade{{Name: "openssl", To: "3.5.4-1", Security: true}},
		Reboot:   &Reboot{Reasons: []string{"/var/run/reboot-required is set"}, Packages: []string{}},
		Restarts: &Restarts{Services: []string{}, Containers: []string{"LXC web1"}, Sessions: []string{}},
	})
	if want := "Staleness check (host5): reboot needed, 1 container to restart, 1 security update"; report.Subject != want {
		t.Errorf("subject %q", report.Subject)
	}
	reboot := strings.Index(report.Body, "## Reboot needed")
	restarts := strings.Index(report.Body, "## Restarts needed")
	security := strings.Index(report.Body, "## Security updates")
	if reboot < 0 || restarts < reboot || security < restarts {
		t.Errorf("sections out of order:\n%s", report.Body)
	}
	if strings.Contains(report.Body, "systemctl restart") {
		t.Errorf("service advice with no services:\n%s", report.Body)
	}
}
