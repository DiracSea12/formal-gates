package validate

import (
	_ "embed"
)

// The Codex driver is also served by the running program through the
// program_source tool, so the binary embeds it. Package validation requires
// the embedded copy to equal the package source, which makes the served
// program and the installed native_worker.js the same bytes.
//
//go:embed codex_worker.js
var codexWorkerSource string

func CodexWorkerProgram() string { return codexWorkerSource }
