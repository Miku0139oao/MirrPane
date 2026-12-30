package recname

import (
	"strings"
	"testing"
	"time"
)

func testValues() Values {
	return Values{
		Time:   time.Date(2026, 12, 22, 5, 54, 50, 0, time.Local),
		Source: "airplay",
		Format: "mp4",
	}
}

func TestRenderDefault(t *testing.T) {
	for _, tmpl := range []string{"", "   ", Default} {
		if got := Render(tmpl, testValues()); got != "MirrPane-20261222-055450" {
			t.Fatalf("Render(%q) = %q, want the earlier default name", tmpl, got)
		}
	}
}

func TestRenderPlaceholders(t *testing.T) {
	v := testValues()
	for tmpl, want := range map[string]string{
		"{date}":                    "20261222",
		"{time}":                    "055450",
		"{datetime}":                "20261222-055450",
		"rec-{date}_{time}":         "rec-20261222_055450",
		"{date:yyyy-MM-dd}":         "2026-12-22",
		"{time:HH.mm.ss}":           "05.54.50",
		"{datetime:yy-MM-dd HH.mm}": "26-12-22 05.54",
		"{date:yyyy}年{date:MM}月":    "2026年12月",
		"{date:}":                   "20261222",
		"{source}-{format}":         "airplay-mp4",
		"clip-{source}":             "clip-airplay",
		"{{date}}":                  "{date}",
		"{{{{date}}}}":              "{{date}}",
		"a{{b}}c":                   "a{b}c",
		"literal {unknown} stays":   "literal {unknown} stays",
		"unclosed {date":            "unclosed {date",
		"trailing }":                "trailing }",
		" spaced {date} ":           "spaced 20261222",
	} {
		if got := Render(tmpl, v); got != want {
			t.Errorf("Render(%q) = %q, want %q", tmpl, got, want)
		}
	}
	android := Values{Time: v.Time, Source: "android", Format: "mkv"}
	if got := Render("{source}-{format}", android); got != "android-mkv" {
		t.Fatalf("android template = %q", got)
	}
}

func TestRenderSanitizesForWindows(t *testing.T) {
	v := testValues()
	for tmpl, want := range map[string]string{
		// Characters Windows forbids become underscores, in literal text and
		// in a pattern's output alike.
		"a<b>c:d\"e/f\\g|h?i*j":          "a_b_c_d_e_f_g_h_i_j",
		"time {time:HH:mm:ss}":           "time 05_54_50",
		"date {datetime:yy/MM/dd HH:mm}": "date 26_12_22 05_54",
		// Trailing dots and spaces are dropped.
		"clip{date}...": "clip20261222",
		"clip . .":      "clip",
		// The format appends the extension; one typed into the template is not doubled.
		"clip-{date}.mp4": "clip-20261222",
		"clip-{date}.MKV": "clip-20261222",
		".mp4":            "MirrPane-20261222-055450",
		// Reserved DOS device names get a prefix; names that merely start
		// with one are ordinary names.
		"CON":         "_CON",
		"nul.txt":     "_nul.txt",
		"nul-{date}":  "nul-20261222",
		"COM1":        "_COM1",
		"lpt9.txt":    "_lpt9.txt",
		"CONIN$":      "_CONIN$",
		"conout$.mp4": "_conout$",
		"COM¹":        "_COM¹",
		"lpt³.txt":    "_lpt³.txt",
		"COM0":        "COM0",
		"CONSOLE":     "CONSOLE",
		// Nothing usable falls back to the default.
		"   ":         "MirrPane-20261222-055450",
		"...":         "MirrPane-20261222-055450",
		"<>:\"/\\|?*": "_________",
	} {
		if got := Render(tmpl, v); got != want {
			t.Errorf("Render(%q) = %q, want %q", tmpl, got, want)
		}
	}
	long := Render(strings.Repeat("長", 200), v)
	if n := len([]rune(long)); n != maxStemRunes {
		t.Fatalf("long name has %d runes, want %d", n, maxStemRunes)
	}
}

func TestSanitizeTemplate(t *testing.T) {
	for in, want := range map[string]string{
		"":                     "",
		"   ":                  "",
		Default:                "",
		" " + Default + " ":    "",
		"clip-{date}":          "clip-{date}",
		"  clip-{date}  ":      "clip-{date}",
		"line1\nline2\t{date}": "line1 line2 {date}",
		"bad\x00\x01{date}":    "bad{date}",
	} {
		if got := SanitizeTemplate(in); got != want {
			t.Errorf("SanitizeTemplate(%q) = %q, want %q", in, got, want)
		}
	}
	long := SanitizeTemplate(strings.Repeat("a", MaxTemplateLen+50))
	if n := len([]rune(long)); n != MaxTemplateLen {
		t.Fatalf("long template has %d runes, want %d", n, MaxTemplateLen)
	}
}
