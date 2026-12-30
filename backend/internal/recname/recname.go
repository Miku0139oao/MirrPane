// Package recname renders the file name of a new recording from the user's
// template. A template is literal text with brace placeholders:
//
//	{date}                 local date, yyyyMMdd
//	{time}                 local time, HHmmss
//	{datetime}             local date and time, yyyyMMdd-HHmmss
//	{date:PATTERN}         date in a custom pattern, e.g. {date:yyyy-MM-dd}
//	{time:PATTERN}         time in a custom pattern, e.g. {time:HH.mm.ss}
//	{datetime:PATTERN}     date and time in a custom pattern
//	{source}               airplay or android
//	{format}               mp4 or mkv
//
// Patterns use yyyy (year), yy (two-digit year), MM (month), dd (day),
// HH (24-hour), mm (minute) and ss (second); every other character is copied
// as written. {{ and }} produce literal braces, and an unknown placeholder is
// left in the name unchanged.
package recname

import (
	"strings"
	"time"
	"unicode/utf8"
)

// Default is the file name template used when the user has not set one. It
// renders the same names earlier versions produced, such as
// MirrPane-20261222-055450.
const Default = "MirrPane-{date}-{time}"

// MaxTemplateLen is the longest template, in runes, kept in the preferences.
const MaxTemplateLen = 200

// maxStemRunes bounds the rendered file name stem so the full path stays well
// inside Windows' 260-character limit.
const maxStemRunes = 120

// Values are the inputs a template can refer to.
type Values struct {
	// Time is the moment the recording starts, in the local time zone.
	Time time.Time
	// Source is recordSourceAirPlay or recordSourceAndroid.
	Source string
	// Format is the recording container, mp4 or mkv.
	Format string
}

var defaultPatterns = map[string]string{
	"date":     "yyyyMMdd",
	"time":     "HHmmss",
	"datetime": "yyyyMMdd-HHmmss",
}

// patternLayout translates the template pattern letters into a Go time
// layout. Longer letters come first so yyyy wins over yy.
var patternLayout = strings.NewReplacer(
	"yyyy", "2006",
	"yy", "06",
	"MM", "01",
	"dd", "02",
	"HH", "15",
	"mm", "04",
	"ss", "05",
)

// Render expands tmpl into a file name stem (no extension, no folder) that is
// safe on Windows. An empty template uses Default. Characters Windows does not
// allow in a file name are replaced with '_', trailing dots and spaces are
// dropped, an extension the template itself ends with (.mp4 or .mkv) is
// removed because the recording format adds it, and reserved device names are
// prefixed with '_'. A template that renders to nothing usable falls back to
// Default.
func Render(tmpl string, v Values) string {
	if strings.TrimSpace(tmpl) == "" {
		tmpl = Default
	}
	stem := sanitizeStem(expand(tmpl, v))
	if stem == "" && tmpl != Default {
		stem = sanitizeStem(expand(Default, v))
	}
	return stem
}

// SanitizeTemplate normalizes a template for storing in the preferences:
// line breaks and tabs become spaces, other control characters are removed,
// surrounding space is trimmed, and the length is capped. A template equal to
// Default (or empty) returns "", which means the default.
func SanitizeTemplate(tmpl string) string {
	tmpl = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ").Replace(tmpl)
	tmpl = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, tmpl)
	tmpl = strings.TrimSpace(tmpl)
	if utf8.RuneCountInString(tmpl) > MaxTemplateLen {
		tmpl = strings.TrimSpace(string([]rune(tmpl)[:MaxTemplateLen]))
	}
	if tmpl == Default {
		return ""
	}
	return tmpl
}

// expand replaces the placeholders in tmpl with values from v.
func expand(tmpl string, v Values) string {
	var b strings.Builder
	b.Grow(len(tmpl) + 24)
	for i := 0; i < len(tmpl); {
		switch {
		case strings.HasPrefix(tmpl[i:], "{{"):
			b.WriteByte('{')
			i += 2
		case strings.HasPrefix(tmpl[i:], "}}"):
			b.WriteByte('}')
			i += 2
		case tmpl[i] == '{':
			end := strings.IndexByte(tmpl[i+1:], '}')
			if end < 0 {
				b.WriteString(tmpl[i:])
				return b.String()
			}
			inner := tmpl[i+1 : i+1+end]
			if s, ok := placeholder(inner, v); ok {
				b.WriteString(s)
			} else {
				b.WriteString(tmpl[i : i+1+end+1])
			}
			i += end + 2
		default:
			b.WriteByte(tmpl[i])
			i++
		}
	}
	return b.String()
}

// placeholder expands the text between braces. It reports false for a name it
// does not know, which the caller leaves in the name as written.
func placeholder(inner string, v Values) (string, bool) {
	name, arg, hasArg := strings.Cut(inner, ":")
	switch name {
	case "date", "time", "datetime":
		pattern := defaultPatterns[name]
		if hasArg {
			if trimmed := strings.TrimSpace(arg); trimmed != "" {
				pattern = trimmed
			}
		}
		return v.Time.Format(patternLayout.Replace(pattern)), true
	case "source":
		return v.Source, true
	case "format":
		return v.Format, true
	}
	return "", false
}

// sanitizeStem turns rendered text into a file name Windows accepts.
func sanitizeStem(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, s)
	s = trimName(s)
	// The recording format appends the extension, so an extension typed into
	// the template (My-{date}.mp4) must not be doubled.
	lower := strings.ToLower(s)
	for _, ext := range []string{".mp4", ".mkv"} {
		if strings.HasSuffix(lower, ext) {
			s = trimName(s[:len(s)-len(ext)])
			break
		}
	}
	if base, _, _ := strings.Cut(s, "."); isReservedName(strings.ToUpper(strings.TrimSpace(base))) {
		s = "_" + s
	}
	if utf8.RuneCountInString(s) > maxStemRunes {
		s = trimName(string([]rune(s)[:maxStemRunes]))
	}
	return s
}

// trimName strips the spaces and dots Windows drops from the end of a file
// name and the leading spaces that would be invisible.
func trimName(s string) string {
	return strings.TrimRight(strings.TrimLeft(s, " "), " .")
}

// isReservedName reports whether upper (upper-cased, without extension) is a
// DOS device name Windows refuses to use as a file name.
func isReservedName(upper string) bool {
	switch upper {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) {
		return upper[3] >= '1' && upper[3] <= '9'
	}
	// Windows also treats COM/LPT followed by superscript digits 1-3 as reserved.
	if strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT") {
		switch upper[3:] {
		case "¹", "²", "³":
			return true
		}
	}
	return false
}
