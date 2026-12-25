package commandline

import (
	"runtime"
	"testing"
)

func TestQuoteArg(t *testing.T) {
	for _, tc := range []struct{ value, windows, posix string }{
		{"C:/tools/formal-gates.exe", "C:/tools/formal-gates.exe", "C:/tools/formal-gates.exe"},
		{"C:/Program Files/formal-gates.exe", `"C:/Program Files/formal-gates.exe"`, `'C:/Program Files/formal-gates.exe'`},
		{"C:/O'Reilly/job", `"C:/O'Reilly/job"`, `'C:/O'\''Reilly/job'`},
		{`a"b`, `"a\"b"`, `'a"b'`},
	} {
		want := tc.posix
		if runtime.GOOS == "windows" {
			want = tc.windows
		}
		if got := QuoteArg(tc.value); got != want {
			t.Errorf("QuoteArg(%q) = %q, want %q", tc.value, got, want)
		}
	}
}
