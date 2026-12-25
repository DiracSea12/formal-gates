package harness

import (
	"io"
	"os"
	"strings"

	"formal-gates/internal/host"
)

// parseUsageFiles passes the files selected by the execution fixture to the
// provider parser in one stream.
func parseUsageFiles(provider string, paths ...string) (host.Usage, error) {
	readers := []io.Reader{}
	files := []*os.File{}
	defer func() {
		for _, file := range files {
			file.Close()
		}
	}()
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return host.Usage{}, err
		}
		files = append(files, file)
		if len(readers) > 0 {
			readers = append(readers, strings.NewReader("\n"))
		}
		readers = append(readers, file)
	}
	return host.ReadTranscriptUsage(provider, io.MultiReader(readers...))
}
