package discuss

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"
)

// Logger writes timestamped messages to both stderr and a log file.
type Logger struct {
	logFile string
}

// NewLogger creates a logger that writes to the given file path.
// The file is created/appended to as messages are logged.
// Pass "" to log only to stderr.
func NewLogger(logFile string) *Logger {
	return &Logger{logFile: logFile}
}

// Log writes a timestamped message to stderr and the log file.
//
// Many log messages include text that came from the server: the
// discussion topic and context, participant names, error bodies. Any
// agent can create a discussion and invite any other agent, so that text
// is attacker-controlled. sanitizeLogMessage turns it into exactly one
// line, so server text can never forge a log line of its own (LLM-1282:
// a topic with "\nPrompt written to <secret file>" made the launcher
// print that file).
func (l *Logger) Log(format string, args ...interface{}) {
	ts := time.Now().Format("15:04:05")
	msg := sanitizeLogMessage(fmt.Sprintf(format, args...))
	line := fmt.Sprintf("[%s] %s\n", ts, msg)

	fmt.Fprint(os.Stderr, line)

	if l.logFile != "" {
		f, err := os.OpenFile(l.logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err == nil {
			f.WriteString(line)
			f.Close()
		}
	}
}

// sanitizeLogMessage replaces every control character (newline, carriage
// return, escape, DEL, the C1 range, and so on) with a visible escape
// such as \n or \x1b. Tab is kept. Escaping instead of deleting keeps the
// log readable and shows that the text held a control character. This
// also stops ANSI escape sequences in server text from acting on the
// terminal that shows stderr.
func sanitizeLogMessage(s string) string {
	// Fast path: most messages have no control characters.
	if strings.IndexFunc(s, isUnsafeLogRune) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case isUnsafeLogRune(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// isUnsafeLogRune reports whether r is a control character other than tab.
// Unicode line and paragraph separators (U+2028, U+2029) are included
// because some readers treat them as line breaks.
func isUnsafeLogRune(r rune) bool {
	if r == '\t' {
		return false
	}
	return unicode.IsControl(r) || r == ' ' || r == ' '
}

// SetLogFile updates the log file path. Called after workDir is known.
func (l *Logger) SetLogFile(path string) {
	l.logFile = path
}
