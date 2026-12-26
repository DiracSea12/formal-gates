package harness

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/jsondoc"
)

// nativeOptionRule declares one option a platform accepts and its values: the
// listed words, an integer range, or any text.
type nativeOptionRule struct {
	name    string
	words   []string
	numbers *nativeOptionRange
	anyText bool
}

type nativeOptionRange struct{ from, to int64 }

func (rule nativeOptionRule) accepts(value string) bool {
	if rule.anyText {
		return value != ""
	}
	if slices.Contains(rule.words, value) {
		return true
	}
	number, err := strconv.ParseInt(value, 10, 64)
	return err == nil && rule.numbers != nil && number >= rule.numbers.from && number <= rule.numbers.to
}

func (rule nativeOptionRule) String() string {
	accepted := slices.Clone(rule.words)
	if rule.numbers != nil {
		accepted = append(accepted, fmt.Sprintf("an integer from %d to %d", rule.numbers.from, rule.numbers.to))
	}
	if rule.anyText {
		accepted = append(accepted, "any text")
	}
	return rule.name + " (" + strings.Join(accepted, ", ") + ")"
}

// checkOptions refuses a request whose options the platform does not declare.
func (implementation nativeImplementation) checkOptions(request any) error {
	body, err := json.Marshal(jsondoc.Get(request, "options"))
	if err != nil {
		return err
	}
	var options map[string]string
	if err := json.Unmarshal(body, &options); err != nil {
		return fmt.Errorf("native options must be an object of string values: %w", err)
	}
	if len(options) != 0 && len(implementation.options) == 0 {
		return fmt.Errorf("NATIVE_OPTIONS_UNAVAILABLE: %s does not support native model options", implementation.provider)
	}
	for name, value := range options {
		if !slices.ContainsFunc(implementation.options, func(rule nativeOptionRule) bool { return rule.name == name && rule.accepts(value) }) {
			return fmt.Errorf("%s_CONFIG: unsupported native option %s=%s; accepted: %v", implementation.prefix(), name, value, implementation.options)
		}
	}
	return nil
}

// requestOption is the option selected in a checked request, or "".
func requestOption(request any, name string) string {
	return nativeSelectionString(jsondoc.Get(jsondoc.Get(request, "options"), name))
}
