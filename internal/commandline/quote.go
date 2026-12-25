package commandline

import (
	"path/filepath"
	"runtime"
	"strings"
)

// QuoteArg formats native hook arguments. Paths without shell metacharacters
// stay unquoted because Codex treats quoted executable names as literal names.
func QuoteArg(value string) string {
	if runtime.GOOS != "windows" {
		return quotePOSIXArg(value)
	}
	if strings.Contains(value, `\`) || filepath.IsAbs(value) {
		value = filepath.ToSlash(value)
	}
	if strings.ContainsAny(value, " \t\"'&|;<>()^`") {
		return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
	}
	return value
}

func quotePOSIXArg(value string) string {
	if value == "" || strings.ContainsAny(value, " \t\r\n\"'$`\\&|;<>()[]{}*?!~#") {
		return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
	}
	return value
}
