package panel

import (
	"context"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"maps"

	"formal-gates/internal/app"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// ExecutionProgram projects the registered adapter's program setting. Values
// and overlay ownership remain in the effective settings.
type ExecutionProgram struct {
	Platform string `json:"platform"`
	Field    string `json:"field"`
	Command  string `json:"command"`
}

type programSelection struct {
	RunID  string                    `json:"runId,omitempty"`
	Choice *settings.ExecutionChoice `json:"choice,omitempty"`
}

func executionPrograms() []ExecutionProgram {
	var programs []ExecutionProgram
	for _, adapter := range host.RegisteredAdapters() {
		if _, ok := adapter.(host.SelectionAdapter); !ok {
			continue
		}
		descriptor := adapter.HostDescriptor()
		for _, field := range descriptor.Configuration {
			if field.Executable {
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

func (b Backend) validateExecutionProgram(ctx context.Context, effective settings.Effective, field, value string, selection programSelection) error {
	for _, program := range executionPrograms() {
		if program.Field != field {
			continue
		}
		candidate := maps.Clone(effective.Values.Native)
		if candidate == nil {
			candidate = map[string]string{}
		}
		candidate[field] = value
		admission, err := installation.ResolveEngineAdmission(b.Root, b.PackageRoot)
		if err != nil {
			return fmt.Errorf("暂时无法验证 %s 程序，原设置未更改：%w", program.Platform, err)
		}
		model := ""
		if selection.Choice != nil {
			defaults := libraryExecutionDefaults(admission.Provider, effective.Values)
			if selection.RunID != "" {
				run, err := b.Application.Open(b.Root, selection.RunID)
				if err != nil {
					return err
				}
				defaults, err = run.FrozenExecutionDefaults()
				if err != nil {
					return err
				}
			}
			choice := selection.Choice.WithDefaults(defaults)
			if choice.Provider == program.Platform {
				model = choice.Model
			}
		}
		if err := app.RefreshExecutionCatalogue(ctx, b.Root, admission.LauncherPath, admission.Target, candidate, program.Platform, model); err != nil {
			if errors.Is(err, context.Canceled) {
				return fmt.Errorf("%s 程序验证已取消，原设置未更改：%w", program.Platform, err)
			}
			return fmt.Errorf("%s 程序未通过原生接入验证，原设置未更改：%w", program.Platform, err)
		}
		return nil
	}
	return nil
}
