package registry

import (
	"encoding/json"
	"fmt"
	"os"

	"formal-gates/internal/engine/vcs"
)

const SchemaVersion = 1

type Document struct {
	SchemaVersion int              `json:"schemaVersion"`
	Epoch         uint64           `json:"epoch"`
	Records       []RegistryRecord `json:"records"`
}

// Load is the only reader of a registry. The last writer may be an earlier
// release that kept the project roots as the user typed them, so Load gives
// every record its canonical root.
func Load(path string) (Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Document{}, err
	}
	var doc Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return Document{}, fmt.Errorf("registry JSON is invalid: %w", err)
	}
	if doc.SchemaVersion != SchemaVersion {
		return Document{}, fmt.Errorf("registry schema version %d is unsupported", doc.SchemaVersion)
	}
	for index := range doc.Records {
		record := &doc.Records[index]
		record.ProjectRoot = vcs.CanonicalPath(record.ProjectRoot)
	}
	return doc, nil
}
