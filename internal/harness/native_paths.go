package harness

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/engine/worker"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/jsondoc"
)

const nativePathsFile = "native-paths.json"

type nativePathFacts struct {
	RequestDigest string   `json:"requestDigest"`
	RawDigest     string   `json:"rawDigest"`
	Workspace     string   `json:"workspace"`
	Paths         []string `json:"paths"`
}

// Native terminal facts describe the complete workspace diff. The engine's
// existing quiescent workspace boundary owns the combined delivery source.
func nativePathRequest(directory string, requestOf func(string) (any, string, error)) (map[string]any, string, bool, error) {
	value, digest, err := requestOf(directory)
	if os.IsNotExist(err) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	request := jsondoc.Object(value)
	return request, digest, jsondoc.Get(request, "engine") != nil && jsondoc.Get(request, "read_only") == false, nil
}

func nativePathEvidence(directory, raw string, capture bool, services ExecutionServices) (*nativePathFacts, error) {
	request, digest, writable, err := nativePathRequest(directory, services.nativeRequest)
	if err != nil || request == nil || jsondoc.Get(request, "engine") == nil {
		return nil, err
	}
	rawSum := sha256.Sum256([]byte(raw))
	expected := nativePathFacts{RequestDigest: digest, RawDigest: fmt.Sprintf("%x", rawSum), Workspace: jsondoc.Text(jsondoc.Get(request, "workspace"))}
	path := filepath.Join(directory, nativePathsFile)
	body, err := os.ReadFile(path)
	if err == nil {
		var facts nativePathFacts
		if err := json.Unmarshal(body, &facts); err != nil {
			return nil, err
		}
		if facts.RequestDigest != expected.RequestDigest || facts.RawDigest != expected.RawDigest || facts.Workspace != expected.Workspace || facts.Paths == nil {
			return nil, fmt.Errorf("native terminal path facts differ from original request/output")
		}
		return &facts, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if capture && services.Context != nil {
		input, err := services.Context(directory)
		if err != nil {
			return nil, err
		}
		readOnly, err := worker.ReadOnly(input)
		if err != nil {
			return nil, err
		}
		writable = !readOnly
	}
	if !writable {
		return nil, nil
	}
	if !capture {
		return nil, fmt.Errorf("original native terminal path facts are missing")
	}
	owned := false
	process, processErr := readJSONFile(filepath.Join(directory, "exit.json"))
	if processErr == nil {
		outer, err := readJSONFile(filepath.Join(directory, "request.json"))
		if err != nil {
			return nil, err
		}
		if refusal := proofcodec.VerifyProcess(directory, jsondoc.Object(process), jsondoc.Object(outer)); refusal != "" {
			return nil, fmt.Errorf("%s", refusal)
		}
		owned = true
	} else if !os.IsNotExist(processErr) {
		return nil, processErr
	} else if isHostExecution(directory, services) {
		_, turn, err := hostWorkerInvocation(directory, services)
		if err != nil {
			return nil, err
		}
		owned = hostStoppedTurn(turn)
	} else {
		process, err := readJSONFile(filepath.Join(directory, "process.json"))
		if err != nil {
			return nil, err
		}
		owned = NativeJobStopped(directory) || intOf(jsondoc.Get(process, "pid")) == os.Getpid()
		if !owned && intOf(jsondoc.Get(process, "pid")) == os.Getppid() && proofcodec.SupervisorAlive(directory) {
			outer, err := readJSONFile(filepath.Join(directory, "request.json"))
			if err != nil {
				return nil, err
			}
			argv := extractArgs(jsondoc.Get(outer, "argv"))
			owned = nativeSupervisorCommand(argv, directory)
		}
	}
	if !owned {
		return nil, fmt.Errorf("native terminal path capture requires the original execution owner or its proved stopped process tree")
	}
	if services.WorkspacePaths == nil {
		return nil, fmt.Errorf("UNSUPPORTED_EXECUTION: engine workspace path query is unavailable")
	}
	expected.Paths, err = services.WorkspacePaths(request)
	if err != nil {
		return nil, err
	}
	if expected.Paths == nil {
		expected.Paths = []string{}
	}
	if err := writeAtomicJSON(path, expected); err != nil {
		return nil, err
	}
	return &expected, nil
}

func nativeEvidenceFiles(directory string, facts []nativeToolFact) ([]string, error) {
	_, _, writable, err := nativePathRequest(directory, readNativeRequest)
	if err != nil {
		return nil, err
	}
	files := append([]string{}, nativeSourceFiles...)
	for _, name := range []string{"native-messages.json", "native-usage.json", "session-events.jsonl"} {
		if _, err := os.Stat(filepath.Join(directory, name)); err == nil {
			files = append(files, name)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	if _, err := os.Stat(filepath.Join(directory, nativePathsFile)); err == nil {
		writable = true
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if writable {
		files = append(files, nativePathsFile)
	}
	toolFiles, err := nativeToolEvidenceFiles(directory, facts)
	if err != nil {
		return nil, err
	}
	files = append(files, toolFiles...)
	return files, nil
}

func nativeSupervisorCommand(argv []string, directory string) bool {
	return len(argv) == 4 && argv[1] == "harness" && argv[2] == "native" && resolveNativePath(argv[3]) == resolveNativePath(directory)
}
