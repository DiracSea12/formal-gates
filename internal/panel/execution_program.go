package panel

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate"
)

// ExecutionProgram projects the registered adapter's program setting. Values
// and overlay ownership remain in the effective settings.
type ExecutionProgram struct {
	Platform string `json:"platform"`
	Field    string `json:"field"`
	Command  string `json:"command"`
}

func executionPrograms() []ExecutionProgram {
	var programs []ExecutionProgram
	for _, adapter := range host.RegisteredAdapters() {
		if _, ok := adapter.(host.SelectionAdapter); !ok {
			continue
		}
		descriptor := adapter.HostDescriptor()
		for _, field := range descriptor.Configuration {
			if strings.HasSuffix(field.Name, "Executable") {
				programs = append(programs, ExecutionProgram{Platform: descriptor.ID, Field: field.Name, Command: field.Default})
			}
		}
	}
	return programs
}

func installedExecutionPrograms(native map[string]string) map[string]bool {
	platforms := []string{}
	for _, program := range executionPrograms() {
		platforms = append(platforms, program.Platform)
	}
	return installedExecutables(native, platforms)
}

func (b Backend) validateExecutionProgram(ctx context.Context, effective settings.Effective, field, value, model string) error {
	for _, program := range executionPrograms() {
		if program.Field != field {
			continue
		}
		candidate := maps.Clone(effective.Values.Native)
		if candidate == nil {
			candidate = map[string]string{}
		}
		candidate[field] = value
		admission, err := validate.ResolveEngineAdmission(b.Root, b.PackageRoot)
		if err != nil {
			return fmt.Errorf("暂时无法验证 %s 程序，原设置未更改：%w", program.Platform, err)
		}
		bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := facade.RefreshExecutionCatalogue(bounded, b.Root, admission.Target, candidate, program.Platform, model); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("%s 程序验证超时，原设置未更改；请检查平台登录或运行环境后重试：%w", program.Platform, err)
			}
			if errors.Is(err, context.Canceled) {
				return fmt.Errorf("%s 程序验证已取消，原设置未更改：%w", program.Platform, err)
			}
			return fmt.Errorf("%s 程序未通过原生接入验证，原设置未更改：%w", program.Platform, err)
		}
		return nil
	}
	return nil
}
