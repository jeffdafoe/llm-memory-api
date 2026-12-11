package discuss

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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
		f, err := os.OpenFile(l.logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err == nil {
			f.WriteString(line)
			f.Close()
		}
	}
}

// sanitizeLogMessage replaces every character that could break the log
// into extra lines or act on a terminal with a visible escape: newline
// and carriage return become \n and \r, other control characters (escape,
// DEL, the C1 range), Unicode line separators and bidi controls become
// \xNN or \uNNNN, and each byte that is not valid UTF-8 becomes \xNN.
// Tab is kept. Escaping instead of deleting keeps the log readable and
// shows that the text held such a character.
//
// Invalid bytes matter because a lone byte 0x9b is the C1 "CSI" code on
// some terminals, and a range loop would hide it as U+FFFD.
func sanitizeLogMessage(s string) string {
	// Fast path: most messages are valid UTF-8 with nothing to escape.
	if utf8.ValidString(s) && strings.IndexFunc(s, isUnsafeLogRune) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case isUnsafeLogRune(r) && r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		case isUnsafeLogRune(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// isUnsafeLogRune reports whether r must be escaped in a log line: a
// control character other than tab, a Unicode line or paragraph separator
// (U+2028, U+2029; some readers break lines there), or a bidi control
// (U+202A..U+202E, U+2066..U+2069 and the like), which can make a line
// display in a different order than it is stored.
func isUnsafeLogRune(r rune) bool {
	if r == '\t' {
		return false
	}
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' ||
		unicode.Is(unicode.Bidi_Control, r)
}

// SetLogFile updates the log file path. Called after workDir is known.
func (l *Logger) SetLogFile(path string) {
	l.logFile = path
}
