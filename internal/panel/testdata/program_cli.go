package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	executable, _ := os.Executable()
	name := filepath.Base(executable)
	if log := os.Getenv("FORMAL_GATES_PROGRAM_TRACE"); log != "" {
		file, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			panic(err)
		}
		_ = json.NewEncoder(file).Encode(map[string]any{"executable": executable, "args": os.Args[1:], "pid": os.Getpid()})
		file.Close()
	}
	if strings.Contains(name, "binding-waiting-cli") && len(os.Args) == 2 && os.Args[1] == "--help" {
		time.Sleep(10 * time.Minute)
		return
	}
	cursorModels := len(os.Args) == 2 && os.Args[1] == "models"
	devinModels := len(os.Args) == 5 && os.Args[1] == "models" && os.Args[2] == "list" && os.Args[3] == "--format" && os.Args[4] == "json"
	if !cursorModels && !devinModels {
		fmt.Fprintln(os.Stderr, "fixture does not accept user turns")
		os.Exit(2)
	}
	switch {
	case strings.Contains(name, "unrelated-cli"):
		fmt.Fprintln(os.Stderr, "this utility has no models command")
		os.Exit(2)
	case strings.Contains(name, "signed-out-cli"):
		fmt.Fprintln(os.Stderr, "Authentication required: sign in to Cursor")
		os.Exit(1)
	case strings.Contains(name, "waiting-cli"):
		time.Sleep(10 * time.Minute)
	default:
		if devinModels {
			fmt.Println(`[{"model_uid":"native-model","label":"Native model"}]`)
		} else {
			model, named := strings.CutPrefix(strings.TrimSuffix(name, filepath.Ext(name)), "cursor-model-")
			if !named {
				model = "native-model"
			}
			fmt.Printf("%s - Native model (current, default)\n", model)
		}
	}
}
