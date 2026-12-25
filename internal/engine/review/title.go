package review

import (
	"fmt"
	"strings"
)

// ValidateFindingTitle is shared by all reviewer result contracts.
func ValidateFindingTitle(title string) error {
	if strings.TrimSpace(title) == "" || strings.ContainsAny(title, "\r\n\u2028\u2029") {
		return fmt.Errorf("finding title must be non-empty and single-line")
	}
	return nil
}
