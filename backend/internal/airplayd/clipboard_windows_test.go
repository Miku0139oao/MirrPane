//go:build windows

package airplayd

import "testing"

func TestToCRLF(t *testing.T) {
	cases := map[string]string{
		"plain":        "plain",
		"a\nb":         "a\r\nb",
		"a\r\nb":       "a\r\nb",
		"\n":           "\r\n",
		"a\nb\r\nc\nd": "a\r\nb\r\nc\r\nd",
		"trailing\n":   "trailing\r\n",
		"兩行\n第二行":      "兩行\r\n第二行",
	}
	for in, want := range cases {
		if got := toCRLF(in); got != want {
			t.Errorf("toCRLF(%q) = %q, want %q", in, got, want)
		}
	}
}
