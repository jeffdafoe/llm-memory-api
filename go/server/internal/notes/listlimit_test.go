package notes

import (
	"encoding/json"
	"testing"
)

// ClientListLimit caps a value past ListMaxLimit and turns one that is not a
// number into NaN; every other value reaches List as the client sent it.
func TestClientListLimit(t *testing.T) {
	cases := map[string]string{
		"":        "", // absent: List's default of 50
		"null":    "null",
		"0":       "0", // falsy: also the default
		"10":      "10",
		"500":     "500",
		"501":     "500",
		"1000000": "500",
		"1e9":     "500",
		`"1000"`:  "500", // a string Number() reads as a number
		`"20"`:    `"20"`,
		`"abc"`:   `"NaN"`, // not a number: Postgres refuses it
		// Postgres reads these as numbers, JavaScript does not.
		`"1_000_000"`: `"NaN"`,
		`"+0xFFFF"`:   `"NaN"`,
		"-5":          "-5",  // Postgres refuses a negative LIMIT, as before
		"[1000]":      "500", // Number([1000]) is 1000
		`{"a": 1}`:    `"NaN"`,
	}
	for in, want := range cases {
		var raw json.RawMessage
		if in != "" {
			raw = json.RawMessage(in)
		}
		if got := string(ClientListLimit(raw)); got != want {
			t.Errorf("ClientListLimit(%s) = %s, want %s", in, got, want)
		}
	}
}
